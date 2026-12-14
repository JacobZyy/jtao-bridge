package bug

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func storyEngine(t *testing.T, classifier BoundaryClassifier) (*Engine, *config.Config) {
	t.Helper()
	engine, cfg := engineFixture(t, false, classifier, nil)
	first, second := cfg.Projects[0], cfg.Projects[0]
	first.ID, first.MeegleStoryID, first.MeegleStoryName, first.TargetBranch = "cart", "10", "Cart", "release/cart"
	second.ID, second.MeegleStoryID, second.MeegleStoryName, second.TargetBranch = "checkout", "20", "Checkout", "release/checkout"
	first.FeishuChatIDs = []string{"shared", "cart-only"}
	second.FeishuChatIDs = []string{"shared", "checkout-only"}
	cfg.Projects = []config.BugProjectConfig{first, second}
	engine.currentConfig = func() config.Config { return cfg }
	return engine, &cfg
}

func TestSyncUsesLinkedStoryAcrossOverlappingQueries(t *testing.T) {
	ctx := t.Context()
	branches := make(map[string]string)
	engine, cfg := storyEngine(t, classifyFunc(func(_ context.Context, p config.BugProjectConfig, report boundary.Report) boundary.Result {
		branches[report.Title] = p.TargetBranch
		return frontendFinding()
	}))
	cart, checkout := cfg.Projects[0], cfg.Projects[1]
	other := cart
	other.ID, other.MeegleProjectKey, other.TargetBranch = "other", "elsewhere", "other-branch"
	cfg.Projects = append(cfg.Projects, other)
	// Both story queries return the same rows. The same IDs also exist in a
	// different space, and names can change or be missing upstream.
	source := &syncSource{items: map[string][]meegle.Bug{
		cart.MeegleProjectKey: {
			{ID: "1", Title: "First", LinkedStoryID: "20", LinkedStoryName: "New checkout"},
			{ID: "2", Title: "Second", LinkedStoryID: "10"},
			{ID: "3", Title: "Unknown", LinkedStoryID: "30", LinkedStoryName: "Other story"},
			{ID: "4", Title: "No link"},
		},
		other.MeegleProjectKey: {{ID: "2", Title: "Elsewhere", LinkedStoryID: "10"}},
	}}
	summary, err := engine.SyncMeegle(ctx, SyncRequest{}, source)
	if err != nil || len(summary.Errors) != 0 || summary.Created != 5 || summary.Unchanged != 0 || summary.Projects != 3 {
		t.Fatalf("sync = %+v, %v", summary, err)
	}
	if !reflect.DeepEqual(branches, map[string]string{
		"First": checkout.TargetBranch, "Second": cart.TargetBranch, "Unknown": "", "No link": "", "Elsewhere": other.TargetBranch,
	}) {
		t.Fatalf("triage branches = %v", branches)
	}
	check := func(key, workItem, projectID, storyID, storyName string) store.BugCard {
		t.Helper()
		card, err := engine.db.GetBugCardByMeegleWorkItem(ctx, key, workItem)
		if err != nil || card.ProjectID != projectID || card.MeegleStoryID != storyID || card.MeegleStoryName != storyName {
			t.Fatalf("attribution for %s/%s = %+v, %v", key, workItem, card, err)
		}
		return card
	}
	key := cart.MeegleProjectKey
	first := check(key, "1", checkout.ID, "20", "New checkout")
	check(key, "2", cart.ID, "10", "Cart")
	check(key, "3", "", "30", "Other story")
	unassigned := check(key, "4", "", "", "")
	check(other.MeegleProjectKey, "2", other.ID, "10", "Cart")
	if project, ok := mappedProject(cfg.Projects, first, first.WorkspaceRoot); !ok || project.TargetBranch != checkout.TargetBranch {
		t.Fatalf("shared workspace selected %+v", project)
	}
	if unassigned.WorkspaceRoot != "" {
		t.Fatalf("inherited workspace from query = %+v", unassigned)
	}
	slices.Reverse(cfg.Projects)
	summary, err = engine.SyncMeegle(ctx, SyncRequest{}, source)
	if err != nil || len(summary.Errors) != 0 || summary.Unchanged != 5 || summary.Updated != 0 {
		t.Fatalf("reordered sync = %+v, %v", summary, err)
	}
	source.items[key][0].LinkedStoryID, source.items[key][0].LinkedStoryName = "10", ""
	source.items[key][3].LinkedStoryID = "20"
	summary, err = engine.SyncMeegle(ctx, SyncRequest{}, source)
	if err != nil || len(summary.Errors) != 0 || summary.Updated != 2 || summary.Unchanged != 3 {
		t.Fatalf("story-only updates = %+v, %v", summary, err)
	}
	check(key, "1", cart.ID, "10", "Cart")
	if card := check(key, "4", checkout.ID, "20", "Checkout"); card.ID != unassigned.ID {
		t.Fatal("backfill replaced the card")
	}
}

