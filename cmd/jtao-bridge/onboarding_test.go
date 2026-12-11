package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/scene/registration"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

func onboardingFixture(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("JTAO_BRIDGE_CONFIG", filepath.Join(dir, "config.json"))
	t.Setenv("JTAO_BRIDGE_DB", filepath.Join(dir, "bridge.db"))
	t.Setenv("JTAO_BRIDGE_CREDENTIALS", filepath.Join(dir, "credentials.json"))
	t.Setenv("LARK_APP_ID", "")
	t.Setenv("LARK_APP_SECRET", "")
}

func TestInitWithoutBotRegistration(t *testing.T) {
	for _, args := range [][]string{{"init"}, {"init", "--skip-bot"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			onboardingFixture(t)
			cmd := newRootCommand(func(context.Context, *registration.Options) (*registration.RegisterAppResult, error) {
				t.Fatal("non-interactive init tried to register a bot")
				return nil, nil
			})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetIn(strings.NewReader(""))
			cmd.SetArgs(args)
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			var paths map[string]string
			if err := json.Unmarshal(out.Bytes(), &paths); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"configPath", "databasePath"} {
				if _, err := os.Stat(paths[key]); err != nil {
					t.Fatalf("%s: %v", key, err)
				}
			}
			if _, err := config.LoadCredentials(); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("credentials should be absent: %v", err)
			}
		})
	}
}

func TestInteractiveInitChecksCredentialsAndSkipFlag(t *testing.T) {
	onboardingFixture(t)
	if create, err := shouldRegisterBot(false, false, true); err != nil || !create {
		t.Fatalf("interactive init without credentials: register = %v, error = %v", create, err)
	}
	if create, err := shouldRegisterBot(false, true, true); err != nil || create {
		t.Fatalf("interactive init with --skip-bot: register = %v, error = %v", create, err)
	}
	if err := config.SaveCredentials(config.Credentials{LarkAppID: "cli_saved", LarkAppSecret: "saved-secret"}); err != nil {
		t.Fatal(err)
	}
	if create, err := shouldRegisterBot(false, false, true); err != nil || create {
		t.Fatalf("interactive init with stored credentials: register = %v, error = %v", create, err)
	}
	if err := os.Remove(os.Getenv("JTAO_BRIDGE_CREDENTIALS")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LARK_APP_ID", "cli_env")
	t.Setenv("LARK_APP_SECRET", "env-secret")
	if create, err := shouldRegisterBot(false, false, true); err != nil || create {
		t.Fatalf("interactive init with environment credentials: register = %v, error = %v", create, err)
	}
}

func TestCLIOnboardingCommandsRegisterAndSaveBot(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		namePrefill string
		descPrefill string
		brand       string
		domain      string
		timeout     time.Duration
	}{
		{"init", []string{"init", "--create-bot", "--name", "QA Bot", "--desc", "Triage", "--brand", "lark", "--timeout", "45s"},
			"QA Bot", "Triage", "lark", "https://accounts.larksuite.com", 45 * time.Second},
		{"bot create", []string{"bot", "create"}, "{user}的 Bug 专员", "", "feishu", "https://accounts.feishu.cn", 10 * time.Minute},
		{"auth login lark --new", []string{"auth", "login", "lark", "--new"}, "{user}的 Bug 专员", "", "feishu", "https://accounts.feishu.cn", 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onboardingFixture(t)
			cfg := config.Default()
			cfg.AllowedChatIDs = []string{"oc_keep"}
			if err := config.Save(cfg); err != nil {
				t.Fatal(err)
			}
			if err := config.SaveCredentials(config.Credentials{LarkAppID: "cli_old", LarkAppSecret: "old-secret"}); err != nil {
				t.Fatal(err)
			}
			const qrURL = "https://accounts.example/authorize"
			const secret = "new-app-secret"
			var out, messages bytes.Buffer
			cmd := newRootCommand(func(ctx context.Context, opts *registration.Options) (*registration.RegisterAppResult, error) {
				if !opts.CreateOnly || opts.Domain != tc.domain || opts.AppPreset.Name != tc.namePrefill || opts.AppPreset.Desc == "" || (tc.descPrefill != "" && opts.AppPreset.Desc != tc.descPrefill) {
					t.Fatalf("registration preset = %+v, createOnly = %v, domain = %s", opts.AppPreset, opts.CreateOnly, opts.Domain)
				}
				deadline, ok := ctx.Deadline()
				if remaining := time.Until(deadline); !ok || remaining > tc.timeout || remaining < tc.timeout-time.Second {
					t.Fatalf("registration deadline = %v, want %v from now", deadline, tc.timeout)
				}
				opts.OnQRCode(&registration.QRCodeInfo{URL: qrURL, ExpireIn: 60})
				if !strings.Contains(messages.String(), qrURL) || out.Len() != 0 {
					t.Fatal("expected the QR URL before the registration summary")
				}
				return &registration.RegisterAppResult{
					ClientID: "cli_new", ClientSecret: secret,
					UserInfo: &registration.UserInfo{OpenID: "ou_registered", TenantBrand: tc.brand},
				}, nil
			})
			cmd.SetOut(&out)
			cmd.SetErr(&messages)
			cmd.SetIn(strings.NewReader(""))
			cmd.SetArgs(tc.args)
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			var summary map[string]string
			if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{
				"appId": "cli_new", "ownerOpenId": "ou_registered", "tenantBrand": tc.brand,
				"configPath": os.Getenv("JTAO_BRIDGE_CONFIG"), "credentialsPath": os.Getenv("JTAO_BRIDGE_CREDENTIALS"),
			}
			if !reflect.DeepEqual(summary, want) || strings.Contains(out.String()+messages.String(), secret) {
				t.Fatal("unexpected registration summary or secret in CLI output")
			}
			saved, err := config.Load()
			if err != nil || saved.ChannelMode != config.ChannelModeSDKWS || saved.OwnerOpenID != "ou_registered" || !saved.BotEnabled || !reflect.DeepEqual(saved.AllowedChatIDs, cfg.AllowedChatIDs) {
				t.Fatalf("saved config = %+v, error = %v", saved, err)
			}
			credentials, err := config.LoadCredentials()
			if err != nil || credentials.LarkAppID != "cli_new" || credentials.LarkAppSecret != secret || credentials.TenantBrand != tc.brand {
				t.Fatal("new credentials were not saved")
			}
			info, err := os.Stat(want["credentialsPath"])
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatalf("credentials mode = %o, want 0600", info.Mode().Perm())
			}
		})
	}
}

