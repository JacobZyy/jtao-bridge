package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/scene/registration"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

const (
	startRegistrationRoute  = "/api/bot/register/start"
	registrationStatusRoute = "/api/bot/register/status"
	registrationTestSecret  = "fixture-registration-secret"
)

func registrationResponse(t *testing.T, w *httptest.ResponseRecorder) botRegistrationStatus {
	t.Helper()
	if strings.Contains(w.Body.String(), registrationTestSecret) || strings.Contains(strings.ToLower(w.Body.String()), "appsecret") {
		t.Fatal("registration response exposed the app secret")
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("registration response should not be cached")
	}
	return responseAs[botRegistrationStatus](t, w)
}

func waitForRegistrationStatus(t *testing.T, b *Bridge, want string) botRegistrationStatus {
	t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		status := registrationResponse(t, request(t, b, http.MethodGet, registrationStatusRoute, "", http.StatusOK))
		if status.Status == want {
			return status
		}
		if status.Status == registrationCompleted || status.Status == registrationFailed {
			t.Fatalf("registration status = %+v, want %q", status, want)
		}
		select {
		case <-tick.C:
		case <-timeout.C:
			t.Fatalf("registration status = %q, want %q", status.Status, want)
		}
	}
}

func TestHTTPBotRegistrationStartsAndRestartsSDKListener(t *testing.T) {
	b := bridgeFixture(t)
	b.serving = true
	const qrURL = "https://accounts.example/qr"
	approve := make(chan struct{})
	var attempts atomic.Int32
	b.registrationRunner = func(ctx context.Context, opts *registration.Options) (*registration.RegisterAppResult, error) {
		attempt := attempts.Add(1)
		if opts.Domain != "https://accounts.larksuite.com" || opts.AppPreset.Name != "QA" || opts.AppPreset.Desc != "Bug intake" || !opts.CreateOnly {
			t.Errorf("registration options have wrong domain, preset or mode: %+v", opts)
		}
		opts.OnQRCode(&registration.QRCodeInfo{URL: qrURL, ExpireIn: 60})
		select {
		case <-approve:
			return &registration.RegisterAppResult{
				ClientID: fmt.Sprintf("cli_bot_%d", attempt), ClientSecret: registrationTestSecret,
				UserInfo: &registration.UserInfo{OpenID: "ou_registered", TenantBrand: "lark"},
			}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	type startedListener struct {
		appID string
		testListener
	}
	listeners := make(chan startedListener, 2)
	b.channel = func(mode config.ChannelMode) (gateway.ChannelAdapter, error) {
		if mode != config.ChannelModeSDKWS {
			return nil, fmt.Errorf("unexpected adapter mode %q", mode)
		}
		credentials, err := config.ResolveLarkCredentials()
		if err != nil {
			return nil, err
		}
		if credentials.TenantBrand != "lark" || credentials.LarkAppSecret != registrationTestSecret {
			return nil, errors.New("SDK adapter did not receive the new credentials")
		}
		listener := testListener{started: make(chan struct{}), stopped: make(chan struct{})}
		listeners <- startedListener{appID: credentials.LarkAppID, testListener: listener}
		return listener, nil
	}
	idle := registrationResponse(t, request(t, b, http.MethodGet, registrationStatusRoute, "", http.StatusOK))
	if idle.Status != registrationIdle {
		t.Fatalf("initial status = %+v", idle)
	}
	health := responseAs[Health](t, request(t, b, http.MethodGet, "/api/health", "", http.StatusOK))
	if health.Lark.HasCredentials || health.Lark.AppID != "" {
		t.Fatalf("health without credentials = %+v", health.Lark)
	}

	var oldListener testListener
	for _, appID := range []string{"cli_bot_1", "cli_bot_2"} {
		ctx, cancel := context.WithCancel(t.Context())
		body := `{"brand":"lark","name":"QA","desc":"Bug intake","timeout":"30s"}`
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, startRegistrationRoute, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		b.Handler().ServeHTTP(w, req)
		cancel()
		if w.Code != http.StatusAccepted {
			t.Fatalf("start status = %d, want 202", w.Code)
		}
		pending := registrationResponse(t, w)
		if pending.Status != registrationPending || pending.QRURL != qrURL || pending.ExpiresIn != 60 || pending.BotRegistrationSummary != nil {
			t.Fatalf("pending status = %+v", pending)
		}
		if polled := registrationResponse(t, request(t, b, http.MethodGet, registrationStatusRoute, "", http.StatusOK)); polled != pending {
			t.Fatalf("polled status = %+v, want %+v", polled, pending)
		}
		post(t, b, startRegistrationRoute, "{}", http.StatusConflict)
		post(t, b, "/api/bugs/config", `{"allowedChatIds":["oc_keep"]}`, http.StatusOK)
		select {
		case approve <- struct{}{}:
		case <-time.After(3 * time.Second):
			t.Fatal("registration stopped when the POST request ended")
		}
		completed := waitForRegistrationStatus(t, b, registrationCompleted)
		if completed.BotRegistrationSummary == nil || *completed.BotRegistrationSummary != (BotRegistrationSummary{AppID: appID, OwnerOpenID: "ou_registered", TenantBrand: "lark"}) || completed.QRURL != "" {
			t.Fatalf("completed status = %+v", completed)
		}
		select {
		case listener := <-listeners:
			if listener.appID != appID {
				t.Fatalf("SDK listener started for %q, want %q", listener.appID, appID)
			}
			select {
			case <-listener.started:
			case <-time.After(3 * time.Second):
				t.Fatal("SDK listener did not become ready")
			}
			if oldListener.stopped != nil {
				select {
				case <-oldListener.stopped:
				default:
					t.Fatal("previous SDK listener did not stop")
				}
			}
			oldListener = listener.testListener
		case <-time.After(3 * time.Second):
			t.Fatal("SDK listener was not started")
		}
		healthResponse := request(t, b, http.MethodGet, "/api/health", "", http.StatusOK)
		health := responseAs[Health](t, healthResponse)
		if !health.Lark.HasCredentials || health.Lark.AppID != appID || !health.Lark.Ready || health.Lark.Mode != config.ChannelModeSDKWS {
			t.Fatalf("SDK health = %+v", health.Lark)
		}
		if strings.Contains(healthResponse.Body.String(), registrationTestSecret) {
			t.Fatal("health exposed the app secret")
		}
		saved, err := config.Load()
		if err != nil || saved.ChannelMode != config.ChannelModeSDKWS || saved.OwnerOpenID != "ou_registered" || !saved.BotEnabled ||
			len(saved.Projects) != 1 || len(saved.AllowedChatIDs) != 1 || saved.AllowedChatIDs[0] != "oc_keep" {
			t.Fatalf("persisted config = %+v, error = %v", saved, err)
		}
	}
	if attempts.Load() != 2 {
		t.Fatalf("started %d registrations, want 2", attempts.Load())
	}
}

func TestHTTPBotRegistrationFailures(t *testing.T) {
	b := bridgeFixture(t)
	for _, body := range []string{`{"brand":"invalid"}`, `{"timeout":"soon"}`, `{"timeout":"0s"}`, `{"appSecret":"ignored"}`} {
		post(t, b, startRegistrationRoute, body, http.StatusBadRequest)
	}
	b.registrationRunner = func(_ context.Context, _ *registration.Options) (*registration.RegisterAppResult, error) {
		return nil, &registration.AccessDeniedError{RegisterAppError: &registration.RegisterAppError{
			Code: "access_denied", Description: registrationTestSecret,
		}}
	}
	denied := registrationResponse(t, post(t, b, startRegistrationRoute, "", http.StatusAccepted))
	if denied.Status != registrationFailed || denied.Error != "bot registration was denied" {
		t.Fatalf("denied registration = %+v", denied)
	}
	b.registrationRunner = func(ctx context.Context, opts *registration.Options) (*registration.RegisterAppResult, error) {
		opts.OnQRCode(&registration.QRCodeInfo{URL: "https://accounts.example/qr", ExpireIn: 60})
		<-ctx.Done()
		return nil, ctx.Err()
	}
	registrationResponse(t, post(t, b, startRegistrationRoute, `{"timeout":"20ms"}`, http.StatusAccepted))
	failed := waitForRegistrationStatus(t, b, registrationFailed)
	if !strings.Contains(failed.Error, "timed out") || failed.QRURL != "" || failed.BotRegistrationSummary != nil {
		t.Fatalf("timed out registration = %+v", failed)
	}
	if _, err := config.LoadCredentials(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed registration created credentials: %v", err)
	}
	saved, err := config.Load()
	if err != nil || saved.BotEnabled || saved.OwnerOpenID != "ou_owner" || saved.ChannelMode != config.ChannelModeLarkCLI {
		t.Fatalf("config after failed registration = %+v, error = %v", saved, err)
	}
}

func TestHTTPHealthUsesEffectiveSDKCredentials(t *testing.T) {
	b := bridgeFixture(t)
	if err := config.SaveCredentials(config.Credentials{LarkAppID: "cli_saved", LarkAppSecret: "saved-secret"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LARK_APP_ID", "cli_env")
	t.Setenv("LARK_APP_SECRET", "env-secret")
	w := request(t, b, http.MethodGet, "/api/health", "", http.StatusOK)
	health := responseAs[Health](t, w)
	if !health.Lark.HasCredentials || health.Lark.AppID != "cli_env" {
		t.Fatalf("health did not report effective SDK credentials: %+v", health.Lark)
	}
	if strings.Contains(w.Body.String(), "saved-secret") || strings.Contains(w.Body.String(), "env-secret") {
		t.Fatal("health response exposed the app secret")
	}
}
