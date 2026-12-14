package bug

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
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

type bugStatusReader interface {
	GetBugStatus(ctx context.Context, item meegle.WorkItemRef) (statusKey, statusName string, err error)
}

type bugSnapshotReader interface {
	CurrentUser(ctx context.Context) (meegle.UserInfo, error)
	GetBugSnapshot(ctx context.Context, projectKey, workItemID string) (meegle.BugSnapshot, error)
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
	seenByProject := make(map[string]map[string]bool)
	onlyMine := cfg.SyncOnlyAssignedToMe()
	for _, project := range projects {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		summary.Projects++
		if err := e.syncProject(ctx, project, source, onlyMine, &summary, seenByProject); err != nil {
			summary.Errors = append(summary.Errors, SyncProjectError{ProjectID: project.ID, Error: err.Error()})
			failures = append(failures, fmt.Errorf("%s: %w", project.ID, err))
		}
	}
	// Multiple story mappings can query the same space. Check omissions once
	// across all their results, including unmapped spaces only on a full sync.
	if err := e.reconcileMissingBugs(ctx, source, seenByProject, req.ProjectID == "", onlyMine, &summary); err != nil {
		summary.Errors = append(summary.Errors, SyncProjectError{ProjectID: req.ProjectID, Error: err.Error()})
		failures = append(failures, err)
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

func (e *Engine) syncProject(ctx context.Context, project config.BugProjectConfig, source MeegleBugs, onlyMine bool, summary *SyncSummary, seenByProject map[string]map[string]bool) error {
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
	seenIDs := seenByProject[project.MeegleProjectKey]
	if seenIDs == nil {
		seenIDs = make(map[string]bool, len(items))
		seenByProject[project.MeegleProjectKey] = seenIDs
	}
	var failures []error
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		seenIDs[item.ID] = true
		if err := e.syncMeegleBug(ctx, project, item, onlyMine, summary); err != nil {
			failures = append(failures, fmt.Errorf("bug %s: %w", item.ID, err))
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) syncMeegleBug(ctx context.Context, project config.BugProjectConfig, item meegle.Bug, onlyMine bool, summary *SyncSummary) error {
	existing, lookupErr := e.db.GetBugCardByMeegleWorkItem(ctx, project.MeegleProjectKey, item.ID)
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		return lookupErr
	}
	if meegle.IsTerminalStatus(item.StatusKey, item.StatusName) {
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return nil // Do not import historical closed bugs.
		}
		return e.resolveFromUpstream(ctx, existing, item.StatusKey, item.StatusName, summary)
	}

	id := existing.ID
	if id == "" {
		digest := sha256.Sum256([]byte("meegle\x00" + project.MeegleProjectKey + "\x00" + item.ID))
		id = fmt.Sprintf("bug_%x", digest[:12])
	}
	unlock := e.lockCard(id)
	defer unlock()
	var reopened bool
	var err error
	switch {
	case existing.ColumnStatus == store.ColumnResolved && existing.ExternalSyncStatus != store.SyncInProgress:
		reopened, err = e.db.ReopenBugFromUpstream(ctx, id)
	case onlyMine && existing.ColumnStatus == store.ColumnOutOfScope && existing.ExternalSyncStatus == store.SyncSynced:
		reopened, err = e.db.ReopenReassignedBugFromUpstream(ctx, id)
	}
	if err != nil {
		return err
	}
	created, updated, err := e.importMeegleBug(ctx, project, item, id)
	switch {
	case created:
		summary.Created++
	case reopened || updated:
		summary.Updated++
	case err == nil:
		summary.Unchanged++
	}
	return err
}

func (e *Engine) resolveFromUpstream(ctx context.Context, card store.BugCard, key, name string, summary *SyncSummary) error {
	if card.ExternalSyncStatus == store.SyncInProgress || (card.ColumnStatus == store.ColumnResolved && card.ExternalSyncStatus != store.SyncFailed) {
		return nil
	}
	unlock := e.lockCard(card.ID)
	defer unlock()
	note := fmt.Sprintf("Synced from Feishu Project (%s)", cmp.Or(name, key))
	changed, err := e.db.MarkBugResolvedFromUpstream(ctx, card.ID, note)
	if changed {
		summary.Updated++
	}
	return err
}

// A card can disappear from an assigned-to-me query on either resolution
// or reassignment. A terminal status takes precedence over operator changes.
func (e *Engine) reconcileMissingBugs(ctx context.Context, source MeegleBugs, seenByProject map[string]map[string]bool, allProjects, onlyMine bool, summary *SyncSummary) error {
	status, _ := source.(bugStatusReader)
	snapshots, _ := source.(bugSnapshotReader)
	if !onlyMine {
		snapshots = nil
	}
	if status == nil && snapshots == nil {
		return nil
	}
	cards, err := e.db.ListBugCards(ctx)
	if err != nil {
		return err
	}
	var failures []error
	var me meegle.UserInfo
	var userRead bool
	for _, card := range cards {
		if err := ctx.Err(); err != nil {
			return err
		}
		seenIDs, queried := seenByProject[card.MeegleProjectKey]
		if (!queried && !allProjects) || card.MeegleProjectKey == "" || card.MeegleWorkItemID == "" ||
			(card.ColumnStatus == store.ColumnResolved && card.ExternalSyncStatus != store.SyncFailed) ||
			card.ExternalSyncStatus == store.SyncInProgress || seenIDs[card.MeegleWorkItemID] {
			continue
		}
		ref := meegle.WorkItemRef{ProjectKey: card.MeegleProjectKey, WorkItemID: card.MeegleWorkItemID}
		if snapshots != nil && !userRead {
			userRead = true
			readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			user, err := snapshots.CurrentUser(readCtx)
			cancel()
			if err != nil {
				failures = append(failures, fmt.Errorf("current Meegle user: %w", err))
			} else {
				me = user
			}
		}
		var snapshot meegle.BugSnapshot
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if snapshots != nil {
			snapshot, err = snapshots.GetBugSnapshot(readCtx, ref.ProjectKey, ref.WorkItemID)
		} else {
			snapshot.StatusKey, snapshot.StatusName, err = status.GetBugStatus(readCtx, ref)
		}
		cancel()
		if err == nil {
			err = e.reconcileSnapshot(ctx, card, me, snapshot, summary)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("bug %s/%s: %w", ref.ProjectKey, ref.WorkItemID, err))
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) reconcileSnapshot(ctx context.Context, card store.BugCard, me meegle.UserInfo, snapshot meegle.BugSnapshot, summary *SyncSummary) error {
	if meegle.IsTerminalStatus(snapshot.StatusKey, snapshot.StatusName) {
		return e.resolveFromUpstream(ctx, card, snapshot.StatusKey, snapshot.StatusName, summary)
	}
	if card.ColumnStatus == store.ColumnResolved {
		return nil
	}
	reason := reassignmentReason(me, snapshot)
	if reason == "" {
		return nil
	}
	unlock := e.lockCard(card.ID)
	defer unlock()
	changed, err := e.db.MarkBugReassignedFromUpstream(ctx, card.ID, reason)
	if changed {
		summary.Updated++
	}
	return err
}

func reassignmentReason(me meegle.UserInfo, snapshot meegle.BugSnapshot) string {
	key, email := strings.TrimSpace(me.UserKey), strings.TrimSpace(me.Email)
	if key == "" && email == "" {
		return ""
	}
	operators := snapshot.CurrentStatusOperators
	if len(operators) == 0 {
		operators = snapshot.RoleOperators
	}
	var names []string
	for _, user := range operators {
		if (key != "" && key == strings.TrimSpace(user.UserKey)) ||
			(email != "" && strings.EqualFold(email, strings.TrimSpace(user.Email))) {
			return ""
		}
		if name := strings.TrimSpace(user.Name); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "已在云端转派"
	}
	return "已转派给 " + strings.Join(names, "、")
}

// The caller holds the card lock across reopening, refreshing and triage.
func (e *Engine) importMeegleBug(ctx context.Context, project config.BugProjectConfig, item meegle.Bug, id string) (bool, bool, error) {
	card := store.BugCard{
		ID: id, SourceType: store.SourceMeegle,
		MeegleProjectKey: project.MeegleProjectKey, MeegleWorkItemID: item.ID, MeegleURL: item.URL,
		Title: item.Title, Description: item.Description, Reporter: item.Reporter, WorkspaceRoot: project.WorkspaceRoot,
		ColumnStatus: store.ColumnTriaging, BoundaryVerdict: store.BoundaryUnknown, ExternalSyncStatus: store.SyncNotSynced,
	}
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