func TestCLIRegistrationKeepsStdoutJSONWithSDK(t *testing.T) {
	onboardingFixture(t)
	accounts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("action") {
		case "begin":
			_, _ = io.WriteString(w, `{"device_code":"fixture","verification_uri_complete":"https://accounts.feishu.cn/verify","expire_in":60}`)
		case "poll":
			_, _ = io.WriteString(w, `{"client_id":"cli_new","client_secret":"fixture-secret","user_info":{"open_id":"ou_new","tenant_brand":"feishu"}}`)
		default:
			t.Errorf("unexpected SDK request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer accounts.Close()
	outDir := t.TempDir()
	stdout, err := os.Create(filepath.Join(outDir, "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	stderr, err := os.Create(filepath.Join(outDir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	previousOut, previousErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdout, stderr
	defer func() { os.Stdout, os.Stderr = previousOut, previousErr }()

	cmd := newRootCommand(func(ctx context.Context, opts *registration.Options) (*registration.RegisterAppResult, error) {
		opts.Domain = accounts.URL
		return runCLIRegistration(ctx, opts)
	})
	cmd.SetArgs([]string{"init", "--create-bot", "--timeout", "10s"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	output, err := os.ReadFile(stdout.Name())
	if err != nil {
		t.Fatal(err)
	}
	var summary map[string]string
	if err := json.Unmarshal(output, &summary); err != nil || summary["appId"] != "cli_new" || summary["ownerOpenId"] != "ou_new" {
		t.Fatalf("stdout should contain only the registration summary: %v", err)
	}
	messages, err := os.ReadFile(stderr.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(messages, []byte("https://accounts.feishu.cn/verify")) || bytes.Contains(messages, []byte("fixture-secret")) || bytes.Contains(output, []byte("fixture-secret")) {
		t.Fatal("stderr should contain the scan URL and both streams should omit the app secret")
	}
}

func TestCLIRejectsInvalidOnboardingFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"init", "--create-bot", "--skip-bot"}, "none of the others can be"},
		{[]string{"bot", "create", "--brand", "unknown"}, "brand must be feishu or lark"},
		{[]string{"bot", "create", "--timeout", "0s"}, "timeout must be positive"},
		{[]string{"auth", "login", "meegle", "--new"}, "--new applies to Lark login"},
	} {
		cmd := newRootCommand(func(context.Context, *registration.Options) (*registration.RegisterAppResult, error) {
			t.Fatal("invalid inputs started registration")
			return nil, nil
		})
		cmd.SetArgs(tc.args)
		if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: error = %v, want %q", tc.args, err, tc.want)
		}
	}
}
