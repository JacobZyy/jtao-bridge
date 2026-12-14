package server

import (
	"context"
	"database/sql"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type Health struct {
	OK      bool         `json:"ok"`
	Version string       `json:"version"`
	Lark    LarkHealth   `json:"lark"`
	Meegle  MeegleHealth `json:"meegle"`
	Jtao    JtaoHealth   `json:"jtao"`
}

type LarkHealth struct {
	Mode           config.ChannelMode `json:"mode"`
	Connected      bool               `json:"connected"`
	Ready          bool               `json:"ready"`
	Error          string             `json:"error"`
	AppID          string             `json:"appId"`
	HasCredentials bool               `json:"hasCredentials"`
}

type MeegleHealth struct {
	Authenticated       bool   `json:"authenticated"`
	LastSyncAt          string `json:"lastSyncAt"`
	PollIntervalMinutes int    `json:"pollIntervalMinutes"`
	NextPollAt          string `json:"nextPollAt,omitempty"`
	Error               string `json:"error"`
}

type JtaoHealth struct {
	Available  bool   `json:"available"`
	BinaryPath string `json:"binaryPath"`
}

func (b *Bridge) Health(ctx context.Context) Health {
	b.configMu.Lock()
	b.mu.Lock()
	lark := b.lark
	b.mu.Unlock()
	if credentials, err := config.ResolveLarkCredentials(); err == nil {
		lark.AppID = credentials.LarkAppID
		lark.HasCredentials = true
	}
	b.configMu.Unlock()
	meegle := b.meegleHealth(ctx)
	lastSync, err := b.db.LatestAuditLog(ctx, bug.SyncAuditAction)
	if err == nil {
		meegle.LastSyncAt = lastSync.CreatedAt.Format(time.RFC3339Nano)
		if meegle.Error == "" {
			meegle.Error = lastSync.Details
		}
	} else if !errors.Is(err, sql.ErrNoRows) && meegle.Error == "" {
		meegle.Error = err.Error()
	}
	// The schedule changes more frequently than the cached auth status.
	next, minutes := b.pollSchedule(lastSync.CreatedAt)
	meegle.PollIntervalMinutes = minutes
	if !next.IsZero() {
		meegle.NextPollAt = next.UTC().Format(time.RFC3339Nano)
	}
	path, err := exec.LookPath("jtao")
	return Health{
		OK: true, Version: Version, Lark: lark, Meegle: meegle,
		Jtao: JtaoHealth{Available: err == nil, BinaryPath: path},
	}
}

func (b *Bridge) meegleHealth(ctx context.Context) MeegleHealth {
	b.authMu.Lock()
	defer b.authMu.Unlock()
	if time.Since(b.authChecked) < 15*time.Second || ctx.Err() != nil {
		return b.auth
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status, err := b.meegle.AuthStatus(probeCtx)
	if ctx.Err() != nil {
		return b.auth
	}
	b.auth = MeegleHealth{Authenticated: status.Authenticated}
	if err != nil {
		b.auth.Error = err.Error()
	}
	b.authChecked = time.Now()
	return b.auth
}

type BugCounts struct {
	Total         int `json:"total"`
	Triaging      int `json:"triaging"`
	Fixing        int `json:"fixing"`
	NeedsHuman    int `json:"needsHuman"`
	OutOfScope    int `json:"outOfScope"`
	PendingVerify int `json:"pendingVerify"`
	Resolved      int `json:"resolved"`
}

type BugOverviewSnapshot struct {
	GeneratedAt time.Time                 `json:"generatedAt"`
	Health      Health                    `json:"health"`
	Counts      BugCounts                 `json:"counts"`
	Projects    []config.BugProjectConfig `json:"projects"`
	Cards       []store.BugCardWithLinks  `json:"cards"`
}

func (b *Bridge) ListBugs(ctx context.Context) ([]store.BugCardWithLinks, error) {
	return b.db.ListBugCardsWithLinks(ctx)
}

func (b *Bridge) ListProjects() []config.BugProjectConfig {
	return wireConfig(b.currentConfig()).Projects
}

func (b *Bridge) Overview(ctx context.Context) (BugOverviewSnapshot, error) {
	cards, err := b.ListBugs(ctx)
	if err != nil {
		return BugOverviewSnapshot{}, err
	}
	counts := BugCounts{Total: len(cards)}
	for _, card := range cards {
		switch card.ColumnStatus {
		case store.ColumnTriaging:
			counts.Triaging++
		case store.ColumnFixing:
			counts.Fixing++
		case store.ColumnNeedsHuman:
			counts.NeedsHuman++
		case store.ColumnOutOfScope:
			counts.OutOfScope++
		case store.ColumnPendingVerify:
			counts.PendingVerify++
		case store.ColumnResolved:
			counts.Resolved++
		}
	}
	return BugOverviewSnapshot{
		GeneratedAt: time.Now().UTC(), Health: b.Health(ctx), Counts: counts, Projects: b.ListProjects(), Cards: cards,
	}, nil
}

type SyncResult struct {
	Summary  bug.SyncSummary     `json:"summary"`
	Snapshot BugOverviewSnapshot `json:"snapshot"`
}

func (b *Bridge) Sync(ctx context.Context, req bug.SyncRequest) (SyncResult, error) {
	summary, err := b.syncMeegle(ctx, req)
	if err != nil {
		return SyncResult{}, err
	}
	snapshot, err := b.Overview(ctx)
	return SyncResult{Summary: summary, Snapshot: snapshot}, err
}

func (b *Bridge) syncBoundProject(ctx context.Context, projectID string) bug.SyncSummary {
	summary, err := b.syncMeegle(ctx, bug.SyncRequest{ProjectID: projectID})
	if err != nil {
		summary.Errors = append(summary.Errors, bug.SyncProjectError{ProjectID: projectID, Error: err.Error()})
	}
	return summary
}

func (b *Bridge) Triage(ctx context.Context, req bug.TriageRequest) (store.BugCardWithLinks, error) {
	defer b.notify()
	card, err := b.engine.Triage(ctx, req)
	if err != nil {
		return store.BugCardWithLinks{}, err
	}
	return b.CardWithLinks(ctx, card)
}

func (b *Bridge) DispatchFix(ctx context.Context, req bug.DispatchRequest) (store.BugCardWithLinks, error) {
	defer b.notify()
	card, err := b.engine.DispatchFix(ctx, req)
	if err != nil {
		return store.BugCardWithLinks{}, err
	}
	return b.CardWithLinks(ctx, card)
}

func (b *Bridge) CardWithLinks(ctx context.Context, card store.BugCard) (store.BugCardWithLinks, error) {
	links, err := b.db.ListBugWorkItemLinks(ctx, card.ID)
	return store.NewBugCardWithLinks(card, links), err
}

func wireConfig(cfg config.Config) config.Config {
	minutes, onlyMine, muted := cfg.PollIntervalMinutes(), cfg.SyncOnlyAssignedToMe(), cfg.IsGroupChatMuted()
	cfg.MeeglePollIntervalMinutes = &minutes
	cfg.OnlyAssignedToMe = &onlyMine
	cfg.GroupChatMuted = &muted
	cfg.AllowedChatIDs = append([]string{}, cfg.AllowedChatIDs...)
	cfg.RepoResolverCommand = append([]string{}, cfg.RepoResolverCommand...)
	cfg.WorkspaceRoots = append([]string{}, cfg.WorkspaceRoots...)
	cfg.Projects = append([]config.BugProjectConfig{}, cfg.Projects...)
	for i := range cfg.Projects {
		cfg.Projects[i] = snapshotProject(cfg.Projects[i])
	}
	return cfg
}

func storyWorkspaceRoot(project config.ProjectMapping) (string, error) {
	path, err := config.ConfigPath()
	if err != nil {
		return "", err
	}
	return bug.EnsureStoryWorkspace(filepath.Dir(path), project)
}

func snapshotProject(project config.BugProjectConfig) config.BugProjectConfig {
	// Derive the path even for older bindings. An unavailable manifest should
	// only omit the path from this snapshot, leaving the saved binding intact.
	project.StoryWorkspaceRoot, _ = storyWorkspaceRoot(project)
	return wireProject(project)
}

func wireProject(project config.BugProjectConfig) config.BugProjectConfig {
	project.FeishuChatIDs = append([]string{}, project.FeishuChatIDs...)
	project.OwnedPaths = append([]string{}, project.OwnedPaths...)
	project.APIClientPaths = append([]string{}, project.APIClientPaths...)
	project.BoundRepos = slices.Clone(project.BoundRepos)
	project.MeegleRoleHints = slices.Clone(project.MeegleRoleHints)
	return project
}
