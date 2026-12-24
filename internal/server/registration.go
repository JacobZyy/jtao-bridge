package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/scene/registration"

	"github.com/JacobZyy/jtao-bridge/internal/channel/larkreg"
	"github.com/JacobZyy/jtao-bridge/internal/config"
)

const DefaultBotRegistrationTimeout = 10 * time.Minute

type BotRegistrationOptions struct {
	Name    string        `json:"name"`
	Desc    string        `json:"desc"`
	Brand   string        `json:"brand"`
	Timeout time.Duration `json:"-"`
}

func (opts BotRegistrationOptions) Validate() error {
	if opts.Brand != "" && opts.Brand != "feishu" && opts.Brand != "lark" {
		return errors.New("brand must be feishu or lark")
	}
	if opts.Timeout <= 0 {
		return errors.New("timeout must be positive")
	}
	return nil
}

type BotRegistrationSummary struct {
	AppID       string `json:"appId"`
	OwnerOpenID string `json:"ownerOpenId"`
	TenantBrand string `json:"tenantBrand"`
}

// RegisterBot waits for QR authorization and applies the new bot to this bridge.
func (b *Bridge) RegisterBot(ctx context.Context, opts BotRegistrationOptions, onQRCode func(context.Context, *registration.QRCodeInfo), runner larkreg.Runner) (BotRegistrationSummary, error) {
	if err := opts.Validate(); err != nil {
		return BotRegistrationSummary{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	domain := "https://accounts.feishu.cn"
	if opts.Brand == "lark" {
		domain = "https://accounts.larksuite.com"
	}
	result, err := larkreg.Register(ctx, larkreg.Options{
		AppPreset: registration.AppPreset{Name: opts.Name, Desc: opts.Desc},
		Domain:    domain,
		OnQRCode:  func(info *registration.QRCodeInfo) { onQRCode(ctx, info) },
	}, runner)
	if err != nil {
		return BotRegistrationSummary{}, registrationError(ctx, err)
	}
	if result == nil || result.ClientID == "" || result.ClientSecret == "" || result.UserInfo == nil || result.UserInfo.OpenID == "" {
		return BotRegistrationSummary{}, errors.New("bot registration returned incomplete credentials or owner information")
	}
	summary := BotRegistrationSummary{
		AppID:       result.ClientID,
		OwnerOpenID: result.UserInfo.OpenID,
		TenantBrand: cmp.Or(result.UserInfo.TenantBrand, opts.Brand, "feishu"),
	}
	b.configMu.Lock()
	if err := ctx.Err(); err != nil {
		b.configMu.Unlock()
		return BotRegistrationSummary{}, registrationError(ctx, err)
	}
	cfg, err := config.SaveBotRegistration(summary.OwnerOpenID, config.Credentials{
		LarkAppID: summary.AppID, LarkAppSecret: result.ClientSecret, TenantBrand: summary.TenantBrand,
	})
	if err != nil {
		b.configMu.Unlock()
		return BotRegistrationSummary{}, fmt.Errorf("save bot registration: %w", err)
	}
	b.configFile = statConfig()
	stopped := b.applyConfig(cfg, true)
	b.configMu.Unlock()
	if stopped != nil {
		<-stopped
	}
	return summary, nil
}

// The SDK's error descriptions can contain upstream response data.
func registrationError(ctx context.Context, err error) error {
	var denied *registration.AccessDeniedError
	var expired *registration.ExpiredError
	var requestErr *url.Error
	switch {
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("bot registration timed out: %w", context.DeadlineExceeded)
	case errors.As(err, &denied):
		return errors.New("bot registration was denied")
	case errors.As(err, &expired):
		return errors.New("bot registration QR code expired")
	case errors.As(err, &requestErr):
		return errors.New("could not reach the bot registration service")
	default:
		return errors.New("bot registration failed")
	}
}

const (
	registrationIdle      = "idle"
	registrationStarting  = "starting"
	registrationPending   = "pending"
	registrationCompleted = "completed"
	registrationFailed    = "failed"
)

type botRegistrationStatus struct {
	Status    string `json:"status"`
	QRURL     string `json:"qrUrl,omitempty"`
	ExpiresIn int    `json:"expiresIn,omitempty"`
	*BotRegistrationSummary
	Error string `json:"error,omitempty"`
}

type botRegistrationSession struct {
	status botRegistrationStatus
	ready  chan struct{}
	done   chan struct{}
}

func (b *Bridge) startBotRegistration(w http.ResponseWriter, r *http.Request) {
	input, ok := readRequest[struct {
		BotRegistrationOptions
		Timeout *string `json:"timeout"`
	}](w, r, true)
	if !ok {
		return
	}
	opts := input.BotRegistrationOptions
	opts.Timeout = DefaultBotRegistrationTimeout
	if input.Timeout != nil {
		timeout, err := time.ParseDuration(*input.Timeout)
		if err != nil {
			writeError(w, http.StatusBadRequest, errors.New("timeout must be a Go duration such as 10m"))
			return
		}
		opts.Timeout = timeout
	}
	if err := opts.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	b.registrationMu.Lock()
	if b.ctx.Err() != nil {
		b.registrationMu.Unlock()
		writeError(w, http.StatusServiceUnavailable, errors.New("bridge is shutting down"))
		return
	}
	if active := b.registration; active != nil && (active.status.Status == registrationStarting || active.status.Status == registrationPending) {
		b.registrationMu.Unlock()
		writeError(w, http.StatusConflict, errors.New("bot registration is in progress"))
		return
	}
	session := &botRegistrationSession{
		status: botRegistrationStatus{Status: registrationStarting}, ready: make(chan struct{}), done: make(chan struct{}),
	}
	b.registration = session
	b.registrationMu.Unlock()
	go b.runBotRegistration(session, opts)

	// Return the QR code when it arrives promptly. Slow starts can be polled too.
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-session.ready:
	case <-timer.C:
	case <-r.Context().Done():
		return
	}
	b.registrationMu.Lock()
	status := session.status
	b.registrationMu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusAccepted, status)
}

func (b *Bridge) botRegistrationStatus(w http.ResponseWriter, _ *http.Request) {
	b.registrationMu.Lock()
	status := botRegistrationStatus{Status: registrationIdle}
	if b.registration != nil {
		status = b.registration.status
	}
	b.registrationMu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, status)
}

func (b *Bridge) runBotRegistration(session *botRegistrationSession, opts BotRegistrationOptions) {
	defer close(session.done)
	result, err := b.RegisterBot(b.ctx, opts, func(_ context.Context, info *registration.QRCodeInfo) {
		b.setBotRegistrationStatus(session, botRegistrationStatus{Status: registrationPending, QRURL: info.URL, ExpiresIn: info.ExpireIn})
	}, b.registrationRunner)
	if err != nil {
		b.setBotRegistrationStatus(session, botRegistrationStatus{Status: registrationFailed, Error: err.Error()})
		return
	}
	b.setBotRegistrationStatus(session, botRegistrationStatus{Status: registrationCompleted, BotRegistrationSummary: &result})
}

func (b *Bridge) setBotRegistrationStatus(session *botRegistrationSession, status botRegistrationStatus) {
	b.registrationMu.Lock()
	defer b.registrationMu.Unlock()
	if session.status.Status == registrationStarting {
		close(session.ready)
	}
	session.status = status
}

func (b *Bridge) waitForBotRegistration() {
	b.registrationMu.Lock()
	session := b.registration
	b.registrationMu.Unlock()
	if session != nil {
		<-session.done
	}
}
