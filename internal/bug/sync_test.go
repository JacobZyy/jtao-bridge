package bug

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type syncSource struct {
	spaces   []meegle.ProjectInfo
	items    map[string][]meegle.Bug
	searches []string
	queries  []meegle.ListBugsOptions
}

func (s *syncSource) SearchProjects(_ context.Context, query string) ([]meegle.ProjectInfo, error) {
	s.searches = append(s.searches, query)
	return s.spaces, nil
}

func (s *syncSource) ListBugsWithOptions(_ context.Context, opts meegle.ListBugsOptions) ([]meegle.Bug, error) {
	s.queries = append(s.queries, opts)
	return s.items[opts.ProjectKey], nil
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

func TestSyncSkipsTerminalItemsAndTriagesOpenCardsOnce(t *testing.T) {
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
	for _, id := range []string{"existing", "unclassified", "resolved"} {
		card := store.BugCard{ID: id, Title: id, SourceType: store.SourceMeegle, MeegleProjectKey: project.MeegleProjectKey, MeegleWorkItemID: id}
		if id == "resolved" {
			card.ColumnStatus = store.ColumnResolved
		}
		if err := engine.db.CreateBugCard(t.Context(), card); err != nil {
			t.Fatal(err)
		}
	}
	original, err := engine.db.GetBugCard(t.Context(), "existing")
	if err != nil {
		t.Fatal(err)
	}
	source := &syncSource{items: map[string][]meegle.Bug{project.MeegleProjectKey: {
		{ID: "old", Title: "Never imported", StatusKey: "RESOLVED", LinkedStoryID: "42"},
		{ID: "existing", Title: "Changed upstream", StatusName: "已关闭"},
		{ID: "resolved", Title: "resolved", StatusKey: "OPEN"},
		{ID: "unclassified", Title: "Unclassified"},
		{ID: "new", Title: "New bug", StatusKey: "OPEN", LinkedStoryID: "42"},
	}}}
	summary, err := engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || summary.Created != 1 || summary.Updated != 1 || len(summary.Errors) != 0 {
		t.Fatalf("sync = %+v, %v", summary, err)
	}
	summary, err = engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || summary.Created != 0 || summary.Updated != 0 || summary.Unchanged != 3 || len(summary.Errors) != 0 ||
		!slices.Equal(classified, []string{"Unclassified", "New bug"}) {
		t.Fatalf("repeat sync = %+v, %v, classified = %v", summary, err, classified)
	}
	cards, err := engine.db.ListBugCards(t.Context())
	if err != nil || len(cards) != 4 {
		t.Fatalf("cards = %+v, %v", cards, err)
	}
	for _, card := range cards {
		switch card.MeegleWorkItemID {
		case "existing":
			if !reflect.DeepEqual(original, card) {
				t.Errorf("upstream closure changed local card = %+v", card)
			}
		case "resolved":
			if card.ColumnStatus != store.ColumnResolved {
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
