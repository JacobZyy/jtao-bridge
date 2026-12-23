package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

func TestOpen(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("JTAO_BRIDGE_DB", "")
	openTestStore(t, "")
	_, err := os.Stat(filepath.Join(home, ".jtao-bridge", "bridge.db"))
	requireNoError(t, err)

	path := filepath.Join(home, "data", "bridge #%.db")
	t.Setenv("JTAO_BRIDGE_DB", path)
	s := openTestStore(t, "")
	file, err := os.Stat(path)
	requireNoError(t, err)
	if runtime.GOOS != "windows" && file.Mode().Perm() != 0o600 {
		t.Fatalf("database permissions = %v, want 0600", file.Mode().Perm())
	}
	var mode string
	requireNoError(t, s.db.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode))
	assertEqual(t, mode, "wal")
	assertEqual(t, s.db.Stats().MaxOpenConnections, 1)

	created, err := s.CreateBotEvent(t.Context(), BotEvent{Channel: "lark", IdempotencyKey: "persisted"})
	requireNoError(t, err)
	assertEqual(t, created, true)
	requireNoError(t, s.Close())

	reopened := openTestStore(t, "")
	event, err := reopened.GetBotEvent(t.Context(), "lark", "persisted")
	requireNoError(t, err)
	assertEqual(t, event.IdempotencyKey, "persisted")
	if event.CreatedAt.IsZero() || !event.CreatedAt.Equal(event.UpdatedAt) {
		t.Fatalf("invalid initial event timestamps: %v, %v", event.CreatedAt, event.UpdatedAt)
	}
}

func TestBotEventCRUD(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "bridge.db"))
	ctx := t.Context()
	want := BotEvent{
		Channel:        "lark",
		IdempotencyKey: "message-1",
		ChatID:         "oc_chat",
		MessageID:      "om_message",
		SenderOpenID:   "ou_owner",
		Status:         "received",
		Payload:        []byte(`{"text":"Bug report"}`),
		CreatedAt:      time.Unix(1_700_000_000, 123_456_789).UTC(),
		UpdatedAt:      time.Unix(1_700_000_001, 0).UTC(),
	}
	created, err := s.CreateBotEvent(ctx, want)
	requireNoError(t, err)
	assertEqual(t, created, true)
	duplicate := want
	duplicate.Status = "ignored"
	created, err = s.CreateBotEvent(ctx, duplicate)
	requireNoError(t, err)
	assertEqual(t, created, false)
	got, err := s.GetBotEvent(ctx, want.Channel, want.IdempotencyKey)
	requireNoError(t, err)
	assertEqual(t, got, want)

	otherChannel := want
	otherChannel.Channel = "second-channel"
	created, err = s.CreateBotEvent(ctx, otherChannel)
	requireNoError(t, err)
	assertEqual(t, created, true)

	want.Status = "ignored"
	want.Payload = nil
	requireNoError(t, s.UpdateBotEvent(ctx, want))
	events, err := s.ListBotEvents(ctx)
	requireNoError(t, err)
	if len(events) != 2 || !events[0].UpdatedAt.After(want.UpdatedAt) {
		t.Fatalf("expected two events and an updated timestamp, got %#v", events)
	}
	want.UpdatedAt = events[0].UpdatedAt
	assertEqual(t, events, []BotEvent{want, otherChannel})

	requireNoError(t, s.DeleteBotEvent(ctx, want.Channel, want.IdempotencyKey))
	_, err = s.GetBotEvent(ctx, want.Channel, want.IdempotencyKey)
	requireNoRows(t, err)
	requireNoRows(t, s.UpdateBotEvent(ctx, want))
	requireNoRows(t, s.DeleteBotEvent(ctx, want.Channel, want.IdempotencyKey))
}

func TestConcurrentBotEventClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.db")
	stores := []*Store{openTestStore(t, path), openTestStore(t, path)}
	event := BotEvent{Channel: "lark", IdempotencyKey: "one-event"}
	type claim struct {
		created bool
		err     error
	}
	const attempts = 16
	results := make(chan claim, attempts)
	for i := range attempts {
		go func(s *Store) {
			created, err := s.CreateBotEvent(t.Context(), event)
			results <- claim{created: created, err: err}
		}(stores[i%len(stores)])
	}
	claimed := 0
	for range attempts {
		result := <-results
		if result.err != nil {
			t.Error(result.err)
		}
		if result.created {
			claimed++
		}
	}
	assertEqual(t, claimed, 1)
}

