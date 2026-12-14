package bug

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type syncSource struct {
	spaces   []meegle.ProjectInfo
	items    map[string][]meegle.Bug
	byStory  map[string][]meegle.Bug
	searches []string
	queries  []meegle.ListBugsOptions
}

func (s *syncSource) SearchProjects(_ context.Context, query string) ([]meegle.ProjectInfo, error) {
	s.searches = append(s.searches, query)
	return s.spaces, nil
}

func (s *syncSource) ListBugsWithOptions(_ context.Context, opts meegle.ListBugsOptions) ([]meegle.Bug, error) {
	s.queries = append(s.queries, opts)
	if items, ok := s.byStory[opts.StoryName]; ok {
		return items, nil
	}
	return s.items[opts.ProjectKey], nil
}

type statusSource struct {
	syncSource
	status func(context.Context, meegle.WorkItemRef) (string, string, error)
}

func (s *statusSource) GetBugStatus(ctx context.Context, item meegle.WorkItemRef) (string, string, error) {
	return s.status(ctx, item)
}

func TestSyncDiscoversSpacesOnlyWithoutEnabledProjects(t *testing.T) {
	engine, cfg := engineFixture(t, false, nil, nil)
	engine.currentConfig = func() config.Config { return cfg }
	cfg.Projects = nil
	source := &syncSource{
		spaces: []meegle.ProjectInfo{{ProjectKey: "a", SimpleName: "alpha"}, {ProjectKey: "b"}, {ProjectKey: "a"}, {}},
		items: map[string][]meegle.Bug{
			"a": {{ID: "10", Title: "A"}},
			"b": {{ID: "10", Title: "B"}},
		},
	}
	if _, err := engine.SyncMeegle(t.Context(), SyncRequest{ProjectID: "missing"}, source); !errors.Is(err, ErrSyncProject) {
		t.Fatalf("missing project = %v", err)
	}
	summary, err := engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	want := []meegle.ListBugsOptions{
		{ProjectKey: "a", SimpleName: "alpha", WorkItemType: "issue", OnlyAssignedToMe: true, IncludeLinkedStory: true},
		{ProjectKey: "b", WorkItemType: "issue", OnlyAssignedToMe: true, IncludeLinkedStory: true},
	}
	if err != nil || summary.Created != 2 || summary.Projects != 2 || len(summary.Errors) != 0 ||
		!slices.Equal(source.searches, []string{""}) || !slices.Equal(source.queries, want) {
		t.Fatalf("sync = %+v, %v, searches = %q, queries = %+v", summary, err, source.searches, source.queries)
	}
	cfg.Projects = []config.BugProjectConfig{{ID: "disabled", MeegleProjectKey: "c"}}
	cfg.OnlyAssignedToMe = new(bool)
	source.queries = nil
	summary, err = engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || summary.Unchanged != 2 || len(source.searches) != 2 || len(source.queries) != 2 || source.queries[0].OnlyAssignedToMe {
		t.Fatalf("disabled mappings = %+v, %v, queries = %+v", summary, err, source.queries)
	}
	cfg.Projects = append(cfg.Projects, config.BugProjectConfig{
		ID: "manual", Enabled: true, MeegleProjectKey: "a", MeegleStoryName: "Checkout", MeegleStoryFieldKey: "story",
	})
	source.queries = nil
	summary, err = engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || summary.Projects != 1 || len(source.searches) != 2 || len(source.queries) != 1 ||
		source.queries[0].StoryName != "Checkout" || source.queries[0].StoryFieldKey != "story" || source.queries[0].OnlyAssignedToMe {
		t.Fatalf("configured sync = %+v, %v, queries = %+v", summary, err, source.queries)
	}
}

