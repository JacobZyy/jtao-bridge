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
	"github.com/JacobZyy/jtao-bridge/internal/jtaocli"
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

type snapshotSource struct {
	syncSource
	me        meegle.UserInfo
	userErr   error
	userReads int
	reads     []meegle.WorkItemRef
	snapshots map[string]meegle.BugSnapshot
}

func (s *snapshotSource) CurrentUser(context.Context) (meegle.UserInfo, error) {
	s.userReads++
	return s.me, s.userErr
}

func (s *snapshotSource) GetBugSnapshot(ctx context.Context, projectKey, workItemID string) (meegle.BugSnapshot, error) {
	s.reads = append(s.reads, meegle.WorkItemRef{ProjectKey: projectKey, WorkItemID: workItemID})
	if _, ok := ctx.Deadline(); !ok {
		return meegle.BugSnapshot{}, errors.New("no snapshot deadline")
	}
	if snapshot, ok := s.snapshots[workItemID]; ok {
		return snapshot, nil
	}
	return meegle.BugSnapshot{}, errors.New("snapshot unavailable")
}

func TestSyncReassignedAndReturnedBug(t *testing.T) {
	triages := 0
	engine, cfg := engineFixture(t, false, classifyFunc(func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result {
		triages++
		return frontendFinding()
	}), nil)
	engine.currentConfig = func() config.Config { return cfg }
	ctx := t.Context()
	project := cfg.Projects[0]
	ref := meegle.WorkItemRef{ProjectKey: project.MeegleProjectKey, WorkItemID: "42"}
	req := SyncRequest{ProjectID: project.ID}
	if err := engine.db.CreateBugCard(ctx, store.BugCard{
		ID: "local", Title: "Cart", SourceType: store.SourceMeegle, ColumnStatus: store.ColumnPendingVerify,
		MeegleProjectKey: ref.ProjectKey, MeegleWorkItemID: ref.WorkItemID, BoundaryVerdict: store.BoundaryFrontendLocal,
	}); err != nil {
		t.Fatal(err)
	}
	me := meegle.UserInfo{UserKey: "owner", Email: "me@example.invalid"}
	source := &snapshotSource{me: me, snapshots: map[string]meegle.BugSnapshot{
		ref.WorkItemID: {
			StatusKey: "OPEN", RoleOperators: []meegle.UserInfo{me},
			CurrentStatusOperators: []meegle.UserInfo{{UserKey: "a", Name: "Alex"}, {UserKey: "b", Name: "Taylor"}},
		},
	}}
	sync := func(wantUpdated int) store.BugCard {
		t.Helper()
		summary, err := engine.SyncMeegle(ctx, req, source)
		if err != nil || len(summary.Errors) != 0 || summary.Created != 0 || summary.Updated != wantUpdated {
			t.Fatalf("sync = %+v, %v", summary, err)
		}
		return onlyCard(t, engine)
	}
	first := sync(1)
	if !first.AssistOnly || first.ColumnStatus == store.ColumnOutOfScope || first.BoundaryVerdict != store.BoundaryUnknown || !slices.Equal(first.CurrentOperatorNames, []string{"Alex", "Taylor"}) || triages != 0 {
		t.Fatalf("reassigned card = %+v, triages = %d", first, triages)
	}
	if got := sync(0); !reflect.DeepEqual(first, got) {
		t.Fatalf("repeated reassignment changed card = %+v", got)
	}
	// A query that returns everyone's work cannot establish a return to me.
	cfg.OnlyAssignedToMe = new(bool)
	source.items = map[string][]meegle.Bug{ref.ProjectKey: {{ID: ref.WorkItemID, Title: first.Title, StatusKey: "OPEN"}}}
	if got := sync(0); !reflect.DeepEqual(first, got) || triages != 0 {
		t.Fatalf("unfiltered query reopened card = %+v", got)
	}
	source.items[ref.ProjectKey][0].CurrentStatusOperators = []meegle.UserInfo{{UserKey: "a", Name: "Alex"}, me}
	got := sync(1)
	if got.AssistOnly || got.ID != first.ID || got.ColumnStatus != store.ColumnTriaging || got.BoundaryVerdict != store.BoundaryFrontendLocal ||
		got.BoundaryReason != frontendFinding().Reason || got.ExternalSyncStatus != store.SyncNotSynced || triages != 1 {
		t.Fatalf("returned card = %+v, triages = %d", got, triages)
	}
	if repeated := sync(0); !reflect.DeepEqual(got, repeated) || triages != 1 || source.userReads != 4 ||
		!slices.Equal(source.reads, []meegle.WorkItemRef{ref, ref}) {
		t.Fatalf("repeat sync = %+v, triages = %d, user reads = %d, snapshots = %+v", repeated, triages, source.userReads, source.reads)
	}
}