func TestInboundChatAttributionAndMeegleBackfill(t *testing.T) {
	for _, tc := range []struct {
		chat, project, story, name string
		direct                     bool
	}{
		{"cart-only", "cart", "10", "Cart", false},
		{"shared", "", "", "", false},
		{"unbound", "", "", "", false},
		{"direct", "", "", "", true},
	} {
		t.Run(tc.chat, func(t *testing.T) {
			engine, cfg := storyEngine(t, classifyFunc(func(_ context.Context, p config.BugProjectConfig, _ boundary.Report) boundary.Result {
				if p.ID != tc.project {
					t.Fatalf("unexpected inbound project = %+v", p)
				}
				return boundary.Result{Verdict: store.BoundaryNeedsHuman}
			}))
			ctx := t.Context()
			event := groupMessage("report", "@bot /bug Button is broken")
			event.ChatID = tc.chat
			if tc.direct {
				cfg.Projects = cfg.Projects[:1]
				event.ChatType = gateway.ChatDirect
			}
			if handled, err := engine.HandleInbound(ctx, event); !handled || err != nil {
				t.Fatalf("inbound = %t, %v", handled, err)
			}
			card := onlyCard(t, engine)
			if card.ProjectID != tc.project || card.MeegleStoryID != tc.story || card.MeegleStoryName != tc.name ||
				(tc.project == "" && card.WorkspaceRoot != "") {
				t.Fatalf("inbound attribution = %+v", card)
			}
			if tc.direct {
				return
			}
			// Migrated IM reports may already have a work item but no story fields.
			card.ProjectID, card.MeegleStoryID, card.MeegleStoryName = "", "", ""
			card.MeegleProjectKey, card.MeegleWorkItemID = cfg.Projects[0].MeegleProjectKey, "42"
			if err := engine.db.UpdateBugCard(ctx, card); err != nil {
				t.Fatal(err)
			}
			source := &syncSource{items: map[string][]meegle.Bug{card.MeegleProjectKey: {{ID: "42", Title: "Upstream title"}}}}
			summary, err := engine.SyncMeegle(ctx, SyncRequest{}, source)
			if err != nil || len(summary.Errors) != 0 {
				t.Fatalf("chat fallback = %+v, %v", summary, err)
			}
			if got := onlyCard(t, engine); got.ProjectID != tc.project || got.MeegleStoryID != tc.story || got.MeegleStoryName != tc.name {
				t.Fatalf("migrated report = %+v", got)
			}
			// The upstream story takes precedence over a different chat binding.
			source.items[card.MeegleProjectKey][0].LinkedStoryID = "20"
			source.items[card.MeegleProjectKey][0].LinkedStoryName = "Payment"
			summary, err = engine.SyncMeegle(ctx, SyncRequest{}, source)
			if err != nil || len(summary.Errors) != 0 || summary.Updated != 1 || summary.Created != 0 {
				t.Fatalf("sync = %+v, %v", summary, err)
			}
			got := onlyCard(t, engine)
			if got.ProjectID != "checkout" || got.MeegleStoryID != "20" || got.MeegleStoryName != "Payment" ||
				got.SourceType != store.SourceLarkIM || got.Title != card.Title || got.ColumnStatus != card.ColumnStatus {
				t.Fatalf("linked IM report = %+v", got)
			}
		})
	}
}

func TestSyncPrefersLinkedRowOverIncompleteDuplicate(t *testing.T) {
	engine, cfg := storyEngine(t, classifyFunc(func(_ context.Context, p config.BugProjectConfig, _ boundary.Report) boundary.Result {
		if p.ID != "checkout" {
			t.Fatalf("triaged an incomplete row with project %q", p.ID)
		}
		return frontendFinding()
	}))
	source := &syncSource{byStory: map[string][]meegle.Bug{
		"Cart":     {{ID: "1"}},
		"Checkout": {{ID: "1", LinkedStoryID: "20", LinkedStoryName: "Checkout"}},
	}}
	for i := range 2 {
		summary, err := engine.SyncMeegle(t.Context(), SyncRequest{}, source)
		if err != nil || len(summary.Errors) != 0 || summary.Created != 1-i || summary.Unchanged != i || summary.Updated != 0 {
			t.Fatalf("sync = %+v, %v", summary, err)
		}
		if card := onlyCard(t, engine); card.ProjectID != "checkout" || card.MeegleStoryID != "20" {
			t.Fatalf("incomplete row won: %+v", card)
		}
		slices.Reverse(cfg.Projects)
	}
}