func TestSyncSkipsHistoricalBugsAndTriagesReopenedAndOpenCardsOnce(t *testing.T) {
	var classified []string
	engine, cfg := engineFixture(t, true, classifyFunc(func(_ context.Context, project config.BugProjectConfig, report boundary.Report) boundary.Result {
		classified = append(classified, report.Title)
		if project.WorkspaceRoot == "" {
			t.Fatal("triage missing mapped workspace")
		}
		if report.Title == "Unclassified" {
			return boundary.Result{Verdict: store.BoundaryOutOfScopeBackend}
		}
		return frontendFinding()
	}), nil)
	engine.BindStory = func(context.Context, config.BugProjectConfig, meegle.Bug) (config.BugProjectConfig, error) {
		t.Fatal("attempted to bind a mapped or closed bug")
		return config.BugProjectConfig{}, nil
	}
	project := cfg.Projects[0]
	for _, id := range []string{"syncing", "unclassified", "resolved"} {
		card := store.BugCard{ID: id, Title: id, SourceType: store.SourceMeegle, MeegleProjectKey: project.MeegleProjectKey, MeegleWorkItemID: id}
		if id == "syncing" {
			card.ExternalSyncStatus = store.SyncInProgress
		}
		if id == "resolved" {
			card.ColumnStatus = store.ColumnResolved
			card.BoundaryVerdict = store.BoundaryOutOfScopeBackend
			card.ResolutionReasonFinal = "Previous fix"
			card.ExternalSyncStatus = store.SyncFailed
			card.ExternalSyncError = "Old error"
		}
		if err := engine.db.CreateBugCard(t.Context(), card); err != nil {
			t.Fatal(err)
		}
	}
	original, err := engine.db.GetBugCard(t.Context(), "syncing")
	if err != nil {
		t.Fatal(err)
	}
	source := &syncSource{items: map[string][]meegle.Bug{project.MeegleProjectKey: {
		{ID: "old", Title: "Never imported", StatusKey: "RESOLVED", LinkedStoryID: "42"},
		{ID: "syncing", Title: "Changed upstream", StatusName: "已关闭"},
		{ID: "resolved", Title: "Reopened", StatusKey: "REOPENED"},
		{ID: "unclassified", Title: "Unclassified"},
		{ID: "new", Title: "New bug", StatusKey: "OPEN", LinkedStoryID: "42"},
	}}}
	summary, err := engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || summary.Created != 1 || summary.Updated != 2 || len(summary.Errors) != 0 {
		t.Fatalf("sync = %+v, %v", summary, err)
	}
	summary, err = engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || summary.Created != 0 || summary.Updated != 0 || summary.Unchanged != 3 || len(summary.Errors) != 0 ||
		!slices.Equal(classified, []string{"Reopened", "Unclassified", "New bug"}) {
		t.Fatalf("repeat sync = %+v, %v, classified = %v", summary, err, classified)
	}
	cards, err := engine.db.ListBugCards(t.Context())
	if err != nil || len(cards) != 4 {
		t.Fatalf("cards = %+v, %v", cards, err)
	}
	for _, card := range cards {
		switch card.MeegleWorkItemID {
		case "syncing":
			if !reflect.DeepEqual(original, card) {
				t.Errorf("upstream closure interrupted a local resolution = %+v", card)
			}
		case "resolved":
			if card.ColumnStatus != store.ColumnTriaging || card.BoundaryVerdict != store.BoundaryFrontendLocal ||
				card.Title != "Reopened" || card.ResolutionReasonFinal != "" ||
				card.ExternalSyncStatus != store.SyncNotSynced || card.ExternalSyncError != "" {
				t.Errorf("reopened local card = %+v", card)
			}
		case "unclassified":
			if card.ColumnStatus != store.ColumnOutOfScope {
				t.Errorf("missing backend triage = %+v", card)
			}
		case "new":
			if card.BoundaryVerdict != store.BoundaryFrontendLocal || card.ColumnStatus != store.ColumnTriaging {
				t.Errorf("expected read-only frontend triage = %+v", card)
			}
		default:
			t.Errorf("unexpected historical card = %+v", card)
		}
	}
}