func TestSyncMissingSnapshots(t *testing.T) {
	engine, cfg := engineFixture(t, false, nil, nil)
	project := cfg.Projects[0]
	ctx := t.Context()
	for _, id := range []string{"by-key", "by-email", "role", "unnamed", "closed", "failed", "syncing"} {
		card := store.BugCard{ID: id, Title: id, SourceType: store.SourceMeegle, ColumnStatus: store.ColumnNeedsHuman,
			MeegleProjectKey: project.MeegleProjectKey, MeegleWorkItemID: id}
		if id == "syncing" {
			card.ExternalSyncStatus = store.SyncInProgress
		}
		if err := engine.db.CreateBugCard(ctx, card); err != nil {
			t.Fatal(err)
		}
	}
	source := &snapshotSource{
		me: meegle.UserInfo{UserKey: "me", Email: "me@example.invalid"},
		snapshots: map[string]meegle.BugSnapshot{
			"by-key":   {StatusKey: "OPEN", CurrentStatusOperators: []meegle.UserInfo{{UserKey: "other"}, {UserKey: "me"}}},
			"by-email": {StatusKey: "OPEN", RoleOperators: []meegle.UserInfo{{Email: "ME@example.invalid"}}},
			"role":     {StatusKey: "OPEN", RoleOperators: []meegle.UserInfo{{UserKey: "other", Name: "Sam"}}},
			"unnamed":  {StatusKey: "OPEN", CurrentStatusOperators: []meegle.UserInfo{{UserKey: "other"}}},
			"closed":   {StatusName: "已解决", CurrentStatusOperators: []meegle.UserInfo{{UserKey: "other"}}},
		},
	}
	summary, err := engine.SyncMeegle(ctx, SyncRequest{ProjectID: project.ID}, source)
	if err != nil || summary.Updated != 2 || len(summary.Errors) != 1 || !strings.Contains(summary.Errors[0].Error, "failed: snapshot unavailable") ||
		source.userReads != 1 || len(source.reads) != 6 {
		t.Fatalf("sync = %+v, %v, user reads = %d, snapshots = %+v", summary, err, source.userReads, source.reads)
	}
	cards, err := engine.db.ListBugCards(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, card := range cards {
		want, reason := store.ColumnNeedsHuman, ""
		switch card.ID {
		case "closed":
			want = store.ColumnResolved
		case "unnamed":
			want = store.ColumnTriaging
			if !card.AssistOnly {
				t.Errorf("expected assistance: %+v", card)
			}
		}
		if card.ColumnStatus != want || card.BoundaryReason != reason {
			t.Errorf("unexpected reconciliation = %+v", card)
		}
	}
}

func TestSyncIdentityFailureStillResolvesTerminalCards(t *testing.T) {
	engine, cfg := engineFixture(t, false, nil, nil)
	project := cfg.Projects[0]
	ctx := t.Context()
	for _, id := range []string{"open", "closed"} {
		if err := engine.db.CreateBugCard(ctx, store.BugCard{
			ID: id, SourceType: store.SourceMeegle, MeegleProjectKey: project.MeegleProjectKey, MeegleWorkItemID: id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	source := &snapshotSource{userErr: errors.New("identity unavailable"), snapshots: map[string]meegle.BugSnapshot{
		"open":   {StatusKey: "OPEN", CurrentStatusOperators: []meegle.UserInfo{{UserKey: "other"}}},
		"closed": {StatusKey: "CLOSED"},
	}}
	summary, err := engine.SyncMeegle(ctx, SyncRequest{}, source)
	if err != nil || summary.Updated != 1 || len(summary.Errors) != 1 || !strings.Contains(summary.Errors[0].Error, "identity unavailable") ||
		source.userReads != 1 || len(source.reads) != 2 {
		t.Fatalf("sync = %+v, %v, source = %+v", summary, err, source)
	}
	for id, want := range map[string]store.ColumnStatus{"open": store.ColumnTriaging, "closed": store.ColumnResolved} {
		got, err := engine.db.GetBugCard(ctx, id)
		if err != nil || got.ColumnStatus != want {
			t.Errorf("%s = %+v, %v", id, got, err)
		}
	}
}

func TestSyncNeverDiscoversUnconfiguredSpaces(t *testing.T) {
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
	if err != nil || summary.Projects != 0 || summary.Created != 0 || len(source.searches) != 0 || len(source.queries) != 0 {
		t.Fatalf("sync = %+v, %v, searches = %q, queries = %+v", summary, err, source.searches, source.queries)
	}
	cfg.Projects = []config.BugProjectConfig{{ID: "disabled", MeegleProjectKey: "c"}}
	cfg.OnlyAssignedToMe = new(bool)
	source.queries = nil
	summary, err = engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || summary.Projects != 0 || len(source.searches) != 0 || len(source.queries) != 0 {
		t.Fatalf("disabled mappings = %+v, %v, queries = %+v", summary, err, source.queries)
	}
	cfg.Projects = append(cfg.Projects, config.BugProjectConfig{
		ID: "manual", Enabled: true, MeegleProjectKey: "a", MeegleStoryName: "Checkout", MeegleStoryFieldKey: "story",
	})
	source.queries = nil
	summary, err = engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || summary.Projects != 1 || len(source.searches) != 0 || len(source.queries) != 1 ||
		source.queries[0].StoryName != "Checkout" || source.queries[0].StoryFieldKey != "story" || !source.queries[0].OnlyAssignedToMe {
		t.Fatalf("configured sync = %+v, %v, queries = %+v", summary, err, source.queries)
	}
}

func TestSyncSkipsHistoricalBugsAndTriagesReopenedAndOpenCardsOnce(t *testing.T) {
	var classified []string
	engine, cfg := engineFixture(t, false, classifyFunc(func(_ context.Context, project config.BugProjectConfig, report boundary.Report) boundary.Result {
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
	if err != nil || len(summary.Errors) != 0 || summary.Projects != 2 || summary.Updated != 0 ||
		!slices.Equal(reads, []meegle.WorkItemRef{open}) {
		t.Fatalf("full sync = %+v, %v, reads = %+v", summary, err, reads)
	}
	got, err := engine.db.GetBugCard(t.Context(), "unmapped")
	if err != nil || got.ColumnStatus != store.ColumnNeedsHuman || got.ExternalSyncStatus != store.SyncNotSynced {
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

func TestSyncClearsResolvedSyncFailedWhenUpstreamTerminal(t *testing.T) {
	engine, cfg := engineFixture(t, false, nil, nil)
	project := cfg.Projects[0]
	for _, card := range []store.BugCard{
		{
			ID:                    "resolved-upstream",
			Title:                 "Already resolved in Meegle",
			SourceType:            store.SourceMeegle,
			ColumnStatus:          store.ColumnResolved,
			MeegleProjectKey:      project.MeegleProjectKey,
			MeegleWorkItemID:      "101",
			ExternalSyncStatus:    store.SyncFailed,
			ExternalSyncError:     "ErrFieldRequired",
			ResolutionReasonFinal: "Root cause fixed",
		},
		{
			ID:                    "still-open-upstream",
			Title:                 "Still open in Meegle",
			SourceType:            store.SourceMeegle,
			ColumnStatus:          store.ColumnResolved,
			MeegleProjectKey:      project.MeegleProjectKey,
			MeegleWorkItemID:      "102",
			ExternalSyncStatus:    store.SyncFailed,
			ExternalSyncError:     "ErrFieldRequired",
			ResolutionReasonFinal: "Pending retry",
		},
	} {
		if err := engine.db.CreateBugCard(t.Context(), card); err != nil {
			t.Fatal(err)
		}
	}
	source := &statusSource{status: func(_ context.Context, item meegle.WorkItemRef) (string, string, error) {
		if item.WorkItemID == "101" {
			return "RESOLVED", "已解决", nil
		}
		return "OPEN", "", nil
	}}
	summary, err := engine.SyncMeegle(t.Context(), SyncRequest{ProjectID: project.ID}, source)
	if err != nil || len(summary.Errors) != 0 || summary.Updated != 1 {
		t.Fatalf("sync = %+v, %v", summary, err)
	}
	cleared, err := engine.db.GetBugCard(t.Context(), "resolved-upstream")
	if err != nil || cleared.ColumnStatus != store.ColumnResolved || cleared.ExternalSyncStatus != store.SyncSynced ||
		cleared.ExternalSyncError != "" || cleared.ResolutionReasonFinal != "Root cause fixed" {
		t.Fatalf("cleared card = %+v, %v", cleared, err)
	}
	stillFailed, err := engine.db.GetBugCard(t.Context(), "still-open-upstream")
	if err != nil || stillFailed.ColumnStatus != store.ColumnResolved || stillFailed.ExternalSyncStatus != store.SyncFailed ||
		stillFailed.ExternalSyncError != "ErrFieldRequired" {
		t.Fatalf("still-open card = %+v, %v", stillFailed, err)
	}
}

func TestSyncAutoDispatchesFrontendFixWhenEnabled(t *testing.T) {
	var created []jtaocli.CreateRequest
	ran := make(chan jtaocli.SoloOptions, 2)
	engine, cfg := engineFixture(t, true, classifyFunc(func(_ context.Context, _ config.BugProjectConfig, report boundary.Report) boundary.Result {
		switch report.Title {
		case "Backend bug":
			return boundary.Result{Verdict: store.BoundaryOutOfScopeBackend, Reason: "Backend API bug"}
		case "Needs human":
			return boundary.Result{Verdict: store.BoundaryNeedsHuman, Reason: "Missing reproduction"}
		default:
			return frontendFinding()
		}
	}), workStub{
		create: func(_ context.Context, req jtaocli.CreateRequest) (jtaocli.WorkItem, error) {
			created = append(created, req)
			return jtaocli.WorkItem{ID: req.ID, Title: req.Title, Status: "active"}, nil
		},
		run: func(_ context.Context, _, _ string, opts jtaocli.SoloOptions) (jtaocli.SoloResult, error) {
			ran <- opts
			var res jtaocli.SoloResult
			res.Run.Status = "done"
			return res, nil
		},
	})
	project := cfg.Projects[0]
	source := &syncSource{items: map[string][]meegle.Bug{project.MeegleProjectKey: {
		{ID: "fe-1", Title: "Hide batch actions on All tab", StatusKey: "OPEN"},
		{ID: "be-1", Title: "Backend bug", StatusKey: "OPEN"},
		{ID: "nh-1", Title: "Needs human", StatusKey: "OPEN"},
	}}}
	summary, err := engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || len(summary.Errors) != 0 || summary.Created != 3 {
		t.Fatalf("sync = %+v, %v", summary, err)
	}
	engine.WaitForRuns()
	if len(created) != 1 || !sameWorkspace(created[0].Workspace, project.WorkspaceRoot) || created[0].Title != "Hide batch actions on All tab" {
		t.Fatalf("created work items = %+v", created)
	}
	select {
	case opts := <-ran:
		if opts.DeliveryMode != project.DeliveryMode {
			t.Fatalf("solo options = %+v", opts)
		}
	default:
		t.Fatal("expected Solo fix run")
	}
	feCard, err := engine.db.GetBugCardByMeegleWorkItem(t.Context(), project.MeegleProjectKey, "fe-1")
	if err != nil || feCard.ColumnStatus != store.ColumnFixing || feCard.BoundaryVerdict != store.BoundaryFrontendLocal {
		t.Fatalf("frontend card = %+v, %v", feCard, err)
	}
	links, err := engine.db.ListBugWorkItemLinks(t.Context(), feCard.ID)
	if err != nil || len(links) != 1 || links[0].WorkItemID != created[0].ID {
		t.Fatalf("links = %+v, %v", links, err)
	}
	summary, err = engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || len(summary.Errors) != 0 || summary.Unchanged != 3 || len(created) != 1 {
		t.Fatalf("repeat sync = %+v, %v, created = %d", summary, err, len(created))
	}
}

func TestT3ThreadSyncAndHeadlessFallback(t *testing.T) {
	ctx := t.Context()
	calls := 0
	e, cfg := engineFixture(t, true, classifyFunc(func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result {
		calls++
		return frontendFinding()
	}), nil)
	t.Setenv("JTAO_BRIDGE_TRIAGE_MODE", "t3_thread")
	cfg.Projects[0].MeegleStoryID = "23"
	e.currentConfig = func() config.Config { return cfg }
	key := cfg.Projects[0].MeegleProjectKey
	src := &snapshotSource{me: meegle.UserInfo{UserKey: "me"}}
	src.items = map[string][]meegle.Bug{key: {
		{ID: "1", Title: "Mine", StatusKey: "OPEN", LinkedStoryID: "23", CurrentStatusOperators: []meegle.UserInfo{src.me}},
		{ID: "2", Title: "Other", StatusKey: "OPEN", LinkedStoryID: "23", CurrentStatusOperators: []meegle.UserInfo{{UserKey: "other"}}},
	}}
	sync := func() {
		if s, err := e.SyncMeegle(ctx, SyncRequest{}, src); err != nil || len(s.Errors) != 0 {
			t.Fatalf("%+v %v", s, err)
		}
	}
	sync()
	sync()
	for _, id := range []string{"1", "2"} {
		c, err := e.db.GetBugCardByMeegleWorkItem(ctx, key, id)
		if err != nil || c.AssistOnly != (id == "2") || c.ColumnStatus != store.ColumnTriaging || c.BoundaryVerdict != store.BoundaryUnknown || calls != 0 {
			t.Fatalf("%+v %v calls=%d", c, err, calls)
		}
		if c.AssistOnly {
			if _, err := e.Triage(ctx, TriageRequest{BugID: c.ID, ForceHeadless: true}); !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("assist triage: %v", err)
			}
		}
	}
	cfg.AutoDispatchFix = false
	t.Setenv("JTAO_BRIDGE_TRIAGE_MODE", "codex_headless")
	sync()
	sync()
	if calls != 1 {
		t.Fatalf("expected one personal classification, got %d", calls)
	}
}

func TestSyncMissingWorkItem(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		resolved      bool
	}{
		{"deleted", "meegle workitem get: exit status 1: error=WorkItemNotFound,message=work item 42 was not found.,retriable=false", true},
		{"retryable", `{"code":"WorkItemNotFound","retryable":true}`, false},
		{"timeout", "context deadline exceeded", false},
		{"auth", "unauthorized, retriable=false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, cfg := engineFixture(t, false, nil, nil)
			project := cfg.Projects[0]
			for _, id := range []string{"42", "43"} {
				if err := engine.db.CreateBugCard(ctx, store.BugCard{
					ID: id, Title: id, SourceType: store.SourceMeegle, ColumnStatus: store.ColumnNeedsHuman,
					MeegleProjectKey: project.MeegleProjectKey, MeegleWorkItemID: id,
				}); err != nil {
					t.Fatal(err)
				}
			}
			reads := 0
			source := &statusSource{status: func(_ context.Context, item meegle.WorkItemRef) (string, string, error) {
				if item.WorkItemID == "43" {
					return "RESOLVED", "", nil
				}
				reads++
				return "", "", errors.New(tc.message)
			}}
			req := SyncRequest{ProjectID: project.ID}
			summary, err := engine.SyncMeegle(ctx, req, source)
			if err != nil {
				t.Fatal(err)
			}
			other, err := engine.db.GetBugCard(ctx, "43")
			if err != nil || other.ColumnStatus != store.ColumnResolved {
				t.Fatalf("other card = %+v, %v", other, err)
			}
			card, err := engine.db.GetBugCard(ctx, "42")
			if err != nil {
				t.Fatal(err)
			}
			if !tc.resolved {
				if card.ColumnStatus != store.ColumnNeedsHuman || summary.Updated != 1 ||
					len(summary.Errors) != 1 || !strings.Contains(summary.Errors[0].Error, tc.message) {
					t.Fatalf("card = %+v, sync = %+v", card, summary)
				}
				return
			}
			if card.ColumnStatus != store.ColumnResolved || card.ExternalSyncStatus != store.SyncSynced ||
				card.ResolutionReasonFinal != "飞书侧已删除或移走" || summary.Updated != 2 || len(summary.Errors) != 0 {
				t.Fatalf("card = %+v, sync = %+v", card, summary)
			}
			log, err := engine.db.LatestAuditLog(ctx, "resolve_meegle_work_item_not_found")
			if err != nil || log.BugID != card.ID || log.Details != card.ResolutionReasonFinal {
				t.Fatalf("audit = %+v, %v", log, err)
			}
			summary, err = engine.SyncMeegle(ctx, req, source)
			if err != nil || reads != 1 || summary.Updated != 0 || len(summary.Errors) != 0 {
				t.Fatalf("second sync = %+v, %v, reads = %d", summary, err, reads)
			}
		})
	}
}
