package server

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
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

// Bridge owns the runtime shared by HTTP, MCP, and the local CLI.
type Bridge struct {
	ctx       context.Context
	cancel    context.CancelFunc
	db        *store.Store
	engine    *bug.Engine
	meegle    *meegle.Client
	channel   func(config.ChannelMode) (gateway.ChannelAdapter, error)
	config    atomic.Pointer[config.Config]
	configMu  sync.Mutex
	serving   bool
	botCancel context.CancelFunc
	botDone   chan struct{}

	registrationMu     sync.Mutex
	registration       *botRegistrationSession
	registrationRunner larkreg.Runner

	mu          sync.Mutex
	lark        LarkHealth
	changed     chan struct{}
	authMu      sync.Mutex
	auth        MeegleHealth
	authChecked time.Time

	reconcilerOnce sync.Once
	reconciler     sync.WaitGroup
}

func Open(ctx context.Context) (*Bridge, error) {
	cfg, err := config.Load()
	if errors.Is(err, os.ErrNotExist) {
		cfg = config.Default()
	} else if err != nil {
		return nil, err
	}
	db, err := store.Open(ctx, "")
	if err != nil {
		return nil, err
	}
	return newBridge(ctx, db, cfg), nil
}

func newBridge(ctx context.Context, db *store.Store, cfg config.Config) *Bridge {
	ctx, cancel := context.WithCancel(ctx)
	b := &Bridge{
		ctx: ctx, cancel: cancel, db: db, meegle: meegle.New("", nil), channel: configuredChannel,
		lark: LarkHealth{Mode: cfg.ChannelMode}, changed: make(chan struct{}),
	}
	b.config.Store(&cfg)
	b.engine = bug.New(ctx, db, b.currentConfig, nil, nil)
	return b
}

func (b *Bridge) Close() error {
	b.cancel()
	b.waitForBotRegistration()
	b.configMu.Lock()
	b.stopBot()
	b.configMu.Unlock()
	b.reconciler.Wait()
	b.WaitForRuns()
	return b.db.Close()
}

func (b *Bridge) WaitForRuns() {
	b.engine.WaitForRuns()
}

func (b *Bridge) StartReconciler() {
	b.reconcilerOnce.Do(func() {
		b.reconciler.Add(1)
		go func() {
			defer b.reconciler.Done()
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

// saveConfig runs under configMu so every successful write is also applied to the listener.
func (b *Bridge) saveConfig(cfg config.Config) error {
	if err := config.Save(cfg); err != nil {
		return err
	}
	b.applyConfig(cfg, false)
	return nil
}

// applyConfig runs under configMu after persistence succeeds.
func (b *Bridge) applyConfig(cfg config.Config, credentialsChanged bool) {
	previous := b.currentConfig()
	b.config.Store(&cfg)
	if credentialsChanged || cfg.BotEnabled != previous.BotEnabled || cfg.ChannelMode != previous.ChannelMode ||
		cfg.OwnerOpenID != previous.OwnerOpenID || !slices.Equal(cfg.AllowedChatIDs, previous.AllowedChatIDs) {
		if b.serving {
			b.restartBot(cfg)
		} else {
			b.setLarkHealth(LarkHealth{Mode: cfg.ChannelMode})
		}
	}
	b.notify()
}

func (b *Bridge) restartBot(cfg config.Config) {
	b.stopBot()
	b.setLarkHealth(LarkHealth{Mode: cfg.ChannelMode})
	if !cfg.BotEnabled || b.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(b.ctx)
	done := make(chan struct{})
	b.botCancel, b.botDone = cancel, done
	go func() {
		defer close(done)
		b.listen(ctx, cfg)
	}()
}

func (b *Bridge) stopBot() {
	if b.botCancel != nil {
		b.botCancel()
		<-b.botDone
		b.botCancel, b.botDone = nil, nil
	}
}

func (b *Bridge) listen(ctx context.Context, cfg config.Config) {
	specialist := gateway.New(cfg, b.db, func(ctx context.Context, event gateway.InboundEvent) (bool, error) {
		handled, err := b.engine.HandleInbound(ctx, event)
		if handled {
			b.notify()
		}
		return handled, err
	})
	for ctx.Err() == nil {
		adapter, err := b.channel(cfg.ChannelMode)
		if err == nil {
			err = specialist.Run(ctx, adapter, func() {
				b.setLarkHealth(LarkHealth{Mode: cfg.ChannelMode, Connected: true, Ready: true})
			})
		}
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("Feishu listener exited")
		}
		b.setLarkHealth(LarkHealth{Mode: cfg.ChannelMode, Error: err.Error()})
		retry := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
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

func (b *Bridge) setLarkHealth(health LarkHealth) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lark != health {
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