func TestSyncResolvesListedAndReassignedBugs(t *testing.T) {
	for _, tc := range []struct {
		column                     store.ColumnStatus
		key, name, previous, final string
	}{
		{store.ColumnNeedsHuman, "RESOLVED", "已解决", "", "Synced from Feishu Project (已解决)"},
		{store.ColumnTriaging, "CLOSED", "", "", "Synced from Feishu Project (CLOSED)"},
		{store.ColumnPendingVerify, "custom", "已解决", "Confirmed fix", "Confirmed fix"},
	} {
		for _, via := range []string{"MQL", "get"} {
			t.Run(string(tc.column)+"/"+via, func(t *testing.T) {
				engine, cfg := engineFixture(t, false, nil, nil)
				project := cfg.Projects[0]
				ref := meegle.WorkItemRef{ProjectKey: project.MeegleProjectKey, WorkItemID: "42"}
				card := store.BugCard{
					ID: "local", Title: "Original", SourceType: store.SourceMeegle,
					MeegleProjectKey: ref.ProjectKey, MeegleWorkItemID: ref.WorkItemID, ColumnStatus: tc.column,
					ExternalSyncStatus: store.SyncFailed, ExternalSyncError: "Stale error", ResolutionReasonFinal: tc.previous,
				}
				if err := engine.db.CreateBugCard(t.Context(), card); err != nil {
					t.Fatal(err)
				}
				reads := 0
				source := &statusSource{status: func(ctx context.Context, item meegle.WorkItemRef) (string, string, error) {
					reads++
					if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || item != ref {
						t.Fatalf("unexpected status lookup: %+v, deadline = %t, err = %v", item, ok, ctx.Err())
					}
					return tc.key, tc.name, nil
				}}
				wantReads := 1
				if via == "MQL" {
					wantReads = 0
					source.items = map[string][]meegle.Bug{ref.ProjectKey: {
						{ID: ref.WorkItemID, Title: "Changed upstream", StatusKey: tc.key, StatusName: tc.name},
					}}
				}
				req := SyncRequest{ProjectID: project.ID}
				summary, err := engine.SyncMeegle(t.Context(), req, source)
				if err != nil || len(summary.Errors) != 0 || summary.Created != 0 || summary.Updated != 1 ||
					len(source.queries) != 1 || !source.queries[0].OnlyAssignedToMe || reads != wantReads {
					t.Fatalf("sync = %+v, %v, reads = %d", summary, err, reads)
				}
				got := onlyCard(t, engine)
				if got.ID != card.ID || got.Title != card.Title || got.ColumnStatus != store.ColumnResolved ||
					got.ExternalSyncStatus != store.SyncSynced || got.ExternalSyncError != "" || got.ResolutionReasonFinal != tc.final {
					t.Fatalf("resolved card = %+v", got)
				}
				summary, err = engine.SyncMeegle(t.Context(), req, source)
				if err != nil || len(summary.Errors) != 0 || summary.Updated != 0 || reads != wantReads || !reflect.DeepEqual(got, onlyCard(t, engine)) {
					t.Fatalf("repeat sync = %+v, %v, reads = %d", summary, err, reads)
				}
			})
		}
	}
}

