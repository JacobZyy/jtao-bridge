package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type TriageMode string

const (
	TriageModeT3Thread      TriageMode = "t3_thread"
	TriageModeCodexHeadless TriageMode = "codex_headless"
)

func (cfg Config) EffectiveTriageMode() TriageMode {
	switch mode := TriageMode(strings.TrimSpace(os.Getenv("JTAO_BRIDGE_TRIAGE_MODE"))); mode {
	case TriageModeT3Thread, TriageModeCodexHeadless:
		return mode
	}
	if cfg.TriageMode == TriageModeT3Thread {
		return cfg.TriageMode
	}
	return TriageModeCodexHeadless
}

type ChannelMode string

const (
	ChannelModeLarkCLI ChannelMode = "lark_cli"
	ChannelModeSDKWS   ChannelMode = "sdk_ws"
)

type RepoRole string

const (
	RepoRoleFrontend  RepoRole = "frontend"
	RepoRoleBackend   RepoRole = "backend"
	RepoRoleFullstack RepoRole = "fullstack"
)

type DeliveryMode string

const (
	DeliveryModeMergeAndPush  DeliveryMode = "merge_and_push"
	DeliveryModeBranchRelease DeliveryMode = "branch_release"
	DeliveryModeLocalOnly     DeliveryMode = "local_only"
)

type Config struct {
	OwnerOpenID               string             `json:"ownerOpenId"`
	AllowedChatIDs            []string           `json:"allowedChatIds"`
	ChannelMode               ChannelMode        `json:"channelMode"`
	BotEnabled                bool               `json:"botEnabled"`
	TriageMode                TriageMode         `json:"triageMode,omitempty"`
	AutoDispatchFix           bool               `json:"autoDispatchFix"`
	MeeglePollIntervalMinutes *int               `json:"meeglePollIntervalMinutes,omitempty"`
	OnlyAssignedToMe          *bool              `json:"onlyAssignedToMe,omitempty"`
	GroupChatMuted            *bool              `json:"groupChatMuted,omitempty"`
	Projects                  []BugProjectConfig `json:"projects"`
	RepoResolverCommand       []string           `json:"repoResolverCommand"`
	WorkspaceRoots            []string           `json:"workspaceRoots"`
}

type BugProjectConfig struct {
	ID                    string       `json:"id"`
	Name                  string       `json:"name"`
	MeegleProjectKey      string       `json:"meegleProjectKey"`
	MeegleSimpleName      string       `json:"meegleSimpleName,omitempty"`
	MeegleStoryID         string       `json:"meegleStoryId,omitempty"`
	MeegleStoryName       string       `json:"meegleStoryName,omitempty"`
	MeegleStoryURL        string       `json:"meegleStoryUrl,omitempty"`
	MeegleStoryFieldKey   string       `json:"meegleStoryFieldKey,omitempty"`
	FeishuChatIDs         []string     `json:"feishuChatIds"`
	WorkspaceRoot         string       `json:"workspaceRoot"`
	StoryWorkspaceRoot    string       `json:"storyWorkspaceRoot,omitempty"`
	RepoRole              RepoRole     `json:"repoRole"`
	TargetBranch          string       `json:"targetBranch,omitempty"`
	BoundRepos            []BoundRepo  `json:"boundRepos,omitempty"`
	OwnedPaths            []string     `json:"ownedPaths"`
	APIClientPaths        []string     `json:"apiClientPaths"`
	DeliveryMode          DeliveryMode `json:"deliveryMode"`
	MeegleBugType         string       `json:"meegleBugType"`
	MeegleResolveFieldKey string       `json:"meegleResolveFieldKey"`
	MeegleRoleHints       []string     `json:"meegleRoleHints,omitempty"`
	Enabled               bool         `json:"enabled"`
	Archived              bool         `json:"archived,omitempty"`
}

// ProjectMapping is the project configuration shared by a story and its repositories.
type ProjectMapping = BugProjectConfig

type BoundRepo struct {
	Name          string   `json:"name"`
	WorkspaceRoot string   `json:"workspaceRoot,omitempty"`
	Branch        string   `json:"branch,omitempty"`
	RepoRole      RepoRole `json:"repoRole,omitempty"`
	GitURL        string   `json:"gitUrl,omitempty"`
	State         string   `json:"state,omitempty"`
}

func Default() Config {
	return Config{
		ChannelMode:         ChannelModeLarkCLI,
		AllowedChatIDs:      []string{},
		Projects:            []BugProjectConfig{},
		RepoResolverCommand: []string{},
		WorkspaceRoots:      []string{},
	}
}

func (cfg Config) PollIntervalMinutes() int {
	if cfg.MeeglePollIntervalMinutes == nil {
		return 20
	}
	return max(0, *cfg.MeeglePollIntervalMinutes)
}

func (cfg Config) PollInterval() time.Duration {
	return time.Duration(cfg.PollIntervalMinutes()) * time.Minute
}

func (cfg Config) SyncOnlyAssignedToMe() bool {
	return cfg.OnlyAssignedToMe == nil || *cfg.OnlyAssignedToMe
}

func (cfg Config) IsGroupChatMuted() bool {
	return cfg.GroupChatMuted == nil || *cfg.GroupChatMuted
}

func ConfigPath() (string, error) {
	return bridgePath("JTAO_BRIDGE_CONFIG", "config.json")
}

func DBPath() (string, error) {
	return bridgePath("JTAO_BRIDGE_DB", "bridge.db")
}

func bridgePath(env, filename string) (string, error) {
	if path := os.Getenv(env); path != "" {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for %s: %w", filename, err)
	}
	return filepath.Join(home, ".jtao-bridge", filename), nil
}

