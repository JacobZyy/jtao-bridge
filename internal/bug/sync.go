package bug

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

const SyncAuditAction = "sync_meegle_bugs"

var ErrSyncProject = errors.New("enabled Meegle project not found")

type MeegleBugs interface {
	ListBugsWithOptions(ctx context.Context, opts meegle.ListBugsOptions) ([]meegle.Bug, error)
}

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
	var failures []error
	for _, project := range cfg.Projects {
		if !project.Enabled || (req.ProjectID != "" && project.ID != req.ProjectID) {
			continue
		}
		summary.Projects++
		if err := e.syncProject(ctx, project, source, &summary); err != nil {
			summary.Errors = append(summary.Errors, SyncProjectError{ProjectID: project.ID, Error: err.Error()})
			failures = append(failures, fmt.Errorf("%s: %w", project.ID, err))
		}
	}
	if summary.Projects == 0 {
		if req.ProjectID != "" {
			return summary, fmt.Errorf("%w: %q", ErrSyncProject, req.ProjectID)
		}
		return summary, nil
	}
	var detail string
	if err := errors.Join(failures...); err != nil {
		detail = err.Error()
	}
	_, err := e.db.CreateAuditLog(ctx, store.AuditLog{Action: SyncAuditAction, Actor: cfg.OwnerOpenID, Details: detail})
	return summary, err
}

func (e *Engine) syncProject(ctx context.Context, project config.BugProjectConfig, source MeegleBugs, summary *SyncSummary) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	items, err := source.ListBugsWithOptions(ctx, meegle.ListBugsOptions{
		ProjectKey: project.MeegleProjectKey, SimpleName: project.MeegleSimpleName, WorkItemType: project.MeegleBugType,
		StoryFieldKey: project.MeegleStoryFieldKey, StoryName: project.MeegleStoryName,
	})
	if err != nil {
		return err
	}
	for _, item := range items {
		created, updated, err := e.importMeegleBug(ctx, project, item)
		if err != nil {
			return err
		}
		switch {
		case created:
			summary.Created++
		case updated:
			summary.Updated++
		default:
			summary.Unchanged++
		}
	}
	return nil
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
	return e.db.UpsertMeegleBugCard(ctx, card)
}
