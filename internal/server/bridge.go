package server

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/channel/larkcli"
	"github.com/JacobZyy/jtao-bridge/internal/channel/larkreg"
	"github.com/JacobZyy/jtao-bridge/internal/channel/larkws"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

const Version = "0.1.0"

// Commit is the Git SHA supplied at link time.
var Commit = "unknown"

// Bridge owns the runtime shared by HTTP, MCP, and the local CLI.
type Bridge struct {
	ctx               context.Context
	cancel            context.CancelFunc
	db                *store.Store
	engine            *bug.Engine
	meegle            *meegle.Client
	unsupportedImages unsupportedImageCache
	channel           func(config.ChannelMode) (gateway.ChannelAdapter, error)
	config            atomic.Pointer[config.Config]
	configMu          sync.Mutex
	configFile        configFileState
	beforeReload      *config.Config // Settings before a reload awaiting applyConfig, guarded by configMu.
	serving           bool
	botCancel         context.CancelFunc
	botDone           chan struct{}

	registrationMu     sync.Mutex
	registration       *botRegistrationSession
	registrationRunner larkreg.Runner

	mu          sync.Mutex
	lark        LarkHealth
	changed     chan struct{}
	nextPollAt  time.Time
	authMu      sync.Mutex
	auth        MeegleHealth
	authChecked time.Time

	reconcilerOnce sync.Once
	pollerOnce     sync.Once
	syncMu         sync.Mutex
	background     sync.WaitGroup
}

func Open(ctx context.Context) (*Bridge, error) {
	state := statConfig()
	cfg, err := config.Load()
	if errors.Is(err, os.ErrNotExist) {
		cfg = config.Default()
	} else if err != nil {
		return nil, err
	}
	dbPath, err := config.DBPath()
	if err != nil {
		return nil, err
	}
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	b := newBridge(ctx, db, cfg)
	b.configMu.Lock()
	b.configFile = state
	b.configMu.Unlock()
	b.engine.CacheDir = filepath.Join(filepath.Dir(dbPath), "cache")
	return b, nil
}

func newBridge(ctx context.Context, db *store.Store, cfg config.Config) *Bridge {
	ctx, cancel := context.WithCancel(ctx)
	b := &Bridge{
		ctx: ctx, cancel: cancel, db: db, meegle: meegle.New("", nil), channel: configuredChannel,
		lark: LarkHealth{Mode: cfg.ChannelMode}, changed: make(chan struct{}),
	}
	b.config.Store(&cfg)
	b.engine = bug.New(ctx, db, b.currentConfig, nil, nil)
	b.engine.BindStory = b.autoBindStory
	b.engine.Meegle = b.meegle
	b.engine.Downloader = b.meegle
	return b
}

func (b *Bridge) Close() error {
	b.cancel()
	b.waitForBotRegistration()
	b.configMu.Lock()
	botDone := b.botDone
	b.configMu.Unlock()
	if botDone != nil {
		<-botDone
	}
	b.background.Wait()
	b.WaitForRuns()
	return b.db.Close()
}

func (b *Bridge) WaitForRuns() {
	b.engine.WaitForRuns()
}

func (b *Bridge) StartReconciler() {
	b.reconcilerOnce.Do(func() {
		b.background.Add(1)
		go func() {
			defer b.background.Done()
			b.engine.RunReconciler(b.ctx, 0, func(changed bool, err error) {
				if changed {
					b.notify()
				}
				if err != nil && b.ctx.Err() == nil {
					slog.Warn("reconcile bug work items", "error", err)
				}
			})
		}()
	})
}

func (b *Bridge) currentConfig() config.Config {
	return *b.config.Load()
}

// saveConfig applies the write under configMu. Callers wait for a replaced listener after unlocking.
func (b *Bridge) saveConfig(cfg config.Config) (<-chan struct{}, error) {
	if err := config.Save(cfg); err != nil {
		return nil, err
	}
	b.configFile = statConfig()
	return b.applyConfig(cfg, false), nil
}

type configFileState struct {
	modTime time.Time
	size    int64
}

