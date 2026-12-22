package bug

import (
	"context"
	"slices"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/jtaocli"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func TestAssistOnlyDynamicScopeAndPromotion(t *testing.T) {
	ctx := t.Context()
	triages, dispatches := 0, 0
	engine, cfg := engineFixture(t, true, classifyFunc(func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result {
		triages++
		return frontendFinding()
	}), workStub{
		create: func(_ context.Context, r jtaocli.CreateRequest) (jtaocli.WorkItem, error) {
			dispatches++
			return jtaocli.WorkItem{ID: r.ID, Title: r.Title, Status: "active"}, nil
		},
		run: func(context.Context, string, string, jtaocli.SoloOptions) (jtaocli.SoloResult, error) {
			var result jtaocli.SoloResult
			result.Run.Status = "done"
			return result, nil
		},
	})
	engine.currentConfig = func() config.Config { return cfg }
	engine.BindStory = func(context.Context, config.BugProjectConfig, meegle.Bug) (config.BugProjectConfig, error) {
		t.Fatal("unexpected auto-binding")
		return config.BugProjectConfig{}, nil
	}
	p := &cfg.Projects[0]
	p.MeegleStoryID, p.MeegleStoryName = "23", "Cart"
	other := meegle.UserInfo{UserKey: "other", Name: "Alex"}
	src := &snapshotSource{me: meegle.UserInfo{UserKey: "me", Email: "me@test"}}
	rows := []meegle.Bug{
		{ID: "1", Title: "Cart layout", LinkedStoryID: "23", StatusKey: "OPEN", CurrentStatusOperators: []meegle.UserInfo{other}},
		{ID: "2", Title: "Same name", LinkedStoryID: "24", LinkedStoryName: "Cart", StatusKey: "OPEN", CurrentStatusOperators: []meegle.UserInfo{other}},
		{ID: "3", Title: "No operator", LinkedStoryID: "23", StatusKey: "OPEN"},
	}
	src.items = map[string][]meegle.Bug{p.MeegleProjectKey: rows}
	sync := func() SyncSummary {
		t.Helper()
		result, err := engine.SyncMeegle(ctx, SyncRequest{}, src)
		engine.WaitForRuns()
		if err != nil || len(result.Errors) > 0 {
			t.Fatalf("%+v %v", result, err)
		}
		return result
	}
	if sync().Created != 1 || sync().Unchanged != 1 {
		t.Fatal("expected one stable card")
	}
	first := onlyCard(t, engine)
	if !first.AssistOnly || first.ProjectID != p.ID || !slices.Equal(first.CurrentOperatorNames, []string{"Alex"}) || triages != 0 || dispatches != 0 || src.queries[0].OnlyAssignedToMe || src.queries[0].StoryID != "23" {
		t.Fatalf("unexpected assist import %+v", first)
	}
	if changed, err := engine.ReconcileOnce(ctx); changed || err != nil {
		t.Fatalf("reconciled assistance %v %v", changed, err)
	}
	p.Archived = true
	if sync().Projects != 0 || len(src.queries) != 2 {
		t.Fatal("archived mapping queried")
	}
	p.Archived = false
	rows[0].CurrentStatusOperators = append(rows[0].CurrentStatusOperators, meegle.UserInfo{Email: "ME@test", Name: "Me"})
	if sync().Updated != 1 || sync().Unchanged != 1 {
		t.Fatal("unstable promotion")
	}
	got := onlyCard(t, engine)
	if got.ID != first.ID || got.AssistOnly || got.ColumnStatus != store.ColumnTriaging || triages != 0 || dispatches != 0 {
		t.Fatalf("promotion %+v triages %d dispatches %d", got, triages, dispatches)
	}
	p.MeegleStoryID, p.MeegleStoryName = "", ""
	if sync().Created != 1 || triages != 0 || dispatches != 0 {
		t.Fatal("project scope did not include second story safely")
	}
	rows[1].StatusKey = "CLOSED"
	if sync().Updated != 1 || sync().Updated != 0 {
		t.Fatal("terminal sync not idempotent")
	}
	closed, err := engine.db.GetBugCardByMeegleWorkItem(ctx, p.MeegleProjectKey, "2")
	if err != nil || closed.ColumnStatus != store.ColumnResolved || !closed.AssistOnly {
		t.Fatalf("closed %+v %v", closed, err)
	}
	rows[1].StatusKey = "OPEN"
	if sync().Updated != 1 || triages != 0 || dispatches != 0 {
		t.Fatal("reopened assistance was dispatched")
	}
}