func TestBugProjectCRUD(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "bridge.db"))
	ctx := t.Context()
	want := config.BugProjectConfig{
		ID:               "project-1",
		Name:             "Frontend workspace",
		MeegleProjectKey: "project_key",
		FeishuChatIDs:    []string{"oc_team", "oc_other"},
		WorkspaceRoot:    t.TempDir(),
		RepoRole:         config.RepoRoleFrontend,
		OwnedPaths:       []string{"src/", "apps/web/"},
		APIClientPaths:   []string{"src/api/"},
		DeliveryMode:     config.DeliveryModeMergeAndPush,
		MeegleBugType:    "issue",
		MeegleRoleHints:  []string{"Web"},
		Enabled:          true,
	}
	requireNoError(t, s.CreateBugProject(ctx, want))
	got, err := s.GetBugProject(ctx, want.ID)
	requireNoError(t, err)
	assertEqual(t, got, want)

	want.Name = "Web workspace"
	want.OwnedPaths = []string{}
	want.MeegleRoleHints = nil
	want.Enabled = false
	want.Archived = true
	requireNoError(t, s.UpdateBugProject(ctx, want))
	projects, err := s.ListBugProjects(ctx)
	requireNoError(t, err)
	assertEqual(t, projects, []config.BugProjectConfig{want})

	requireNoError(t, s.DeleteBugProject(ctx, want.ID))
	_, err = s.GetBugProject(ctx, want.ID)
	requireNoRows(t, err)
	requireNoRows(t, s.UpdateBugProject(ctx, want))
	requireNoRows(t, s.DeleteBugProject(ctx, want.ID))
}

func TestBugCardCRUD(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "bridge.db"))
	ctx := t.Context()
	want := BugCard{
		ID:                   "bug-1",
		SourceType:           SourceLarkIM,
		SourceChatID:         "oc_team",
		SourceMessageID:      "om_report",
		MeegleProjectKey:     "project_key",
		MeegleStoryID:        "42",
		MeegleStoryName:      "Checkout",
		ProjectID:            "checkout",
		MeegleWorkItemID:     "123456",
		MeegleURL:            "https://example.com/bugs/123456",
		Title:                "'Save' button doesn't align",
		Description:          "The button wraps on narrow screens",
		Reporter:             "ou_reporter",
		CurrentOperatorNames: []string{"Alex"},
		ColumnStatus:         ColumnFixing,
		BoundaryVerdict:      BoundaryFrontendLocal,
		BoundaryReason:       "Button styles are local",
		TriageSummary:        "Check responsive layout",
		EvidenceRefs:         []string{"file:src/App.tsx:42"},
		HandoffDraft:         "Ask the UI owner",
		DecisionQuestions:    []string{"Which browser?"},
		VerifyGuide:          "Open the form on mobile",
		RootCauseDraft:       "Styles", RootCauseFinal: "Mobile override",
		SolutionDraft:      "Updated CSS",
		SolutionFinal:      "Fixed button alignment",
		ExternalSyncStatus: SyncInProgress,
		ExternalSyncError:  "Previous request timed out",
		WorkspaceRoot:      t.TempDir(),
		MatchedRepos:       []BugMatchedRepo{},
		CreatedAt:          time.Unix(1_700_000_000, 987_654_321).UTC(),
		UpdatedAt:          time.Unix(1_700_000_002, 0).UTC(),
	}
	requireNoError(t, s.CreateBugCard(ctx, want))
	got, err := s.GetBugCard(ctx, want.ID)
	requireNoError(t, err)
	assertEqual(t, got, want)
	got, err = s.GetBugCardByMeegleWorkItem(ctx, want.MeegleProjectKey, want.MeegleWorkItemID)
	requireNoError(t, err)
	assertEqual(t, got, want)

	duplicate := want
	duplicate.ID = "duplicate-bug"
	if err := s.CreateBugCard(ctx, duplicate); err == nil {
		t.Fatal("created two cards for one Meegle work item")
	}

	want.ColumnStatus = ColumnPendingVerify
	want.MeegleStoryID, want.MeegleStoryName, want.ProjectID = "43", "Cart", "cart"
	want.EvidenceRefs = append(want.EvidenceRefs, "file:src/button.css")
	want.DecisionQuestions = []string{}
	want.ExternalSyncStatus = SyncSynced
	want.ExternalSyncError = ""
	requireNoError(t, s.UpdateBugCard(ctx, want))
	cards, err := s.ListBugCards(ctx)
	requireNoError(t, err)
	if len(cards) != 1 || !cards[0].UpdatedAt.After(want.UpdatedAt) {
		t.Fatalf("expected one card and an updated timestamp, got %#v", cards)
	}
	want.UpdatedAt = cards[0].UpdatedAt
	assertEqual(t, cards, []BugCard{want})

	requireNoError(t, s.DeleteBugCard(ctx, want.ID))
	_, err = s.GetBugCard(ctx, want.ID)
	requireNoRows(t, err)
	requireNoRows(t, s.UpdateBugCard(ctx, want))
	requireNoRows(t, s.DeleteBugCard(ctx, want.ID))
}