func TestSyncRetriagesUnmappedCardsAfterStoryAttribution(t *testing.T) {
	ctx := t.Context()
	var branches []string
	engine, cfg := storyEngine(t, classifyFunc(func(_ context.Context, p config.BugProjectConfig, _ boundary.Report) boundary.Result {
		branches = append(branches, p.TargetBranch)
		if p.WorkspaceRoot == "" {
			return boundary.Result{Verdict: store.BoundaryNeedsHuman, Reason: "No frontend workspace is mapped to this report."}
		}
		return frontendFinding()
	}))
	cfg.AutoDispatchFix = false // Verify story attribution re-triage without starting a Solo fix.
	cart, checkout := cfg.Projects[0], cfg.Projects[1]
	cfg.Projects = cfg.Projects[:1]
	key := cart.MeegleProjectKey
	source := &syncSource{items: map[string][]meegle.Bug{key: {
		{ID: "1", Title: "Cart"},
		{ID: "2", Title: "Checkout", LinkedStoryID: checkout.MeegleStoryID},
	}}}
	checkSync := func(created, updated, unchanged int) {
		t.Helper()
		summary, err := engine.SyncMeegle(ctx, SyncRequest{}, source)
		if err != nil || len(summary.Errors) != 0 || summary.Created != created || summary.Updated != updated || summary.Unchanged != unchanged {
			t.Fatalf("sync = %+v, %v", summary, err)
		}
	}
	checkSync(2, 0, 0)
	checkSync(0, 0, 2) // Neither report has a mapped story yet.

	// A resolver can identify the story before it finds a local checkout.
	bound := checkout
	bound.WorkspaceRoot = ""
	engine.BindStory = func(_ context.Context, _ config.BugProjectConfig, item meegle.Bug) (config.BugProjectConfig, error) {
		if item.LinkedStoryID != checkout.MeegleStoryID {
			t.Fatalf("unexpected auto-bind for %+v", item)
		}
		cfg.Projects = []config.BugProjectConfig{cart, bound}
		return bound, nil
	}
	checkSync(0, 1, 1)
	if card, err := engine.db.GetBugCardByMeegleWorkItem(ctx, key, "2"); err != nil || card.ProjectID != checkout.ID ||
		card.WorkspaceRoot != "" || card.ColumnStatus != store.ColumnNeedsHuman {
		t.Fatalf("story without a workspace = %+v, %v", card, err)
	}

	source.items[key][0].LinkedStoryID = cart.MeegleStoryID
	bound = checkout
	checkSync(0, 2, 0)
	checkSync(0, 0, 2)
	if !slices.Equal(branches, []string{"", "", cart.TargetBranch, checkout.TargetBranch}) {
		t.Fatalf("triage branches = %q", branches)
	}
	for id, project := range map[string]config.BugProjectConfig{"1": cart, "2": checkout} {
		card, err := engine.db.GetBugCardByMeegleWorkItem(ctx, key, id)
		if err != nil || card.ProjectID != project.ID || card.MeegleStoryID != project.MeegleStoryID ||
			card.WorkspaceRoot != project.WorkspaceRoot || card.ColumnStatus != store.ColumnTriaging ||
			card.BoundaryVerdict != store.BoundaryFrontendLocal {
			t.Fatalf("re-triaged card %s = %+v, %v", id, card, err)
		}
	}
}

