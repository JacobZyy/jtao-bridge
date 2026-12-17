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
ALTER TABLE bug_cards DROP COLUMN assist_only;
ALTER TABLE bug_cards DROP COLUMN operator_names;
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
	assertEqual(t, card.AssistOnly, false)
	assertEqual(t, len(card.CurrentOperatorNames), 0)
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

func TestBugCardMatchedReposMigrationAndPersistence(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "board.db")
	s := openTestStore(t, path)
	card := BugCard{ID: "existing", SourceType: SourceMeegle, MeegleProjectKey: "project", MeegleWorkItemID: "1", Title: "Existing"}
	requireNoError(t, s.CreateBugCard(ctx, card))
	_, err := s.db.ExecContext(ctx, "ALTER TABLE bug_cards DROP COLUMN matched_repos")
	requireNoError(t, err)
	requireNoError(t, s.Close())

	s = openTestStore(t, path)
	got, err := s.GetBugCard(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, got.Title, card.Title)
	assertEqual(t, got.MatchedRepos, []BugMatchedRepo{})
	matches := []BugMatchedRepo{
		{Name: "panel", WorkspaceRoot: "/ui", Branch: "release/next", RepoRole: "frontend", Reason: "Renders the selection"},
		{Name: "items", WorkspaceRoot: "/service", Branch: "main", RepoRole: "backend", Reason: "Declares the response"},
	}
	got.WorkspaceRoot, got.MatchedRepos = matches[0].WorkspaceRoot, matches
	requireNoError(t, s.UpdateMutableBugCard(ctx, got))
	got.Title, got.MatchedRepos = "Updated", nil
	created, updated, err := s.UpsertMeegleBugCard(ctx, got)
	requireNoError(t, err)
	assertEqual(t, created, false)
	assertEqual(t, updated, true)
	requireNoError(t, s.CreateBugCard(ctx, BugCard{ID: "new", SourceType: SourceManual, MatchedRepos: matches[:1]}))
	requireNoError(t, s.Close())

	s = openTestStore(t, path)
	got, err = s.GetBugCardByMeegleWorkItem(ctx, card.MeegleProjectKey, card.MeegleWorkItemID)
	requireNoError(t, err)
	assertEqual(t, got.Title, "Updated")
	assertEqual(t, got.WorkspaceRoot, matches[0].WorkspaceRoot)
	assertEqual(t, got.MatchedRepos, matches)
	board, err := s.ListBugBoard(ctx)
	requireNoError(t, err)
	assertEqual(t, len(board), 2)
	assertEqual(t, board[0].MatchedRepos, matches)
	assertEqual(t, board[1].MatchedRepos, matches[:1])

	got.MatchedRepos = nil
	requireNoError(t, s.UpdateBugCard(ctx, got))
	var stored string
	requireNoError(t, s.db.QueryRowContext(ctx, "SELECT matched_repos FROM bug_cards WHERE id = ?", card.ID).Scan(&stored))
	assertEqual(t, stored, "[]")
}

func TestBugCardMatchedReposJSON(t *testing.T) {
	for _, card := range []any{BugCard{}, NewBugCardWithLinks(BugCard{}, nil, nil)} {
		data, err := json.Marshal(card)
		requireNoError(t, err)
		var fields map[string]json.RawMessage
		requireNoError(t, json.Unmarshal(data, &fields))
		assertEqual(t, string(fields["matchedRepos"]), "[]")
	}
	repo := BugMatchedRepo{Name: "form", WorkspaceRoot: "/form", Branch: "topic", RepoRole: "fullstack", Reason: "Handles input"}
	card := NewBugCardWithLinks(BugCard{ID: "example", MatchedRepos: []BugMatchedRepo{repo}},
		[]BugWorkItemLink{{WorkItemID: "work"}}, []BugThreadLink{{ThreadID: "thread"}})
	data, err := json.Marshal(card)
	requireNoError(t, err)
	var fields map[string]json.RawMessage
	requireNoError(t, json.Unmarshal(data, &fields))
	assertEqual(t, string(fields["matchedRepos"]), `[{"name":"form","workspaceRoot":"/form","branch":"topic","repoRole":"fullstack","reason":"Handles input"}]`)
	var decoded BugCardWithLinks
	requireNoError(t, json.Unmarshal(data, &decoded))
	assertEqual(t, decoded, card)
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