func TestResolveFieldsCachePersistsByProjectAndState(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bridge.db")
	s := openTestStore(t, path)
	_, err := s.GetResolveFieldsCache(ctx, "web", "RESOLVED")
	requireNoRows(t, err)

	notes := []byte(`[{"fieldKey":"notes"}]`)
	category := []byte(`[{"fieldKey":"category"}]`)
	requireNoError(t, s.UpsertResolveFieldsCache(ctx, "web", "RESOLVED", notes))
	requireNoError(t, s.UpsertResolveFieldsCache(ctx, "web", "CLOSED", notes))
	requireNoError(t, s.UpsertResolveFieldsCache(ctx, "api", "RESOLVED", []byte("[]")))
	requireNoError(t, s.UpsertResolveFieldsCache(ctx, "web", "RESOLVED", category))
	requireNoError(t, s.Close())

	s = openTestStore(t, path)
	got, err := s.GetResolveFieldsCache(ctx, "web", "RESOLVED")
	requireNoError(t, err)
	assertEqual(t, got, category)
	byProject, err := s.ListResolveFieldsCache(ctx, "RESOLVED")
	requireNoError(t, err)
	assertEqual(t, byProject, map[string][]byte{"web": category, "api": []byte("[]")})

	requireNoError(t, s.DeleteResolveFieldsCache(ctx, "web", "RESOLVED"))
	_, err = s.GetResolveFieldsCache(ctx, "web", "RESOLVED")
	requireNoRows(t, err)
	got, err = s.GetResolveFieldsCache(ctx, "web", "CLOSED")
	requireNoError(t, err)
	assertEqual(t, got, notes)
	got, err = s.GetResolveFieldsCache(ctx, "api", "RESOLVED")
	requireNoError(t, err)
	assertEqual(t, got, []byte("[]"))
}

func TestBugWorkItemLinkCRUD(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "bridge.db"))
	ctx := t.Context()
	want := BugWorkItemLink{
		BugID:         "bug-1",
		WorkspacePath: t.TempDir(),
		WorkItemID:    "fix-button",
		Title:         "Fix button alignment",
		State:         "running",
	}
	if err := s.CreateBugWorkItemLink(ctx, want); err == nil {
		t.Fatal("created a link for a missing card")
	}
	requireNoError(t, s.CreateBugCard(ctx, BugCard{ID: want.BugID, SourceType: SourceManual}))
	requireNoError(t, s.CreateBugCard(ctx, BugCard{ID: "other-bug", SourceType: SourceManual}))
	card, err := s.GetBugCard(ctx, want.BugID)
	requireNoError(t, err)
	assertEqual(t, card.ColumnStatus, ColumnTriaging)
	assertEqual(t, card.BoundaryVerdict, BoundaryUnknown)
	assertEqual(t, card.ExternalSyncStatus, SyncNotSynced)

	requireNoError(t, s.CreateBugWorkItemLink(ctx, want))
	got, err := s.GetBugWorkItemLink(ctx, want.BugID, want.WorkspacePath, want.WorkItemID)
	requireNoError(t, err)
	assertEqual(t, got, want)
	other := want
	other.BugID = "other-bug"
	requireNoError(t, s.CreateBugWorkItemLink(ctx, other))

	want.State = "done"
	want.Branch = "fix/button"
	want.CommitHash = "a1b2c3d"
	requireNoError(t, s.UpdateBugWorkItemLink(ctx, want))
	links, err := s.ListBugWorkItemLinks(ctx, want.BugID)
	requireNoError(t, err)
	assertEqual(t, links, []BugWorkItemLink{want})

	requireNoError(t, s.DeleteBugWorkItemLink(ctx, want.BugID, want.WorkspacePath, want.WorkItemID))
	_, err = s.GetBugWorkItemLink(ctx, want.BugID, want.WorkspacePath, want.WorkItemID)
	requireNoRows(t, err)
	requireNoRows(t, s.UpdateBugWorkItemLink(ctx, want))
	requireNoRows(t, s.DeleteBugWorkItemLink(ctx, want.BugID, want.WorkspacePath, want.WorkItemID))

	requireNoError(t, s.CreateBugWorkItemLink(ctx, want))
	auditID, err := s.CreateAuditLog(ctx, AuditLog{Action: "link", BugID: want.BugID})
	requireNoError(t, err)
	requireNoError(t, s.DeleteBugCard(ctx, want.BugID))
	links, err = s.ListBugWorkItemLinks(ctx, want.BugID)
	requireNoError(t, err)
	assertEqual(t, links, []BugWorkItemLink{})
	links, err = s.ListBugWorkItemLinks(ctx, other.BugID)
	requireNoError(t, err)
	assertEqual(t, links, []BugWorkItemLink{other})
	log, err := s.GetAuditLog(ctx, auditID)
	requireNoError(t, err)
	assertEqual(t, log.BugID, want.BugID)
}