func TestSyncSkipsIneligibleStoryRetriage(t *testing.T) {
	ctx := t.Context()
	engine, cfg := storyEngine(t, classifyFunc(func(_ context.Context, _ config.BugProjectConfig, report boundary.Report) boundary.Result {
		t.Fatalf("unexpected triage of %q", report.Title)
		return boundary.Result{}
	}))
	cfg.Projects[1].RepoRole = config.RepoRoleBackend
	cart, backend := cfg.Projects[0], cfg.Projects[1]
	key := cart.MeegleProjectKey
	source := &syncSource{items: make(map[string][]meegle.Bug)}
	for _, card := range []store.BugCard{
		{ID: "mapped", ColumnStatus: store.ColumnNeedsHuman, WorkspaceRoot: cart.WorkspaceRoot},
		{ID: "moved", ColumnStatus: store.ColumnTriaging},
		{ID: "fixing", ColumnStatus: store.ColumnFixing},
		{ID: "syncing", ColumnStatus: store.ColumnNeedsHuman, ExternalSyncStatus: store.SyncInProgress},
		{ID: "resolved", ColumnStatus: store.ColumnResolved},
		{ID: "backend", ColumnStatus: store.ColumnNeedsHuman},
	} {
		card.SourceType, card.Title, card.BoundaryVerdict = store.SourceMeegle, card.ID, store.BoundaryNeedsHuman
		card.MeegleProjectKey, card.MeegleWorkItemID = key, card.ID
		if err := engine.db.CreateBugCard(ctx, card); err != nil {
			t.Fatal(err)
		}
		item := meegle.Bug{ID: card.ID, Title: card.ID, LinkedStoryID: cart.MeegleStoryID}
		switch card.ID {
		case "resolved":
			item.StatusKey = "CLOSED"
		case "backend":
			item.LinkedStoryID = backend.MeegleStoryID
		}
		source.items[key] = append(source.items[key], item)
	}
	summary, err := engine.SyncMeegle(ctx, SyncRequest{}, source)
	if err != nil || len(summary.Errors) != 0 || summary.Updated != len(source.items[key]) {
		t.Fatalf("story updates = %+v, %v", summary, err)
	}
}

func TestSyncArchiveScopeAndSnapshotAttribution(t *testing.T) {
	ctx := t.Context()
	engine, cfg := storyEngine(t, nil)
	cfg.Projects[0].Archived = true
	archived, active := cfg.Projects[0], cfg.Projects[1]
	key := active.MeegleProjectKey
	for _, card := range []store.BugCard{
		{ID: "listed", ProjectID: archived.ID, MeegleStoryID: archived.MeegleStoryID},
		{ID: "omitted", MeegleStoryID: archived.MeegleStoryID},
		{ID: "active", ProjectID: active.ID, MeegleStoryID: active.MeegleStoryID},
		{ID: "unknown", SourceChatID: "shared"},
	} {
		card.SourceType, card.ColumnStatus = store.SourceMeegle, store.ColumnPendingVerify
		card.MeegleProjectKey, card.MeegleWorkItemID = key, card.ID
		if err := engine.db.CreateBugCard(ctx, card); err != nil {
			t.Fatal(err)
		}
	}
	source := &snapshotSource{
		syncSource: syncSource{items: map[string][]meegle.Bug{key: {
			{ID: "listed", LinkedStoryID: "10", StatusKey: "CLOSED"},
			{ID: "new", LinkedStoryID: "10", Title: "Archived story"},
		}}},
		snapshots: map[string]meegle.BugSnapshot{
			"active":  {StatusKey: "OPEN", LinkedStoryID: "20"},
			"unknown": {StatusKey: "CLOSED", LinkedStoryID: "20", LinkedStoryName: "Updated name"},
			"omitted": {StatusKey: "CLOSED", LinkedStoryID: "10"},
		},
	}
	checkSync := func(id string, queries, created, updated int, reads ...string) {
		t.Helper()
		source.queries, source.reads = nil, nil
		summary, err := engine.SyncMeegle(ctx, SyncRequest{ProjectID: id}, source)
		if err != nil || len(summary.Errors) != 0 || summary.Projects != queries || len(source.queries) != queries ||
			summary.Created != created || summary.Updated != updated || len(source.reads) != len(reads) || len(source.searches) != 0 {
			t.Fatalf("sync %q = %+v, %v, source = %+v", id, summary, err, source)
		}
		for _, ref := range source.reads {
			if !slices.Contains(reads, ref.WorkItemID) {
				t.Fatalf("unexpected follow-up read = %+v", ref)
			}
		}
	}
	checkSync("", 1, 0, 2, "active", "unknown")
	if source.queries[0].StoryName != active.MeegleStoryName {
		t.Fatalf("queried archived mapping = %+v", source.queries)
	}
	got, err := engine.db.GetBugCard(ctx, "unknown")
	if err != nil || got.ProjectID != active.ID || got.MeegleStoryName != "Updated name" || got.ColumnStatus != store.ColumnResolved {
		t.Fatalf("snapshot backfill = %+v, %v", got, err)
	}
	cfg.Projects[1].Archived = true
	checkSync("", 0, 0, 0)
	// Explicitly targeting the archived mapping does not restore it or
	// reconcile another story in the same space.
	cfg.Projects[0].WorkspaceRoot = ""
	checkSync(archived.ID, 1, 1, 2, "omitted")
	if source.queries[0].StoryName != archived.MeegleStoryName || !cfg.Projects[0].Archived {
		t.Fatalf("explicit archived sync = %+v", source.queries)
	}
	cfg.Projects[0].Archived = false
	checkSync("", 1, 0, 0)
}
