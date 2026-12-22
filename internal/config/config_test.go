package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSyncDefaultsAndOverrides(t *testing.T) {
	cfg, err := decodeConfig("config.json", []byte(`{"projects":[]}`))
	if err != nil || cfg.PollIntervalMinutes() != 20 || cfg.PollInterval() != 20*time.Minute ||
		!cfg.SyncOnlyAssignedToMe() || !cfg.IsGroupChatMuted() {
		t.Fatalf("legacy config = %+v, %v", cfg, err)
	}
	const disabled = `{"meeglePollIntervalMinutes":0,"onlyAssignedToMe":false,"groupChatMuted":false}`
	cfg, err = decodeConfig("config.json", []byte(disabled))
	if err != nil || cfg.PollIntervalMinutes() != 0 || cfg.PollInterval() != 0 ||
		cfg.SyncOnlyAssignedToMe() || cfg.IsGroupChatMuted() {
		t.Fatalf("explicit overrides = %+v, %v", cfg, err)
	}
	for _, minutes := range []int{-1, 1, 1440, 1441} {
		cfg.MeeglePollIntervalMinutes = &minutes
		valid := minutes >= 0 && minutes <= 1440
		if err := cfg.Validate(); (err == nil) != valid {
			t.Errorf("validate %d minutes = %v", minutes, err)
		}
		if got := cfg.PollInterval(); got != time.Duration(max(0, minutes))*time.Minute {
			t.Errorf("interval for %d = %s", minutes, got)
		}
	}
}

func TestPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("JTAO_BRIDGE_CONFIG", "")
	t.Setenv("JTAO_BRIDGE_DB", "")
	t.Setenv("JTAO_BRIDGE_CREDENTIALS", "")

	for _, tc := range []struct {
		env      string
		filename string
		path     func() (string, error)
	}{
		{"JTAO_BRIDGE_CONFIG", "config.json", ConfigPath},
		{"JTAO_BRIDGE_DB", "bridge.db", DBPath},
		{"JTAO_BRIDGE_CREDENTIALS", "credentials.json", CredentialsPath},
	} {
		t.Run(tc.env, func(t *testing.T) {
			want := filepath.Join(home, ".jtao-bridge", tc.filename)
			if got, err := tc.path(); err != nil || got != want {
				t.Fatalf("default path = %q, %v, want %q", got, err, want)
			}
			override := filepath.Join(home, "override", tc.filename)
			t.Setenv(tc.env, override)
			if got, err := tc.path(); err != nil || got != override {
				t.Fatalf("override path = %q, %v, want %q", got, err, override)
			}
		})
	}
}

func TestLoadAndSave(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("JTAO_BRIDGE_CONFIG", "")

	want := Default()
	want.ChannelMode = ChannelModeSDKWS
	want.OwnerOpenID = "ou_owner"
	want.AllowedChatIDs = []string{"oc_team"}
	want.BotEnabled = true
	want.AutoDispatchFix = true
	want.Projects = []BugProjectConfig{testProject(filepath.Join(home, "repo"))}
	want.RepoResolverCommand = []string{"resolve-repo", "--json"}
	want.WorkspaceRoots = []string{home}
	project := &want.Projects[0]
	project.MeegleSimpleName = "product"
	project.MeegleStoryID = "7207188230"
	project.MeegleStoryName = "Checkout"
	project.MeegleStoryURL = "https://project.feishu.cn/product/story/detail/7207188230"
	project.MeegleStoryFieldKey = "_field_linked_story"
	project.TargetBranch = "release"
	project.BoundRepos = []BoundRepo{{
		Name: "repo", WorkspaceRoot: project.WorkspaceRoot, Branch: "release", RepoRole: RepoRoleFrontend,
		GitURL: "https://git.example.invalid/team/repo", State: "mapped",
	}}
	if err := Save(want); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(home, ".jtao-bridge", "config.json")
	file, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && file.Mode().Perm() != 0o600 {
		t.Fatalf("config permissions = %v, want 0600", file.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{
		`"ownerOpenId"`, `"allowedChatIds"`, `"channelMode"`, `"meegleProjectKey"`, `"feishuChatIds"`,
		`"repoResolverCommand"`, `"workspaceRoots"`, `"meegleSimpleName"`, `"meegleStoryId"`, `"meegleStoryName"`,
		`"meegleStoryUrl"`, `"meegleStoryFieldKey"`, `"targetBranch"`, `"boundRepos"`, `"branch"`, `"gitUrl"`, `"state"`,
	} {
		if !strings.Contains(string(data), field) {
			t.Errorf("config is missing JSON field %s", field)
		}
	}
	assertLoaded(t, want)

	invalid := want
	invalid.OwnerOpenID = ""
	if err := Save(invalid); err == nil {
		t.Fatal("saved enabled bot without an owner")
	}
	assertLoaded(t, want)

	want.BotEnabled = false
	if err := Save(want); err != nil {
		t.Fatal(err)
	}
	assertLoaded(t, want)
}

func TestLoadFromOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "override.json")
	t.Setenv("JTAO_BRIDGE_CONFIG", path)
	if _, err := Load(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load() error = %v, want os.ErrNotExist", err)
	}
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	assertLoaded(t, Default())
	for _, tc := range []struct {
		data  string
		error string
	}{
		{`null`, "JSON object"},
		{`{} {}`, "decode config"},
		{`{"allowedChatIds":"oc_team"}`, "decode config"},
		{`{"channelMode":"unsupported"}`, "channelMode"},
		{`{"botEnabled":true}`, "ownerOpenId"},
	} {
		if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.error) {
			t.Errorf("Load(%s) error = %v, want %q", tc.data, err, tc.error)
		}
	}
	if err := Save(Default()); err != nil {
		t.Fatal(err)
	}
	assertLoaded(t, Default())
}