func TestAuditLogCRUD(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "bridge.db"))
	ctx := t.Context()
	want := AuditLog{
		Action:    "resolve",
		Actor:     "ou_owner",
		BugID:     "bug-1",
		Details:   "Resolution confirmed",
		CreatedAt: time.Unix(1_700_000_000, 876_543_210).UTC(),
	}
	id, err := s.CreateAuditLog(ctx, want)
	requireNoError(t, err)
	if id <= 0 {
		t.Fatalf("invalid audit log ID %d", id)
	}
	want.ID = id
	log, err := s.GetAuditLog(ctx, id)
	requireNoError(t, err)
	assertEqual(t, log, want)

	want.Details = "Resolution reported to the project"
	requireNoError(t, s.UpdateAuditLog(ctx, want))
	logs, err := s.ListAuditLogs(ctx)
	requireNoError(t, err)
	assertEqual(t, logs, []AuditLog{want})

	requireNoError(t, s.DeleteAuditLog(ctx, id))
	_, err = s.GetAuditLog(ctx, id)
	requireNoRows(t, err)
	requireNoRows(t, s.UpdateAuditLog(ctx, want))
	requireNoRows(t, s.DeleteAuditLog(ctx, id))
}

func openTestStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(t.Context(), path)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, s.Close()) })
	return s
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func requireNoRows(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("got %v, want sql.ErrNoRows", err)
	}
}

func assertEqual(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestMigrateSplitResolution(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "old.db")
	s := openTestStore(t, path)
	requireNoError(t, s.CreateBugCard(ctx, BugCard{ID: "old", SourceType: SourceManual, ColumnStatus: ColumnResolved}))
	_, err := s.db.ExecContext(ctx, `
	UPDATE bug_cards SET resolution_reason_final='combined', resolution_reason_draft='old draft';
	ALTER TABLE bug_cards DROP COLUMN root_cause_draft;
	ALTER TABLE bug_cards DROP COLUMN solution_draft;
	ALTER TABLE bug_cards DROP COLUMN root_cause_final;
	ALTER TABLE bug_cards DROP COLUMN solution_final;
	ALTER TABLE bug_projects ADD COLUMN meegle_resolve_field_key TEXT NOT NULL DEFAULT 'obsolete';
	INSERT INTO meegle_resolve_field_cache(meegle_project_key,target_state_key,fields_json,updated_at)
	VALUES ('web','RESOLVED','[{"fieldKey":"field_3329ac"}]',CURRENT_TIMESTAMP);`)
	requireNoError(t, err)
	requireNoError(t, s.Close())
	for range 2 {
		s = openTestStore(t, path)
		card, err := s.GetBugCard(ctx, "old")
		requireNoError(t, err)
		if card.ResolutionReasonFinal != "combined" || card.RootCauseDraft != "" || card.SolutionDraft != "" || card.RootCauseFinal != "" || card.SolutionFinal != "" {
			t.Fatalf("migrated %+v", card)
		}
		if _, err := s.GetResolveFieldsCache(ctx, "web", "RESOLVED"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("stale cache hit: %v", err)
		}
		all, err := s.ListResolveFieldsCache(ctx, "RESOLVED")
		requireNoError(t, err)
		assertEqual(t, len(all), 0)
		requireNoError(t, s.Close())
	}
}
