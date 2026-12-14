package store

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

func TestMigrateBugAttribution(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "existing.db")
	s := openTestStore(t, path)
	requireNoError(t, s.CreateBugProject(ctx, config.BugProjectConfig{ID: "web", Enabled: true}))
	requireNoError(t, s.CreateBugCard(ctx, BugCard{
		ID: "local", SourceType: SourceLarkIM, SourceChatID: "team", Title: "Original",
		MeegleProjectKey: "web", MeegleWorkItemID: "12", ColumnStatus: ColumnPendingVerify,
	}))
	link := BugWorkItemLink{BugID: "local", WorkspacePath: "/repo", WorkItemID: "fix"}
	requireNoError(t, s.CreateBugWorkItemLink(ctx, link))
	// Recreate a populated pre-migration board, including its link and unique index.
	_, err := s.db.ExecContext(ctx, `
		ALTER TABLE bug_cards DROP COLUMN meegle_story_id;
		ALTER TABLE bug_cards DROP COLUMN meegle_story_name;
		ALTER TABLE bug_cards DROP COLUMN project_id;
		ALTER TABLE bug_projects DROP COLUMN archived;`)
	requireNoError(t, err)
	requireNoError(t, s.Close())

	s = openTestStore(t, path)
	project, err := s.GetBugProject(ctx, "web")
	requireNoError(t, err)
	assertEqual(t, project.Archived, false)
	card, err := s.GetBugCard(ctx, "local")
	requireNoError(t, err)
	assertEqual(t, card.MeegleStoryID, "")
	assertEqual(t, card.MeegleStoryName, "")
	assertEqual(t, card.ProjectID, "")
	incoming := BugCard{
		ID: "import", SourceType: SourceMeegle, Title: "Remote",
		MeegleProjectKey: "web", MeegleWorkItemID: "12", ColumnStatus: ColumnTriaging,
		BoundaryVerdict: BoundaryUnknown, ExternalSyncStatus: SyncNotSynced,
		MeegleStoryID: "42", MeegleStoryName: "Cart", ProjectID: "cart",
	}
	for _, wantChange := range []bool{true, false} {
		created, updated, err := s.UpsertMeegleBugCard(ctx, incoming)
		requireNoError(t, err)
		assertEqual(t, created, false)
		assertEqual(t, updated, wantChange)
	}
	requireNoError(t, s.Close())

	s = openTestStore(t, path)
	board, err := s.ListBugBoard(ctx)
	requireNoError(t, err)
	assertEqual(t, len(board), 1)
	assertEqual(t, board[0].LinkedWorkItems, []BugWorkItemLink{link})
	assertEqual(t, board[0].ID, card.ID)
	assertEqual(t, board[0].Title, card.Title)
	assertEqual(t, board[0].ColumnStatus, card.ColumnStatus)
	assertEqual(t, board[0].SourceChatID, card.SourceChatID)
	data, err := json.Marshal(board[0])
	requireNoError(t, err)
	var fields map[string]any
	requireNoError(t, json.Unmarshal(data, &fields))
	assertEqual(t, fields["meegleStoryId"], "42")
	assertEqual(t, fields["meegleStoryName"], "Cart")
	assertEqual(t, fields["projectId"], "cart")
}

func TestUpstreamReassignment(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "bugs.db"))
	ctx := t.Context()
	card := BugCard{
		ID: "bug", SourceType: SourceMeegle, ColumnStatus: ColumnFixing, BoundaryVerdict: BoundaryFrontendLocal,
		BoundaryReason: "local finding", ExternalSyncStatus: SyncFailed, ExternalSyncError: "stale",
		ResolutionReasonDraft: "draft", WorkspaceRoot: "/workspace",
	}
	requireNoError(t, s.CreateBugCard(ctx, card))
	changed, err := s.MarkBugReassignedFromUpstream(ctx, card.ID, "  已转派给 Alex\n")
	requireNoError(t, err)
	assertEqual(t, changed, true)
	first, err := s.GetBugCard(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, first.ColumnStatus, ColumnOutOfScope)
	assertEqual(t, first.BoundaryVerdict, BoundaryOutOfScopeBackend)
	assertEqual(t, first.BoundaryReason, "已转派给 Alex")
	assertEqual(t, first.ExternalSyncStatus, SyncSynced)
	assertEqual(t, first.ExternalSyncError, "")

	changed, err = s.MarkBugReassignedFromUpstream(ctx, card.ID, "已转派给 Alex")
	requireNoError(t, err)
	assertEqual(t, changed, false)
	repeated, err := s.GetBugCard(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, repeated, first)
	changed, err = s.MarkBugReassignedFromUpstream(ctx, card.ID, "已转派给 Taylor")
	requireNoError(t, err)
	assertEqual(t, changed, true)

	changed, err = s.ReopenReassignedBugFromUpstream(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, changed, true)
	got, err := s.GetBugCard(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, got.ColumnStatus, ColumnTriaging)
	assertEqual(t, got.BoundaryVerdict, BoundaryUnknown)
	assertEqual(t, got.BoundaryReason, "")
	assertEqual(t, got.ExternalSyncStatus, SyncNotSynced)
	assertEqual(t, got.ResolutionReasonDraft, card.ResolutionReasonDraft)
	assertEqual(t, got.WorkspaceRoot, card.WorkspaceRoot)
	changed, err = s.ReopenReassignedBugFromUpstream(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, changed, false)
}

func TestUpstreamChangesRespectLocalStateAndResolutionClaim(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "bugs.db"))
	ctx := t.Context()
	for _, card := range []BugCard{
		{ID: "local", ColumnStatus: ColumnOutOfScope, ExternalSyncStatus: SyncNotSynced},
		{ID: "synced", ColumnStatus: ColumnResolved, ExternalSyncStatus: SyncSynced},
		{ID: "failed", ColumnStatus: ColumnResolved, ExternalSyncStatus: SyncFailed, ExternalSyncError: "failed"},
	} {
		card.SourceType = SourceMeegle
		requireNoError(t, s.CreateBugCard(ctx, card))
		changed, err := s.ReopenReassignedBugFromUpstream(ctx, card.ID)
		requireNoError(t, err)
		assertEqual(t, changed, false)
		if card.ColumnStatus == ColumnResolved {
			changed, err = s.MarkBugReassignedFromUpstream(ctx, card.ID, "ignored")
			requireNoError(t, err)
			assertEqual(t, changed, false)
		}
		if card.ExternalSyncStatus == SyncSynced {
			requireNoRows(t, s.StartBugResolution(ctx, card.ID))
			continue
		}
		requireNoError(t, s.StartBugResolution(ctx, card.ID))
		requireNoRows(t, s.StartBugResolution(ctx, card.ID))
		changed, err = s.MarkBugReassignedFromUpstream(ctx, card.ID, "ignored")
		requireNoError(t, err)
		assertEqual(t, changed, false)
		got, err := s.GetBugCard(ctx, card.ID)
		requireNoError(t, err)
		assertEqual(t, got.ColumnStatus, card.ColumnStatus)
		assertEqual(t, got.ExternalSyncStatus, SyncInProgress)
		assertEqual(t, got.ExternalSyncError, "")
	}
}