func TestSyncReconcilesMissingCardsByProjectAndWorkItem(t *testing.T) {
	engine, cfg := engineFixture(t, false, nil, nil)
	project := cfg.Projects[0]
	key := project.MeegleProjectKey
	otherStory := project
	otherStory.ID, otherStory.MeegleStoryName = "other-story", "Another story"
	cfg.Projects = append(cfg.Projects, otherStory)
	engine.currentConfig = func() config.Config { return cfg }
	for _, card := range []store.BugCard{
		{ID: "seen", MeegleProjectKey: key, MeegleWorkItemID: "1"},
		{ID: "still-open", MeegleProjectKey: key, MeegleWorkItemID: "2"},
		{ID: "syncing", MeegleProjectKey: key, MeegleWorkItemID: "3", ExternalSyncStatus: store.SyncInProgress},
		{ID: "no-item", MeegleProjectKey: key},
		{ID: "no-project", MeegleWorkItemID: "4"},
		{ID: "unmapped", MeegleProjectKey: "elsewhere", MeegleWorkItemID: "1"},
	} {
		card.Title, card.SourceType, card.ColumnStatus = card.ID, store.SourceMeegle, store.ColumnNeedsHuman
		if err := engine.db.CreateBugCard(t.Context(), card); err != nil {
			t.Fatal(err)
		}
	}
	open := meegle.WorkItemRef{ProjectKey: key, WorkItemID: "2"}
	unmapped := meegle.WorkItemRef{ProjectKey: "elsewhere", WorkItemID: "1"}
	var reads []meegle.WorkItemRef
	source := &statusSource{status: func(_ context.Context, item meegle.WorkItemRef) (string, string, error) {
		reads = append(reads, item)
		if item == open {
			return "OPEN", "", nil
		}
		return "CLOSED", "", nil
	}}
	source.byStory = map[string][]meegle.Bug{
		project.MeegleStoryName:    {{ID: "1", Title: "seen", StatusKey: "OPEN"}},
		otherStory.MeegleStoryName: {},
	}
	summary, err := engine.SyncMeegle(t.Context(), SyncRequest{ProjectID: project.ID}, source)
	if err != nil || len(summary.Errors) != 0 || summary.Updated != 0 || !slices.Equal(reads, []meegle.WorkItemRef{open}) {
		t.Fatalf("scoped sync = %+v, %v, reads = %+v", summary, err, reads)
	}
	reads = nil
	summary, err = engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || len(summary.Errors) != 0 || summary.Projects != 2 || summary.Updated != 1 ||
		!slices.Equal(reads, []meegle.WorkItemRef{open, unmapped}) {
		t.Fatalf("full sync = %+v, %v, reads = %+v", summary, err, reads)
	}
	got, err := engine.db.GetBugCard(t.Context(), "unmapped")
	if err != nil || got.ColumnStatus != store.ColumnResolved || got.ExternalSyncStatus != store.SyncSynced {
		t.Fatalf("unmapped card = %+v, %v", got, err)
	}
}

func TestSyncMissingStatusFailureAndConcurrentResolution(t *testing.T) {
	engine, cfg := engineFixture(t, false, nil, nil)
	project := cfg.Projects[0]
	for _, id := range []string{"failed", "claimed", "closed"} {
		if err := engine.db.CreateBugCard(t.Context(), store.BugCard{
			ID: id, Title: id, SourceType: store.SourceMeegle, ColumnStatus: store.ColumnNeedsHuman,
			MeegleProjectKey: project.MeegleProjectKey, MeegleWorkItemID: id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	source := &statusSource{status: func(ctx context.Context, item meegle.WorkItemRef) (string, string, error) {
		switch item.WorkItemID {
		case "failed":
			return "", "", errors.New("lookup failed")
		case "claimed":
			if err := engine.db.StartBugResolution(ctx, item.WorkItemID); err != nil {
				t.Fatal(err)
			}
		}
		return "RESOLVED", "", nil
	}}
	summary, err := engine.SyncMeegle(t.Context(), SyncRequest{ProjectID: project.ID}, source)
	if err != nil || summary.Updated != 1 || len(summary.Errors) != 1 || summary.Errors[0].ProjectID != project.ID ||
		!strings.Contains(summary.Errors[0].Error, "failed: lookup failed") {
		t.Fatalf("sync = %+v, %v", summary, err)
	}
	for id, want := range map[string]store.ExternalSyncStatus{"failed": store.SyncNotSynced, "claimed": store.SyncInProgress, "closed": store.SyncSynced} {
		got, err := engine.db.GetBugCard(t.Context(), id)
		if err != nil || got.ExternalSyncStatus != want || (got.ColumnStatus == store.ColumnResolved) != (id == "closed") {
			t.Errorf("card %s = %+v, %v", id, got, err)
		}
	}
}
