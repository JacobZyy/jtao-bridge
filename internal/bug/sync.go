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

type syncScope struct {
	onlyMine bool
	target   *config.BugProjectConfig
	listed   map[string]map[string]*meegle.Bug
	// A legacy card without story metadata can still be excluded if its
	// entire space was archived.
	archivedSpaces map[string]bool
}

func (s syncScope) includes(card store.BugCard, project config.BugProjectConfig) bool {
	if s.target == nil {
		return !project.Archived && !s.archivedSpaces[card.MeegleProjectKey]
	}
	if project.ID != "" {
		return project.ID == s.target.ID
	}
	return card.MeegleStoryID == "" || s.target.MeegleStoryID == "" || card.MeegleStoryID == s.target.MeegleStoryID
}

func (e *Engine) SyncMeegle(ctx context.Context, req SyncRequest, source MeegleBugs) (SyncSummary, error) {
	cfg := e.currentConfig()
	summary := SyncSummary{Errors: []SyncProjectError{}}
	scope := syncScope{
		onlyMine: cfg.SyncOnlyAssignedToMe(), archivedSpaces: make(map[string]bool),
		listed: make(map[string]map[string]*meegle.Bug),
	}
	var projects []config.BugProjectConfig
	for _, project := range cfg.Projects {
		if project.Archived && req.ProjectID == "" {
			scope.archivedSpaces[project.MeegleProjectKey] = true
			continue
		}
		if project.Enabled && (req.ProjectID == "" || project.ID == req.ProjectID) {
			projects = append(projects, project)
		}
	}
	if req.ProjectID != "" {
		if len(projects) == 0 {
			return summary, fmt.Errorf("%w: %q", ErrSyncProject, req.ProjectID)
		}
		scope.target = &projects[0]
	}
	for _, project := range projects {
		delete(scope.archivedSpaces, project.MeegleProjectKey)
	}
	var failures []error
	// Archiving the last mapping must not trigger an unrestricted discovery.
	if len(projects) == 0 && len(scope.archivedSpaces) == 0 {
		discovered, err := discoverProjects(ctx, source)
		if err != nil {
			summary.Errors = append(summary.Errors, SyncProjectError{Error: err.Error()})
			failures = append(failures, err)
		}
		projects = discovered
	}
	// Collect overlapping queries before triage so an incomplete row cannot
	// win just because its mapping appeared first in the configuration.
	results := make([][]*meegle.Bug, len(projects))
	for i, project := range projects {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		summary.Projects++
		items, err := scope.queryProject(ctx, project, source)
		if err != nil {
			summary.Errors = append(summary.Errors, SyncProjectError{ProjectID: project.ID, Error: err.Error()})
			failures = append(failures, fmt.Errorf("%s: %w", project.ID, err))
		}
		results[i] = items
	}
	for i, project := range projects {
		var itemErrors []error
		for _, item := range results[i] {
			if err := ctx.Err(); err != nil {
				return summary, err
			}
			if err := e.syncMeegleBug(ctx, project, *item, scope, &summary); err != nil {
				itemErrors = append(itemErrors, fmt.Errorf("bug %s: %w", item.ID, err))
			}
		}
		if err := errors.Join(itemErrors...); err != nil {
			summary.Errors = append(summary.Errors, SyncProjectError{ProjectID: project.ID, Error: err.Error()})
			failures = append(failures, fmt.Errorf("%s: %w", project.ID, err))
		}
	}
	// Multiple story mappings can query the same space. Check omissions once
	// across all their results, including unmapped spaces only on a full sync.
	if err := e.reconcileMissingBugs(ctx, source, scope, &summary); err != nil {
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

func (s syncScope) queryProject(ctx context.Context, project config.BugProjectConfig, source MeegleBugs) ([]*meegle.Bug, error) {
	// The query deadline must not cut short per-card workspace verification.
	queryCtx, cancel := context.WithTimeout(ctx, time.Minute)
	items, err := source.ListBugsWithOptions(queryCtx, meegle.ListBugsOptions{
		ProjectKey: project.MeegleProjectKey, SimpleName: project.MeegleSimpleName, WorkItemType: project.MeegleBugType,
		StoryFieldKey: project.MeegleStoryFieldKey, StoryName: project.MeegleStoryName,
		OnlyAssignedToMe: s.onlyMine, IncludeLinkedStory: true,
	})
	cancel()
	if err != nil {
		return nil, err
	}
	listed := s.listed[project.MeegleProjectKey]
	if listed == nil {
		listed = make(map[string]*meegle.Bug, len(items))
		s.listed[project.MeegleProjectKey] = listed
	}
	var rows []*meegle.Bug
	for _, item := range items {
		previous := listed[item.ID]
		switch {
		case previous == nil:
			listed[item.ID] = &item
			rows = append(rows, &item)
		case previous.LinkedStoryID == "" && item.LinkedStoryID != "":
			*previous = item
		case previous.LinkedStoryID == item.LinkedStoryID && previous.LinkedStoryName == "":
			previous.LinkedStoryName = item.LinkedStoryName
		}
	}
	return rows, nil
}

func (e *Engine) syncMeegleBug(ctx context.Context, project config.BugProjectConfig, item meegle.Bug, scope syncScope, summary *SyncSummary) error {
	existing, lookupErr := e.db.GetBugCardByMeegleWorkItem(ctx, project.MeegleProjectKey, item.ID)
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		return lookupErr
	}
	existing.MeegleProjectKey = project.MeegleProjectKey
	mapped := attributeStory(e.currentConfig().Projects, &existing, item.LinkedStoryID, item.LinkedStoryName)
	if !scope.includes(existing, mapped) {
		return nil
	}
	if meegle.IsTerminalStatus(item.StatusKey, item.StatusName) {
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return nil // Do not import historical closed bugs.
		}
		return e.reconcileSnapshot(ctx, existing, meegle.UserInfo{}, meegle.BugSnapshot{
			StatusKey: item.StatusKey, StatusName: item.StatusName,
		}, summary)
	}

	if mapped.ID != "" {
		project = mapped
	} else if project.MeegleStoryID != "" {
		// The query's story name is only a filter. Do not inherit a branch
		// or workspace from it when a row has no matching story.
		project = config.BugProjectConfig{
			MeegleProjectKey: project.MeegleProjectKey, MeegleSimpleName: project.MeegleSimpleName,
			Name: project.Name, MeegleBugType: project.MeegleBugType,
		}
	}
	if existing.ID == "" {
		digest := sha256.Sum256([]byte("meegle\x00" + project.MeegleProjectKey + "\x00" + item.ID))
		existing.ID = fmt.Sprintf("bug_%x", digest[:12])
	}
	unlock := e.lockCard(existing.ID)
	defer unlock()
	var reopened bool
	var err error
	switch {
	case existing.ColumnStatus == store.ColumnResolved && existing.ExternalSyncStatus != store.SyncInProgress:
		reopened, err = e.db.ReopenBugFromUpstream(ctx, existing.ID)
	case scope.onlyMine && existing.ColumnStatus == store.ColumnOutOfScope && existing.ExternalSyncStatus == store.SyncSynced:
		reopened, err = e.db.ReopenReassignedBugFromUpstream(ctx, existing.ID)
	}
	if err != nil {
		return err
	}
	created, updated, err := e.importMeegleBug(ctx, project, item, existing)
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

// A card can disappear from an assigned-to-me query on either resolution
// or reassignment. A terminal status takes precedence over operator changes.
func (e *Engine) reconcileMissingBugs(ctx context.Context, source MeegleBugs, scope syncScope, summary *SyncSummary) error {
	status, _ := source.(bugStatusReader)
	snapshots, _ := source.(bugSnapshotReader)
	if !scope.onlyMine {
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
		listed, queried := scope.listed[card.MeegleProjectKey]
		if (!queried && scope.target != nil) || card.MeegleProjectKey == "" || card.MeegleWorkItemID == "" ||
			(card.ColumnStatus == store.ColumnResolved && card.ExternalSyncStatus != store.SyncFailed) ||
			card.ExternalSyncStatus == store.SyncInProgress || listed[card.MeegleWorkItemID] != nil {
			continue
		}
		project, _ := ProjectForCard(e.currentConfig().Projects, card)
		if !scope.includes(card, project) {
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
			mapped := attributeStory(e.currentConfig().Projects, &card, snapshot.LinkedStoryID, snapshot.LinkedStoryName)
			if scope.includes(card, mapped) {
				err = e.reconcileSnapshot(ctx, card, me, snapshot, summary)
			}
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("bug %s/%s: %w", ref.ProjectKey, ref.WorkItemID, err))
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) reconcileSnapshot(ctx context.Context, card store.BugCard, me meegle.UserInfo, snapshot meegle.BugSnapshot, summary *SyncSummary) error {
	if card.ExternalSyncStatus == store.SyncInProgress {
		return nil
	}
	unlock := e.lockCard(card.ID)
	defer unlock()
	storyChanged, err := e.db.UpdateBugStory(ctx, card)
	if err != nil {
		return err
	}
	var changed bool
	if meegle.IsTerminalStatus(snapshot.StatusKey, snapshot.StatusName) {
		note := fmt.Sprintf("Synced from Feishu Project (%s)", cmp.Or(snapshot.StatusName, snapshot.StatusKey))
		changed, err = e.db.MarkBugResolvedFromUpstream(ctx, card.ID, note)
	} else if reason := reassignmentReason(me, snapshot); reason != "" && card.ColumnStatus != store.ColumnResolved {
		changed, err = e.db.MarkBugReassignedFromUpstream(ctx, card.ID, reason)
	}
	if changed || storyChanged {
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
func (e *Engine) importMeegleBug(ctx context.Context, project config.BugProjectConfig, item meegle.Bug, existing store.BugCard) (bool, bool, error) {
	card := store.BugCard{
		ID: existing.ID, SourceType: store.SourceMeegle,
		MeegleStoryID: existing.MeegleStoryID, MeegleStoryName: existing.MeegleStoryName, ProjectID: existing.ProjectID,
		MeegleProjectKey: project.MeegleProjectKey, MeegleWorkItemID: item.ID, MeegleURL: item.URL,
		Title: item.Title, Description: item.Description, Reporter: item.Reporter, WorkspaceRoot: project.WorkspaceRoot,
		ColumnStatus: store.ColumnTriaging, BoundaryVerdict: store.BoundaryUnknown, ExternalSyncStatus: store.SyncNotSynced,
	}
	created, updated, err := e.db.UpsertMeegleBugCard(ctx, card)
	if err != nil {
		return false, false, err
	}
	var retryUnmapped bool
	if !created {
		// Another sync may have already triaged this card while we waited for the lock.
		card, err = e.db.GetBugCardByMeegleWorkItem(ctx, project.MeegleProjectKey, item.ID)
		if err != nil || card.SourceType != store.SourceMeegle || mutableCard(card) != nil {
			return false, updated, err
		}
		unclassified := card.ColumnStatus == store.ColumnTriaging && (card.BoundaryVerdict == store.BoundaryUnknown || card.BoundaryVerdict == "")
		retryUnmapped = card.ColumnStatus == store.ColumnNeedsHuman && card.WorkspaceRoot == ""
		if !unclassified && !retryUnmapped {
			return false, updated, nil
		}
		if card.WorkspaceRoot != "" && card.WorkspaceRoot != project.WorkspaceRoot {
			project, _ = mappedProject(e.currentConfig().Projects, card, card.WorkspaceRoot)
		}
	}

	var bindErr error
	if item.LinkedStoryID != "" && !project.Archived && card.WorkspaceRoot == "" && project.WorkspaceRoot == "" && e.BindStory != nil {
		bound, err := e.BindStory(ctx, project, item)
		if err != nil {
			bindErr = fmt.Errorf("bind story %s: %w", item.LinkedStoryID, err)
		} else if bound.MeegleProjectKey == card.MeegleProjectKey && bound.MeegleStoryID == item.LinkedStoryID {
			project = bound
			setCardStory(&card, bound)
		}
	}
	if retryUnmapped {
		// A space-wide query alone cannot assign a story's workspace.
		if project.MeegleStoryID == "" {
			return false, updated, bindErr
		}
		if _, ok := boundary.MappedRepo(project, project.WorkspaceRoot); !ok {
			// Auto-binding can supply story metadata without a local frontend checkout.
			changed, err := e.db.UpdateBugStory(ctx, card)
			return false, updated || changed, errors.Join(bindErr, err)
		}
	}
	report := boundary.Report{Title: card.Title, Description: card.Description}
	// Sync is read-only upstream and never starts a Solo fix, even with auto dispatch enabled.
	_, err = e.triage(ctx, card, project, report, false)
	return created, updated || (!created && err == nil), errors.Join(bindErr, err)
}
