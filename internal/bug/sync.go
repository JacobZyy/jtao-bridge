package bug

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

const SyncAuditAction = "sync_meegle_bugs"

var ErrSyncProject = errors.New("enabled Meegle project not found")

type MeegleBugs interface {
	ListBugsWithOptions(ctx context.Context, opts meegle.ListBugsOptions) ([]meegle.Bug, error)
}

type projectSearcher interface {
	SearchProjects(ctx context.Context, query string) ([]meegle.ProjectInfo, error)
}

// StoryAutoBinder resolves the linked story locally without launching another sync.
type StoryAutoBinder func(context.Context, config.BugProjectConfig, meegle.Bug) (config.BugProjectConfig, error)

type SyncRequest struct {
	ProjectID string `json:"projectId,omitempty"`
}

type SyncProjectError struct {
	ProjectID string `json:"projectId"`
	Error     string `json:"error"`
}

type SyncSummary struct {
	Projects  int                `json:"projects"`
	Created   int                `json:"created"`
	Updated   int                `json:"updated"`
	Unchanged int                `json:"unchanged"`
	Errors    []SyncProjectError `json:"errors"`
}

func (e *Engine) SyncMeegle(ctx context.Context, req SyncRequest, source MeegleBugs) (SyncSummary, error) {
	cfg := e.currentConfig()
	summary := SyncSummary{Errors: []SyncProjectError{}}
	var projects []config.BugProjectConfig
	for _, project := range cfg.Projects {
		if project.Enabled && (req.ProjectID == "" || project.ID == req.ProjectID) {
			projects = append(projects, project)
		}
	}
	if len(projects) == 0 && req.ProjectID != "" {
		return summary, fmt.Errorf("%w: %q", ErrSyncProject, req.ProjectID)
	}
	var failures []error
	if len(projects) == 0 {
		discovered, err := discoverProjects(ctx, source)
		if err != nil {
			summary.Errors = append(summary.Errors, SyncProjectError{Error: err.Error()})
			failures = append(failures, err)
		}
		projects = discovered
	}
	for _, project := range projects {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		summary.Projects++
		if err := e.syncProject(ctx, project, source, cfg.SyncOnlyAssignedToMe(), &summary); err != nil {
			summary.Errors = append(summary.Errors, SyncProjectError{ProjectID: project.ID, Error: err.Error()})
			failures = append(failures, fmt.Errorf("%s: %w", project.ID, err))
		}
	}
	var detail string
	if err := errors.Join(failures...); err != nil {
		detail = err.Error()
	}
	_, err := e.db.CreateAuditLog(ctx, store.AuditLog{Action: SyncAuditAction, Actor: cfg.OwnerOpenID, Details: detail})
	return summary, err
}

func discoverProjects(ctx context.Context, source MeegleBugs) ([]config.BugProjectConfig, error) {
	search, ok := source.(projectSearcher)
	if !ok {
		return nil, errors.New("Meegle source does not support project discovery")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	spaces, err := search.SearchProjects(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("discover Meegle projects: %w", err)
	}
	var projects []config.BugProjectConfig
	seen := make(map[string]bool)
	for _, space := range spaces {
		if space.ProjectKey == "" || seen[space.ProjectKey] {
			continue
		}
		seen[space.ProjectKey] = true
		projects = append(projects, config.BugProjectConfig{
			ID: space.ProjectKey, Name: space.Name, Enabled: true,
			MeegleProjectKey: space.ProjectKey, MeegleSimpleName: space.SimpleName, MeegleBugType: "issue",
		})
	}
	return projects, nil
}

func (e *Engine) syncProject(ctx context.Context, project config.BugProjectConfig, source MeegleBugs, onlyMine bool, summary *SyncSummary) error {
	// The query deadline must not cut short per-card workspace verification.
	queryCtx, cancel := context.WithTimeout(ctx, time.Minute)
	items, err := source.ListBugsWithOptions(queryCtx, meegle.ListBugsOptions{
		ProjectKey: project.MeegleProjectKey, SimpleName: project.MeegleSimpleName, WorkItemType: project.MeegleBugType,
		StoryFieldKey: project.MeegleStoryFieldKey, StoryName: project.MeegleStoryName,
		OnlyAssignedToMe: onlyMine, IncludeLinkedStory: true,
	})
	cancel()
	if err != nil {
		return err
	}
	var failures []error
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Leave local history and in-progress work untouched for terminal items.
		if meegle.IsTerminalStatus(item.StatusKey, item.StatusName) {
			continue
		}
		created, updated, err := e.importMeegleBug(ctx, project, item)
		if err != nil {
			failures = append(failures, fmt.Errorf("bug %s: %w", item.ID, err))
		}
		switch {
		case created:
			summary.Created++
		case updated:
			summary.Updated++
		case err == nil:
			summary.Unchanged++
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) importMeegleBug(ctx context.Context, project config.BugProjectConfig, item meegle.Bug) (bool, bool, error) {
	digest := sha256.Sum256([]byte("meegle\x00" + project.MeegleProjectKey + "\x00" + item.ID))
	card := store.BugCard{
		ID: fmt.Sprintf("bug_%x", digest[:12]), SourceType: store.SourceMeegle,
		MeegleProjectKey: project.MeegleProjectKey, MeegleWorkItemID: item.ID, MeegleURL: item.URL,
		Title: item.Title, Description: item.Description, Reporter: item.Reporter, WorkspaceRoot: project.WorkspaceRoot,
		ColumnStatus: store.ColumnTriaging, BoundaryVerdict: store.BoundaryUnknown, ExternalSyncStatus: store.SyncNotSynced,
	}
	existing, err := e.db.GetBugCardByMeegleWorkItem(ctx, card.MeegleProjectKey, card.MeegleWorkItemID)
	if err == nil {
		card.ID = existing.ID
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, false, err
	}
	unlock := e.lockCard(card.ID)
	defer unlock()
	created, updated, err := e.db.UpsertMeegleBugCard(ctx, card)
	if err != nil {
		return false, false, err
	}
	if !created {
		// Another sync may have already triaged this card while we waited for the lock.
		card, err = e.db.GetBugCardByMeegleWorkItem(ctx, project.MeegleProjectKey, item.ID)
		if err != nil || card.SourceType != store.SourceMeegle || card.ColumnStatus != store.ColumnTriaging ||
			(card.BoundaryVerdict != store.BoundaryUnknown && card.BoundaryVerdict != "") || mutableCard(card) != nil {
			return false, updated, err
		}
		if card.WorkspaceRoot != "" && card.WorkspaceRoot != project.WorkspaceRoot {
			project, _ = mappedProject(e.currentConfig().Projects, card, card.WorkspaceRoot)
		}
	}

	var bindErr error
	if item.LinkedStoryID != "" && card.WorkspaceRoot == "" && project.WorkspaceRoot == "" && e.BindStory != nil {
		bound, err := e.BindStory(ctx, project, item)
		if err != nil {
			bindErr = fmt.Errorf("bind story %s: %w", item.LinkedStoryID, err)
		} else {
			project = bound
		}
	}
	report := boundary.Report{Title: card.Title, Description: card.Description}
	// Sync is read-only upstream and never starts a Solo fix, even with auto dispatch enabled.
	_, err = e.triage(ctx, card, project, report, false)
	return created, updated || (!created && err == nil), errors.Join(bindErr, err)
}