func TestValidate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	for _, tc := range []struct {
		field  string
		change func(*Config)
	}{
		{"ownerOpenId", func(c *Config) { c.OwnerOpenID = " ou_owner" }},
		{"allowedChatIds", func(c *Config) { c.AllowedChatIDs = []string{" "} }},
		{"workspaceRoots[1]", func(c *Config) { c.WorkspaceRoots = []string{root, "relative/parent"} }},
		{"workspaceRoots[0]", func(c *Config) { c.WorkspaceRoots = []string{""} }},
		{"id is required", func(c *Config) { c.Projects[0].ID = "" }},
		{"name is required", func(c *Config) { c.Projects[0].Name = "" }},
		{"meegleProjectKey", func(c *Config) { c.Projects[0].MeegleProjectKey = "" }},
		{"workspaceRoot", func(c *Config) { c.Projects[0].WorkspaceRoot = "relative/repo" }},
		{"repoRole", func(c *Config) { c.Projects[0].RepoRole = "unknown" }},
		{"deliveryMode", func(c *Config) { c.Projects[0].DeliveryMode = "unknown" }},
		{"feishuChatIds", func(c *Config) { c.Projects[0].FeishuChatIDs = []string{" oc_team"} }},
		{"ownedPaths", func(c *Config) { c.Projects[0].OwnedPaths = []string{"../other-repo"} }},
		{"apiClientPaths", func(c *Config) { c.Projects[0].APIClientPaths = []string{root} }},
		{"duplicate project id", func(c *Config) { c.Projects = append(c.Projects, c.Projects[0]) }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			cfg := Default()
			cfg.Projects = []BugProjectConfig{testProject(root)}
			tc.change(&cfg)
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("Validate() error = %v, want %q", err, tc.field)
			}
		})
	}
	cfg := Default()
	cfg.BotEnabled = true
	cfg.OwnerOpenID = "ou_owner"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid owner-only bot: %v", err)
	}
	cfg.Projects = []BugProjectConfig{testProject("")}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("enabled project without a local repo: %v", err)
	}
	cfg.Projects[0].Enabled = false
	cfg.Projects[0].WorkspaceRoot = "relative/repo"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "workspaceRoot") {
		t.Fatalf("relative root on a disabled project: %v", err)
	}
}

func TestEffectiveAllowedChatIDs(t *testing.T) {
	cfg := Config{
		AllowedChatIDs: []string{"oc_explicit", "oc_shared", "oc_explicit"},
		Projects: []BugProjectConfig{
			{Enabled: true, FeishuChatIDs: []string{"oc_shared", "oc_first", "oc_first"}},
			{Enabled: false, FeishuChatIDs: []string{"oc_disabled"}},
			{Enabled: true, FeishuChatIDs: []string{"oc_second", "oc_first"}},
		},
	}
	want := []string{"oc_explicit", "oc_shared", "oc_first", "oc_second"}
	got := cfg.EffectiveAllowedChatIDs()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("allowed chats = %v, want %v", got, want)
	}
	got[0] = "oc_changed"
	if cfg.AllowedChatIDs[0] != "oc_explicit" {
		t.Fatal("computed allowlist aliases config")
	}
}

func testProject(root string) BugProjectConfig {
	return BugProjectConfig{
		ID:                    "frontend",
		Name:                  "Frontend",
		MeegleProjectKey:      "frontend_key",
		FeishuChatIDs:         []string{"oc_project"},
		WorkspaceRoot:         root,
		RepoRole:              RepoRoleFrontend,
		OwnedPaths:            []string{"src/"},
		APIClientPaths:        []string{"src/api/"},
		DeliveryMode:          DeliveryModeLocalOnly,
		MeegleBugType:         "issue",
		MeegleResolveFieldKey: "resolution_reason",
		MeegleRoleHints:       []string{"Web UI"},
		Enabled:               true,
	}
}

func assertLoaded(t *testing.T, want Config) {
	t.Helper()
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Load() = %#v, want %#v", got, want)
	}
}

func TestEffectiveTriageMode(t *testing.T) {
	for _, env := range []string{"", "codex_headless", "t3_thread", "invalid"} {
		t.Setenv("JTAO_BRIDGE_TRIAGE_MODE", env)
		for _, saved := range []string{`{}`, `{"triage_mode":"codex_headless"}`, `{"triageMode":""}`, `{"triageMode":"codex_headless"}`, `{"triageMode":"t3_thread"}`} {
			cfg, err := decodeConfig("config.json", []byte(saved))
			if err != nil || cfg.TriageMode != "t3_thread" || cfg.EffectiveTriageMode() != "t3_thread" {
				t.Fatalf("env=%q saved=%s got %q, %v", env, saved, cfg.TriageMode, err)
			}
		}
	}
	cfg := Default()
	cfg.TriageMode = "invalid"
	if cfg.Validate() == nil {
		t.Fatal("accepted invalid mode")
	}
}
