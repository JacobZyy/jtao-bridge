package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSaveAndLoadCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "credentials.json")
	t.Setenv("JTAO_BRIDGE_CREDENTIALS", path)
	want := Credentials{
		LarkAppID:     "cli_stored",
		LarkAppSecret: "fixture-secret",
		TenantBrand:   "feishu",
		CreatedAt:     time.Date(2026, time.December, 10, 0, 0, 0, 0, time.UTC),
	}
	if err := SaveCredentials(want); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadCredentials(); err != nil || got != want {
		t.Fatalf("saved credentials did not round trip: %v", err)
	}
	oldFile, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if oldFile.Mode().Perm() != 0o600 {
			t.Fatalf("credentials permissions = %v, want 0600", oldFile.Mode().Perm())
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	want.LarkAppSecret = "rotated-fixture-secret"
	if err := SaveCredentials(want); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadCredentials(); err != nil || got != want {
		t.Fatalf("rotated credentials did not round trip: %v", err)
	}
	newFile, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if newFile.Mode().Perm() != 0o600 || os.SameFile(oldFile, newFile) {
			t.Fatalf("credentials were not atomically replaced with 0600 permissions")
		}
	}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), want.LarkAppSecret) || strings.Contains(string(data), "larkAppSecret") {
		t.Fatal("marshaling Credentials exposed the secret")
	}
}

func TestResolveLarkCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("JTAO_BRIDGE_CREDENTIALS", path)
	t.Setenv("LARK_APP_ID", "cli_env")
	t.Setenv("LARK_APP_SECRET", "env-fixture-secret")
	environment := Credentials{LarkAppID: "cli_env", LarkAppSecret: "env-fixture-secret"}
	if got, err := ResolveLarkCredentials(); err != nil || got != environment {
		t.Fatalf("complete environment pair requires a credentials file: %v", err)
	}

	if err := SaveCredentials(Credentials{LarkAppID: "cli_stored", LarkAppSecret: "stored-fixture-secret", TenantBrand: "feishu"}); err != nil {
		t.Fatal(err)
	}
	stored, err := LoadCredentials()
	if err != nil || stored.CreatedAt.IsZero() {
		t.Fatalf("createdAt was not set on first save: %v", err)
	}
	for _, tc := range []struct {
		name   string
		id     string
		secret string
		want   Credentials
	}{
		{name: "environment wins", id: environment.LarkAppID, secret: environment.LarkAppSecret, want: environment},
		{name: "stored pair", want: stored},
		{name: "partial environment ID", id: environment.LarkAppID, want: stored},
		{name: "partial environment secret", secret: environment.LarkAppSecret, want: stored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LARK_APP_ID", tc.id)
			t.Setenv("LARK_APP_SECRET", tc.secret)
			if got, err := ResolveLarkCredentials(); err != nil || got != tc.want {
				t.Fatalf("resolved the wrong credential pair: %v", err)
			}
		})
	}
}

func TestResolveLarkCredentialsErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("JTAO_BRIDGE_CREDENTIALS", path)
	t.Setenv("LARK_APP_ID", "")
	t.Setenv("LARK_APP_SECRET", "")
	if _, err := ResolveLarkCredentials(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing credentials error = %v, want os.ErrNotExist", err)
	}
	for _, data := range []string{
		`{"larkAppId":"cli_stored"}`,
		`{"larkAppId":"cli_stored","larkAppSecret":"fixture-secret","createdAt":"fixture-secret"}`,
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveLarkCredentials(); err == nil || strings.Contains(err.Error(), "fixture-secret") {
			t.Fatal("invalid credentials should return an error without credential values")
		}
	}
}

func TestSaveCredentialsRejectsConfigPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("JTAO_BRIDGE_CONFIG", path)
	t.Setenv("JTAO_BRIDGE_CREDENTIALS", path)
	if err := SaveCredentials(Credentials{LarkAppID: "cli_stored", LarkAppSecret: "fixture-secret"}); err == nil {
		t.Fatal("saved credentials to the bridge config path")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config path should be untouched, stat error = %v", err)
	}
}

func TestSaveBotRegistrationPreservesDatabaseAtCredentialsPath(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	databasePath := filepath.Join(dir, "bridge.db")
	t.Setenv("JTAO_BRIDGE_CONFIG", configPath)
	t.Setenv("JTAO_BRIDGE_DB", databasePath)
	t.Setenv("JTAO_BRIDGE_CREDENTIALS", databasePath)
	const database = "existing database content"
	if err := os.WriteFile(databasePath, []byte(database), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveBotRegistration("ou_new", Credentials{LarkAppID: "cli_new", LarkAppSecret: "fixture-secret"}); err == nil || !strings.Contains(err.Error(), "credentials path must differ from database path") {
		t.Fatalf("registration error = %v, want a credential and database path conflict", err)
	}
	if data, err := os.ReadFile(databasePath); err != nil || string(data) != database {
		t.Fatalf("database should be preserved after failed registration: %v", err)
	}
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config should be absent after failed registration, stat error = %v", err)
	}
}

func TestSaveBotRegistrationRestoresConfigWhenCredentialsFail(t *testing.T) {
	for _, existing := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "config.json")
		t.Setenv("JTAO_BRIDGE_CONFIG", path)
		t.Setenv("JTAO_BRIDGE_CREDENTIALS", path)
		const previous = "{\n  \"ownerOpenId\": \"ou_previous\"\n}\n"
		if existing {
			if err := os.WriteFile(path, []byte(previous), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := SaveBotRegistration("ou_new", Credentials{LarkAppID: "cli_new", LarkAppSecret: "fixture-secret"}); err == nil {
			t.Fatal("registration should fail when config and credentials use the same path")
		}
		data, err := os.ReadFile(path)
		if existing && (err != nil || string(data) != previous) {
			t.Fatalf("previous config was not restored: %v", err)
		}
		if !existing && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("new config should be removed, read error = %v", err)
		}
	}
}

func TestSaveBotRegistrationRejectsAliasedConfigPath(t *testing.T) {
	dir := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Skipf("cannot create test symlink: %v", err)
	}
	path := filepath.Join(dir, "config.json")
	t.Setenv("JTAO_BRIDGE_CONFIG", path)
	t.Setenv("JTAO_BRIDGE_CREDENTIALS", filepath.Join(alias, "config.json"))
	if _, err := SaveBotRegistration("ou_new", Credentials{LarkAppID: "cli_new", LarkAppSecret: "fixture-secret"}); err == nil {
		t.Fatal("registration saved credentials to an alias of the config path")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config should be absent after failed registration: %v", err)
	}
}