func statConfig() configFileState {
	path, err := config.ConfigPath()
	if err != nil {
		return configFileState{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return configFileState{}
	}
	return configFileState{info.ModTime(), info.Size()}
}

func (b *Bridge) reloadExternalConfig() {
	b.configMu.Lock()
	defer b.configMu.Unlock()
	if err := b.reloadConfigLocked(); err != nil {
		slog.Warn("reload external config", "error", err)
		return
	}
	if b.beforeReload != nil {
		b.applyConfig(b.currentConfig(), false)
	}
}

// reloadConfigLocked refreshes the mutation baseline under configMu. Defer
// runtime changes and notification until the save or the next external poll.
func (b *Bridge) reloadConfigLocked() error {
	state := statConfig()
	if state == (configFileState{}) || state == b.configFile {
		return nil
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if b.beforeReload == nil {
		b.beforeReload = b.config.Load()
	}
	b.config.Store(&cfg)
	b.configFile = state
	return nil
}

// applyConfig runs under configMu after persistence succeeds.
func (b *Bridge) applyConfig(cfg config.Config, credentialsChanged bool) <-chan struct{} {
	previous := b.currentConfig()
	if b.beforeReload != nil {
		previous = *b.beforeReload
		b.beforeReload = nil
	}
	b.mu.Lock()
	b.config.Store(&cfg)
	// A patch supplying the interval replaces its pointer, even when the
	// submitted value is the same as the current one.
	if previous.MeeglePollIntervalMinutes != cfg.MeeglePollIntervalMinutes {
		b.schedulePollLocked(time.Now())
	}
	b.mu.Unlock()
	var stopped <-chan struct{}
	if credentialsChanged || cfg.BotEnabled != previous.BotEnabled || cfg.ChannelMode != previous.ChannelMode {
		if b.serving {
			stopped = b.restartBot(cfg)
		} else {
			b.setLarkHealth(b.ctx, LarkHealth{Mode: cfg.ChannelMode})
		}
	}
	b.notify()
	return stopped
}

func (b *Bridge) restartBot(cfg config.Config) <-chan struct{} {
	previous := b.botDone
	if b.botCancel != nil {
		b.botCancel()
		b.botCancel = nil
	}
	b.setLarkHealth(b.ctx, LarkHealth{Mode: cfg.ChannelMode})
	if !cfg.BotEnabled || b.ctx.Err() != nil {
		return previous
	}
	ctx, cancel := context.WithCancel(b.ctx)
	done := make(chan struct{})
	b.botCancel, b.botDone = cancel, done
	go func() {
		defer close(done)
		// The old listener can still be saving an owner command under configMu.
		if previous != nil {
			<-previous
		}
		b.listen(ctx, cfg)
	}()
	return previous
}

func (b *Bridge) listen(listenerCtx context.Context, cfg config.Config) {
	for listenerCtx.Err() == nil {
		adapter, err := b.channel(cfg.ChannelMode)
		if err == nil {
			specialist := gateway.NewWithConfig(b.currentConfig, b.db, func(ctx context.Context, event gateway.InboundEvent) (bool, error) {
				if handled, err := b.handleOwnerCommand(listenerCtx, adapter, event); handled {
					return true, err
				}
				handled, err := b.engine.HandleInbound(ctx, event)
				if handled {
					b.notify()
				}
				return handled, err
			})
			err = specialist.Run(listenerCtx, adapter, func() {
				b.setLarkHealth(listenerCtx, LarkHealth{Mode: cfg.ChannelMode, Connected: true, Ready: true})
			})
		}
		if listenerCtx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("Feishu listener exited")
		}
		b.setLarkHealth(listenerCtx, LarkHealth{Mode: cfg.ChannelMode, Error: err.Error()})
		retry := time.NewTimer(5 * time.Second)
		select {
		case <-listenerCtx.Done():
			retry.Stop()
		case <-retry.C:
		}
	}
}

func configuredChannel(mode config.ChannelMode) (gateway.ChannelAdapter, error) {
	if mode == config.ChannelModeSDKWS {
		credentials, err := config.ResolveLarkCredentials()
		if err != nil {
			return nil, err
		}
		return larkws.New(credentials)
	}
	return larkcli.New("", nil, nil), nil
}

func (b *Bridge) Resolver() *bug.Resolver {
	return bug.NewResolver(b.engine, b.meegle, b)
}

func (b *Bridge) Reply(ctx context.Context, approval *gateway.HumanApprovalToken, messageID, message string) error {
	adapter, err := b.channel(b.currentConfig().ChannelMode)
	if err != nil {
		return err
	}
	return adapter.Reply(ctx, approval, messageID, message)
}

func (b *Bridge) setLarkHealth(ctx context.Context, health LarkHealth) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ctx.Err() == nil && b.lark != health {
		b.lark = health
		b.notifyLocked()
	}
}

func (b *Bridge) notify() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.notifyLocked()
}

func (b *Bridge) notifyLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *Bridge) changes() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.changed
}