func Load() (Config, error) {
	path, err := ConfigPath()
	if err != nil {
		return Config{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %q: %w", path, err)
	}
	return decodeConfig(path, data)
}

func decodeConfig(path string, data []byte) (Config, error) {
	defaults := Default()
	cfg := &defaults
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("decode config %q: %w", path, err)
	}
	if cfg == nil {
		return Config{}, fmt.Errorf("config %q must be a JSON object", path)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("validate config %q: %w", path, err)
	}
	return *cfg, nil
}

func Save(cfg Config) error {
	return save(cfg, true)
}

// Initialize creates the default config if another process has not created it yet.
func Initialize() error {
	return save(Default(), false)
}

func save(cfg Config, replace bool) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	return saveJSON(path, "config", cfg, replace)
}

func saveJSON(path, kind string, value any, replace bool) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", kind, err)
	}
	return saveFile(path, kind, append(data, '\n'), replace)
}

func saveFile(path, kind string, data []byte, replace bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s directory %q: %w", kind, dir, err)
	}
	file, err := os.CreateTemp(dir, "."+kind+"-*")
	if err != nil {
		return fmt.Errorf("create temporary %s in %q: %w", kind, dir, err)
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("write %s %q: %w", kind, path, err)
	}
	if replace {
		if err := os.Rename(file.Name(), path); err != nil {
			return fmt.Errorf("replace %s %q: %w", kind, path, err)
		}
	} else if err := os.Link(file.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create %s %q: %w", kind, path, err)
	}
	return nil
}

func (cfg Config) Validate() error {
	if minutes := cfg.MeeglePollIntervalMinutes; minutes != nil && (*minutes < 0 || *minutes > 1440) {
		return errors.New("meeglePollIntervalMinutes must be between 0 and 1440")
	}
	switch cfg.TriageMode {
	case "", TriageModeCodexHeadless, TriageModeT3Thread:
	default:
		return fmt.Errorf("invalid triageMode %q", cfg.TriageMode)
	}
	switch cfg.ChannelMode {
	case ChannelModeLarkCLI, ChannelModeSDKWS:
	default:
		return fmt.Errorf("invalid channelMode %q", cfg.ChannelMode)
	}
	if cfg.BotEnabled && cfg.OwnerOpenID == "" {
		return errors.New("ownerOpenId is required when botEnabled is true")
	}
	if strings.TrimSpace(cfg.OwnerOpenID) != cfg.OwnerOpenID {
		return errors.New("ownerOpenId must be an ID without surrounding whitespace")
	}
	if err := validateChatIDs("allowedChatIds", cfg.AllowedChatIDs); err != nil {
		return err
	}
	for i, root := range cfg.WorkspaceRoots {
		if !filepath.IsAbs(root) {
			return fmt.Errorf("workspaceRoots[%d] must be an absolute path", i)
		}
	}

	projectIDs := make(map[string]struct{}, len(cfg.Projects))
	for i, project := range cfg.Projects {
		if err := project.validate(); err != nil {
			return fmt.Errorf("projects[%d]: %w", i, err)
		}
		if _, exists := projectIDs[project.ID]; exists {
			return fmt.Errorf("duplicate project id %q", project.ID)
		}
		projectIDs[project.ID] = struct{}{}
	}
	return nil
}

func (cfg Config) EffectiveAllowedChatIDs() []string {
	ids := make([]string, 0, len(cfg.AllowedChatIDs))
	seen := make(map[string]struct{}, len(cfg.AllowedChatIDs))
	add := func(chatIDs []string) {
		for _, id := range chatIDs {
			if _, exists := seen[id]; !exists {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	add(cfg.AllowedChatIDs)
	for _, project := range cfg.Projects {
		if project.Enabled {
			add(project.FeishuChatIDs)
		}
	}
	return ids
}

func (project BugProjectConfig) validate() error {
	if strings.TrimSpace(project.ID) == "" {
		return errors.New("id is required")
	}
	if strings.TrimSpace(project.Name) == "" {
		return errors.New("name is required")
	}
	if project.Enabled && strings.TrimSpace(project.MeegleProjectKey) == "" {
		return errors.New("meegleProjectKey is required when enabled")
	}
	if project.WorkspaceRoot != "" && !filepath.IsAbs(project.WorkspaceRoot) {
		return errors.New("workspaceRoot must be an absolute path")
	}
	switch project.RepoRole {
	case RepoRoleFrontend, RepoRoleBackend, RepoRoleFullstack:
	default:
		return fmt.Errorf("invalid repoRole %q", project.RepoRole)
	}
	switch project.DeliveryMode {
	case DeliveryModeMergeAndPush, DeliveryModeBranchRelease, DeliveryModeLocalOnly:
	default:
		return fmt.Errorf("invalid deliveryMode %q", project.DeliveryMode)
	}
	if err := validateChatIDs("feishuChatIds", project.FeishuChatIDs); err != nil {
		return err
	}
	if err := validateLocalPaths("ownedPaths", project.OwnedPaths); err != nil {
		return err
	}
	return validateLocalPaths("apiClientPaths", project.APIClientPaths)
}

func validateChatIDs(field string, ids []string) error {
	for i, id := range ids {
		if id == "" || strings.TrimSpace(id) != id {
			return fmt.Errorf("%s[%d] must be a non-empty chat ID without surrounding whitespace", field, i)
		}
	}
	return nil
}

func validateLocalPaths(field string, paths []string) error {
	for i, path := range paths {
		if !filepath.IsLocal(path) {
			return fmt.Errorf("%s[%d] must be a path within workspaceRoot", field, i)
		}
	}
	return nil
}
