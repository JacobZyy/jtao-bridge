package bug

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/jtaocli"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type classifyFunc func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result

func (f classifyFunc) Classify(ctx context.Context, project config.BugProjectConfig, report boundary.Report) boundary.Result {
	return f(ctx, project, report)
}

type workStub struct {
	create func(context.Context, jtaocli.CreateRequest) (jtaocli.WorkItem, error)
	run    func(context.Context, string, string, jtaocli.SoloOptions) (jtaocli.SoloResult, error)
	status func(context.Context, string, string) (jtaocli.WorkStatus, error)
}

func (stub workStub) Create(ctx context.Context, req jtaocli.CreateRequest) (jtaocli.WorkItem, error) {
	if stub.create == nil {
		panic("unexpected work create")
	}
	return stub.create(ctx, req)
}

func (stub workStub) RunSolo(ctx context.Context, workspace, id string, opts jtaocli.SoloOptions) (jtaocli.SoloResult, error) {
	if stub.run == nil {
		panic("unexpected solo run")
	}
	return stub.run(ctx, workspace, id, opts)
}

func (stub workStub) Status(ctx context.Context, workspace, id string) (jtaocli.WorkStatus, error) {
	if stub.status == nil {
		panic("unexpected work status")
	}
	return stub.status(ctx, workspace, id)
}

func engineFixture(t *testing.T, autoDispatch bool, classifier BoundaryClassifier, work WorkItems) (*Engine, config.Config) {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Default()
	cfg.BotEnabled = true
	cfg.OwnerOpenID = "ou_owner"
	cfg.AllowedChatIDs = []string{"oc_web"}
	cfg.GroupChatMuted = new(bool)
	cfg.AutoDispatchFix = autoDispatch
	cfg.Projects = []config.BugProjectConfig{{
		ID: "web", Name: "Web", Enabled: true, MeegleProjectKey: "web_project", MeegleBugType: "issue",
		FeishuChatIDs: []string{"oc_web"}, RepoRole: config.RepoRoleFrontend, WorkspaceRoot: t.TempDir(),
		OwnedPaths: []string{"src/"}, APIClientPaths: []string{"src/api/"},
		DeliveryMode: config.DeliveryModeLocalOnly, MeegleResolveFieldKey: "field_resolution",
	}}
	if work == nil {
		work = workStub{}
	}
	return New(t.Context(), db, func() config.Config { return cfg }, classifier, work), cfg
}

func frontendFinding() boundary.Result {
	return boundary.Result{
		Verdict: store.BoundaryFrontendLocal, Reason: "The selection handler clears the chosen item.", Summary: "Restore the selected item.",
		EvidenceRefs: []string{"file:src/Selector.tsx:47"}, DecisionQuestions: []string{},
	}
}

func groupMessage(id, text string) gateway.InboundEvent {
	return gateway.InboundEvent{
		Channel: gateway.ChannelLarkIM, ChatType: gateway.ChatGroup, ChatID: "oc_web", MessageID: id,
		SenderOpenID: "ou_reporter", MentionOpenIDs: []string{"ou_owner"}, MessageType: "text", Content: text,
	}
}

func TestGatewaySpecialistIgnoresChatterAndDeduplicatesBugs(t *testing.T) {
	calls := 0
	engine, cfg := engineFixture(t, false, classifyFunc(func(_ context.Context, project config.BugProjectConfig, report boundary.Report) boundary.Result {
		calls++
		if project.ID != "web" || report.Title != "Checkout button is broken" || !strings.Contains(report.Description, "Step 1") {
			t.Fatalf("unexpected triage: %+v / %+v", project, report)
		}
		return frontendFinding()
	}), nil)
	ingress := gateway.New(cfg, engine.db, engine.HandleInbound)
	for _, event := range []gateway.InboundEvent{
		groupMessage("om_hello", "@Owner Thanks for the update"),
		groupMessage("om_question", "@Owner Please explain HTTP 502"),
		groupMessage("om_command", "@Owner /bind Checkout button is broken"),
		groupMessage("om_bug", "@Owner Checkout button is broken\nStep 1: open a cart"),
		groupMessage("om_bug", "@Owner Checkout button is broken\nStep 1: open a cart"),
	} {
		if err := ingress.HandleInbound(t.Context(), event); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("triage calls = %d", calls)
	}
	for id, want := range map[string]string{"om_hello": "ignored", "om_question": "ignored", "om_command": "ignored", "om_bug": "handled"} {
		event, err := engine.db.GetBotEvent(t.Context(), gateway.ChannelLarkIM, id)
		if err != nil || event.Status != want {
			t.Fatalf("event %s: %+v (%v), want %s", id, event, err, want)
		}
	}
	card := onlyCard(t, engine)
	if card.ColumnStatus != store.ColumnTriaging || card.BoundaryVerdict != store.BoundaryFrontendLocal ||
		card.SourceMessageID != "om_bug" || card.Reporter != "ou_reporter" || card.WorkspaceRoot != cfg.Projects[0].WorkspaceRoot {
		t.Fatalf("created card: %+v", card)
	}
}

func TestEngineDropsMutedGroupReports(t *testing.T) {
	engine, cfg := engineFixture(t, false, classifyFunc(func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result {
		return frontendFinding()
	}), nil)
	cfg.GroupChatMuted = nil
	engine.currentConfig = func() config.Config { return cfg }
	event := groupMessage("group", "Checkout button is broken")
	if handled, err := engine.HandleInbound(t.Context(), event); handled || err != nil {
		t.Fatalf("muted group = %t, %v", handled, err)
	}
	event.ChatType, event.SenderOpenID, event.MessageID = gateway.ChatDirect, cfg.OwnerOpenID, "direct"
	if handled, err := engine.HandleInbound(t.Context(), event); !handled || err != nil {
		t.Fatalf("owner direct message = %t, %v", handled, err)
	}
	if card := onlyCard(t, engine); card.SourceMessageID != "direct" {
		t.Fatalf("unexpected card = %+v", card)
	}
}

func TestInboundReports(t *testing.T) {
	cases := []struct{ messageType, content, title string }{
		{"text", "@_user_1 /bug The thumbnail vanishes", "The thumbnail vanishes"},
		{"text", `{"text":"提交按钮没有反应"}`, "提交按钮没有反应"},
		{"post", `{"zh_cn":{"title":"下单故障","content":[[{"tag":"text","text":"HTTP 502"},{"tag":"img","image_key":"img_1"}]]}}`, "下单故障"},
		{"post", `{"title":"Deploy update","content":[[{"tag":"text","text":"All done, thanks"}]]}`, ""},
		{"image", `{"image_key":"img_1"}`, ""},
		{"text", "@Owner Please send the report", ""},
		{"text", "What is an uncaught TypeError?", ""},
		{"text", "I'm stuck in traffic", ""},
		{"text", "问题：今天午饭去哪儿", ""},
		{"text", "bug:", ""},
	}
	for _, tc := range cases {
		t.Run(tc.content, func(t *testing.T) {
			event := groupMessage("message", tc.content)
			event.MessageType = tc.messageType
			report, ok := inboundReport(event)
			if ok != (tc.title != "") || report.Title != tc.title {
				t.Fatalf("report = %+v, %t", report, ok)
			}
		})
	}
}

func TestTriageRoutesBackendAndUncertaintyWithoutDispatch(t *testing.T) {
	cases := []struct {
		result boundary.Result
		column store.ColumnStatus
	}{
		{boundary.Result{
			Verdict: store.BoundaryOutOfScopeBackend, Reason: "API request is compliant", Summary: "HTTP 502 from the items service",
			EvidenceRefs: []string{"file:src/api/items.ts:19"}, HandoffDraft: "Compare the failing upstream response.",
		}, store.ColumnOutOfScope},
		{boundary.Result{
			Verdict: store.BoundaryNeedsHuman, Reason: "Contract is ambiguous", Summary: "Need the schema",
			DecisionQuestions: []string{"Which schema applies to the failing request?"},
		}, store.ColumnNeedsHuman},
	}
	for _, tc := range cases {
		t.Run(string(tc.column), func(t *testing.T) {
			engine, _ := engineFixture(t, true, classifyFunc(func(_ context.Context, _ config.BugProjectConfig, report boundary.Report) boundary.Result {
				if report.ExtraContext != "" && report.ExtraContext != "Fresh trace" {
					t.Fatalf("extra context = %q", report.ExtraContext)
				}
				return tc.result
			}), nil)
			if handled, err := engine.HandleInbound(t.Context(), groupMessage("om_bug", "Bug: checkout returns HTTP 502")); !handled || err != nil {
				t.Fatalf("handle inbound = %t, %v", handled, err)
			}
			card := onlyCard(t, engine)
			card, err := engine.Triage(t.Context(), TriageRequest{BugID: card.ID, ExtraContext: "Fresh trace"})
			if err != nil || card.ColumnStatus != tc.column || card.BoundaryVerdict != tc.result.Verdict ||
				card.HandoffDraft != tc.result.HandoffDraft || !slices.Equal(card.DecisionQuestions, tc.result.DecisionQuestions) {
				t.Fatalf("triage = %+v (%v)", card, err)
			}
			if _, err := engine.DispatchFix(t.Context(), DispatchRequest{BugID: card.ID}); !errors.Is(err, ErrUnsafeDispatch) {
				t.Fatalf("unsafe dispatch = %v", err)
			}
		})
	}
}

func TestTriagePersistsOnlyMappedReposAndReplacesStaleMatches(t *testing.T) {
	result := boundary.Result{
		Verdict: store.BoundaryOutOfScopeBackend, Reason: "Valid request", Summary: "Unexpected data",
		EvidenceRefs: []string{"file:client.ts:1"}, HandoffDraft: "Inspect the returned data",
	}
	engine, cfg := engineFixture(t, true, classifyFunc(func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result {
		return result
	}), nil)
	ui := boundary.CanonicalWorkspace(t.TempDir())
	api := boundary.CanonicalWorkspace(t.TempDir())
	cfg.Projects[0].BoundRepos = []config.BoundRepo{
		{Name: "detail", WorkspaceRoot: ui, Branch: "feature/ui", RepoRole: config.RepoRoleFullstack},
		{Name: "data", WorkspaceRoot: api, Branch: "stable", RepoRole: config.RepoRoleBackend},
	}
	result.TargetWorkspaceRoot = ui
	result.MatchedRepos = []store.BugMatchedRepo{
		{Name: "invented", WorkspaceRoot: api, Branch: "wrong", RepoRole: config.RepoRoleFrontend, Reason: "Response schema"},
		{WorkspaceRoot: ui, Reason: "Sends the request"},
		{WorkspaceRoot: t.TempDir(), Reason: "Unbound"},
	}
	card := addCard(t, engine, cfg, store.ColumnTriaging)
	triage := func() store.BugCard {
		t.Helper()
		got, err := engine.Triage(t.Context(), TriageRequest{BugID: card.ID})
		if err != nil {
			t.Fatal(err)
		}
		stored := onlyCard(t, engine)
		if got.WorkspaceRoot != stored.WorkspaceRoot || !slices.Equal(got.MatchedRepos, stored.MatchedRepos) {
			t.Fatalf("triage result differs from persisted card: %+v, %+v", got, stored)
		}
		return stored
	}
	want := []store.BugMatchedRepo{
		{Name: "detail", WorkspaceRoot: ui, Branch: "feature/ui", RepoRole: config.RepoRoleFullstack, Reason: "Sends the request"},
		{Name: "data", WorkspaceRoot: api, Branch: "stable", RepoRole: config.RepoRoleBackend, Reason: "Response schema"},
	}
	if got := triage(); got.ColumnStatus != store.ColumnOutOfScope || got.WorkspaceRoot != ui || !slices.Equal(got.MatchedRepos, want) {
		t.Fatalf("stored handoff: %+v", got)
	}
	result = boundary.Result{Verdict: store.BoundaryNeedsHuman, DecisionQuestions: []string{"Which screen?"}}
	if got := triage(); got.ColumnStatus != store.ColumnNeedsHuman || got.MatchedRepos == nil || len(got.MatchedRepos) != 0 {
		t.Fatalf("stale matches survived re-triage: %+v", got)
	}
}

func TestMeegleTriageDownloadsImagesAndPersistsMatchedRepo(t *testing.T) {
	const description = `Open the panel
![before](https://img.test/before.jpg)
<img src="https://img.test/fail.png">
![after](https://img.test/after.png?sig=secret)
![duplicate](https://img.test/before.jpg)
![detail](https://img.test/detail.webp)
![overflow](https://img.test/extra.png)`
	cache := t.TempDir()
	mobile, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := mobile
	var reports []boundary.Report
	engine, cfg := engineFixture(t, false, classifyFunc(func(_ context.Context, project config.BugProjectConfig, report boundary.Report) boundary.Result {
		if project.ID != "web" || len(project.BoundRepos) != 1 || project.BoundRepos[0].WorkspaceRoot != mobile {
			t.Fatalf("lost project mapping: %+v", project)
		}
		reports = append(reports, report)
		result := frontendFinding()
		result.TargetWorkspaceRoot = target
		return result
	}), nil)
	project := &cfg.Projects[0]
	project.BoundRepos = []config.BoundRepo{{Name: "mobile", WorkspaceRoot: mobile, Branch: "preview"}}
	engine.CacheDir = cache
	var downloads []string
	engine.Downloader = downloadFunc(func(key, id, url, dest string) error {
		if key != project.MeegleProjectKey || id != "42" {
			t.Fatalf("attachment requested for %q/%q", key, id)
		}
		downloads = append(downloads, url)
		if strings.Contains(url, "fail.png") {
			return errors.New("attachment unavailable")
		}
		return os.WriteFile(dest, []byte("screenshot"), 0o600)
	})
	source := &syncSource{items: map[string][]meegle.Bug{project.MeegleProjectKey: {
		{ID: "42", Title: "[mobile] Panel broken", Description: description},
	}}}
	summary, err := engine.SyncMeegle(t.Context(), SyncRequest{}, source)
	if err != nil || summary.Created != 1 || len(reports) != 1 {
		t.Fatalf("initial sync = %+v, %v, reports = %d", summary, err, len(reports))
	}
	card := onlyCard(t, engine)
	wantMatch := store.BugMatchedRepo{Name: "mobile", WorkspaceRoot: mobile, Branch: "preview", RepoRole: project.RepoRole, Reason: frontendFinding().Reason}
	if card.WorkspaceRoot != mobile || card.Description != description || card.BoundaryVerdict != store.BoundaryFrontendLocal ||
		!slices.Equal(card.MatchedRepos, []store.BugMatchedRepo{wantMatch}) {
		t.Fatalf("stored card = %+v", card)
	}
	wantDownloads := []string{"https://img.test/before.jpg", "https://img.test/fail.png", "https://img.test/after.png?sig=secret", "https://img.test/detail.webp"}
	dir := filepath.Join(cache, "triage-images", card.ID)
	wantPaths := []string{filepath.Join(dir, "img-0.jpg"), filepath.Join(dir, "img-2.png"), filepath.Join(dir, "img-3.webp")}
	if !slices.Equal(downloads, wantDownloads) || !slices.Equal(reports[0].ImagePaths, wantPaths) ||
		reports[0].Description != "Open the panel" || reports[0].Title != card.Title {
		t.Fatalf("downloads = %q, report = %+v", downloads, reports[0])
	}
	for _, path := range wantPaths {
		if data, err := os.ReadFile(path); err != nil || string(data) != "screenshot" {
			t.Fatalf("cached attachment %q = %q, %v", path, data, err)
		}
	}

	card.ColumnStatus, card.VerifyGuide, card.ResolutionReasonDraft = store.ColumnPendingVerify, "Open the panel", "Fixed selection"
	if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
		t.Fatal(err)
	}
	downloads = nil
	got, err := engine.Triage(t.Context(), TriageRequest{BugID: card.ID, ExtraContext: "New steps"})
	if err != nil || got.WorkspaceRoot != mobile || got.ColumnStatus != card.ColumnStatus ||
		got.VerifyGuide != card.VerifyGuide || got.ResolutionReasonDraft != card.ResolutionReasonDraft ||
		len(reports) != 2 || reports[1].ExtraContext != "New steps" || !slices.Equal(reports[1].ImagePaths, wantPaths) ||
		!slices.Equal(downloads, []string{wantDownloads[1]}) {
		t.Fatalf("repeat triage = %+v, %v, reports = %+v, downloads = %q", got, err, reports, downloads)
	}
	target = project.WorkspaceRoot
	got, err = engine.Triage(t.Context(), TriageRequest{BugID: card.ID})
	if err != nil || got.WorkspaceRoot != target || got.ColumnStatus != store.ColumnTriaging ||
		len(got.MatchedRepos) != 1 || got.MatchedRepos[0].WorkspaceRoot != boundary.CanonicalWorkspace(target) ||
		got.VerifyGuide != "" || got.ResolutionReasonDraft != "" {
		t.Fatalf("verification state carried over to a different repo: %+v, %v", got, err)
	}
}

func TestTriageContinuesWithoutUsableImages(t *testing.T) {
	for _, tc := range []struct {
		name, item string
		configured bool
	}{
		{"unlinked", "", true}, {"no downloader", "42", false}, {"download failed", "42", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, cfg := engineFixture(t, false, classifyFunc(func(_ context.Context, _ config.BugProjectConfig, report boundary.Report) boundary.Result {
				if len(report.ImagePaths) != 0 || !strings.Contains(report.Description, "Open panel") {
					t.Fatalf("expected text-only report: %+v", report)
				}
				return frontendFinding()
			}), nil)
			card := addCard(t, engine, cfg, store.ColumnTriaging)
			card.MeegleWorkItemID = tc.item
			card.Description = "Open panel ![shot](https://img.test/image.png)"
			if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
				t.Fatal(err)
			}
			called := false
			engine.CacheDir = t.TempDir()
			if tc.configured {
				engine.Downloader = downloadFunc(func(_, _, _, _ string) error {
					called = true
					return errors.New("unavailable")
				})
			}
			got, err := engine.Triage(t.Context(), TriageRequest{BugID: card.ID})
			if err != nil || got.BoundaryVerdict != store.BoundaryFrontendLocal || called != (tc.configured && tc.item != "") {
				t.Fatalf("triage = %+v, %v, download attempted = %t", got, err, called)
			}
		})
	}
}

func TestAutoDispatchAndReconcileVerifiedWorkItem(t *testing.T) {
	started := make(chan error, 1)
	finish := make(chan struct{})
	state := "executing"
	var engine *Engine
	worker := workStub{
		create: func(_ context.Context, req jtaocli.CreateRequest) (jtaocli.WorkItem, error) {
			if !strings.Contains(req.Objective, "file:src/Selector.tsx:47") || !strings.Contains(req.Objective, "local_only") {
				t.Fatalf("fix objective did not carry evidence and delivery mode: %s", req.Objective)
			}
			return jtaocli.WorkItem{ID: req.ID, Title: req.Title, Status: "active"}, nil
		},
		run: func(ctx context.Context, workspace, id string, _ jtaocli.SoloOptions) (jtaocli.SoloResult, error) {
			cards, err := engine.db.ListBugCards(ctx)
			if err != nil || len(cards) != 1 || cards[0].ColumnStatus != store.ColumnFixing {
				started <- errors.New("Solo invoked before fixing card was persisted")
				return jtaocli.SoloResult{}, err
			}
			_, err = engine.db.GetBugWorkItemLink(ctx, cards[0].ID, workspace, id)
			started <- err
			select {
			case <-ctx.Done():
				return jtaocli.SoloResult{}, ctx.Err()
			case <-finish:
			}
			var result jtaocli.SoloResult
			result.Run.WorkItemID, result.Run.Status = id, jtaocli.WorkDone
			result.Run.Worktree.IntegratedBranch, result.Run.Worktree.IntegratedCommit = "main", "abc0123"
			return result, nil
		},
		status: func(_ context.Context, _, id string) (jtaocli.WorkStatus, error) {
			status := itemStatus(id, state, state == jtaocli.WorkDone)
			status.WorkItem.Nodes = []jtaocli.TaskNode{{Status: "done", Handoff: &jtaocli.Handoff{
				Summary: "Preserved the selected item after reopening the dialog.", NextSteps: []string{"Reopen the dialog using a saved selection."},
			}}}
			return status, nil
		},
	}
	engine, _ = engineFixture(t, true, classifyFunc(func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result {
		return frontendFinding()
	}), worker)
	if handled, err := engine.HandleInbound(t.Context(), groupMessage("om_bug", "The selector is broken")); !handled || err != nil {
		t.Fatalf("handle inbound = %t, %v", handled, err)
	}
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Solo did not start")
	}
	card := onlyCard(t, engine)
	if _, err := engine.DispatchFix(t.Context(), DispatchRequest{BugID: card.ID}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("duplicate dispatch = %v", err)
	}
	if changed, err := engine.ReconcileOnce(t.Context()); err != nil || !changed || onlyCard(t, engine).ColumnStatus != store.ColumnFixing {
		t.Fatalf("sync active link = %t, %v", changed, err)
	}
	state = jtaocli.WorkDone
	if _, err := engine.ReconcileOnce(t.Context()); err != nil || onlyCard(t, engine).ColumnStatus != store.ColumnFixing {
		t.Fatalf("card advanced during the local Solo run: %v", err)
	}
	close(finish)
	waitForSolo(t, engine, card.ID)
	if changed, err := engine.ReconcileOnce(t.Context()); err != nil || !changed {
		t.Fatalf("sync verified fix = %t, %v", changed, err)
	}
	card = onlyCard(t, engine)
	if card.ColumnStatus != store.ColumnPendingVerify || !strings.Contains(card.VerifyGuide, "abc0123 on main") ||
		!strings.Contains(card.VerifyGuide, "saved selection") || !strings.Contains(card.ResolutionReasonDraft, "Preserved the selected item") ||
		card.ExternalSyncStatus != store.SyncNotSynced || card.ResolutionReasonFinal != "" {
		t.Fatalf("verification card: %+v", card)
	}
	if changed, err := engine.ReconcileOnce(t.Context()); err != nil || changed {
		t.Fatalf("repeat reconciliation = %t, %v", changed, err)
	}
	triaged, err := engine.Triage(t.Context(), TriageRequest{BugID: card.ID})
	if err != nil || triaged.ColumnStatus != store.ColumnPendingVerify || triaged.VerifyGuide != card.VerifyGuide ||
		triaged.ResolutionReasonDraft != card.ResolutionReasonDraft {
		t.Fatalf("re-triaging a verified fix = %+v (%v)", triaged, err)
	}
}

func TestManualMoveSupportsEachOpenColumn(t *testing.T) {
	engine, cfg := engineFixture(t, false, nil, nil)
	card := addCard(t, engine, cfg, store.ColumnTriaging)
	for _, column := range []store.ColumnStatus{
		store.ColumnFixing, store.ColumnNeedsHuman, store.ColumnOutOfScope, store.ColumnPendingVerify, store.ColumnTriaging,
	} {
		got, err := engine.MoveBug(t.Context(), MoveRequest{BugID: card.ID, TargetColumn: column, Note: "Operator note"})
		if err != nil || got.ColumnStatus != column || got.BoundaryVerdict != card.BoundaryVerdict {
			t.Fatalf("move to %s: %+v (%v)", column, got, err)
		}
	}
	for _, column := range []store.ColumnStatus{store.ColumnResolved, "typo"} {
		if _, err := engine.MoveBug(t.Context(), MoveRequest{BugID: card.ID, TargetColumn: column}); !errors.Is(err, ErrInvalidTransition) {
			t.Fatalf("move to %s = %v", column, err)
		}
	}
	logs, err := engine.db.ListAuditLogs(t.Context())
	if err != nil || len(logs) != 5 || !strings.Contains(logs[0].Details, "Operator note") {
		t.Fatalf("move audit: %+v (%v)", logs, err)
	}
}

func onlyCard(t *testing.T, engine *Engine) store.BugCard {
	t.Helper()
	cards, err := engine.db.ListBugCards(t.Context())
	if err != nil || len(cards) != 1 {
		t.Fatalf("cards = %+v, %v", cards, err)
	}
	return cards[0]
}

func addCard(t *testing.T, engine *Engine, cfg config.Config, column store.ColumnStatus) store.BugCard {
	t.Helper()
	card := store.BugCard{
		ID: "bug_test", Title: "Selector is broken", Description: "Reopen the dialog after changing selection.",
		SourceType: store.SourceLarkIM, SourceChatID: "oc_web", SourceMessageID: "om_bug",
		MeegleProjectKey: cfg.Projects[0].MeegleProjectKey, WorkspaceRoot: cfg.Projects[0].WorkspaceRoot,
		BoundaryVerdict: store.BoundaryFrontendLocal, EvidenceRefs: []string{"file:src/Selector.tsx:47"}, ColumnStatus: column,
		ExternalSyncStatus: store.SyncNotSynced,
	}
	if err := engine.db.CreateBugCard(t.Context(), card); err != nil {
		t.Fatal(err)
	}
	return card
}

func itemStatus(id, state string, gate bool) jtaocli.WorkStatus {
	return jtaocli.WorkStatus{
		WorkItem: jtaocli.WorkItem{ID: id, Title: "Selector fix", Status: state},
		DoneGate: &jtaocli.DoneGate{OK: gate},
	}
}

func waitForSolo(t *testing.T, engine *Engine, id string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if _, running := engine.activeRuns.Load(id); !running {
			return
		}
		select {
		case <-deadline:
			t.Fatal("Solo worker did not finish")
		case <-ticker.C:
		}
	}
}

func TestRecordTriageResult(t *testing.T) {
	ctx := t.Context()
	e, _ := engineFixture(t, true, nil, nil)
	e.Meegle = meegle.New("", commandFunc(func(context.Context, string, ...string) ([]byte, []byte, error) {
		t.Fatal("unexpected Meegle call")
		return nil, nil, nil
	}))
	for _, tc := range []struct {
		id                   string
		verdict              store.BoundaryVerdict
		from, explicit, want store.ColumnStatus
	}{
		{"frontend", "in_scope_frontend", "triaging", "", "needs_human"},
		{"backend", "out_of_scope_backend", "triaging", "", "out_of_scope"},
		{"human", "needs_human", "triaging", "", "needs_human"},
		{"assist", "out_of_scope_backend", "triaging", "fixing", "triaging"},
		{"resolved", "needs_human", "resolved", "", "resolved"},
		{"reopen", "needs_human", "resolved", "triaging", "triaging"},
		{"local", "frontend_local", "triaging", "fixing", "fixing"},
	} {
		c := store.BugCard{ID: tc.id, SourceType: store.SourceMeegle, MeegleProjectKey: "web", MeegleWorkItemID: tc.id, ColumnStatus: tc.from, AssistOnly: tc.id == "assist", Title: "original"}
		if err := e.db.CreateBugCard(ctx, c); err != nil {
			t.Fatal(err)
		}
		req := RecordTriageResultRequest{BugID: c.ID, BoundaryVerdict: tc.verdict, ColumnStatus: tc.explicit, TriageSummary: "summary", BoundaryReason: "reason", HandoffDraft: "draft", EvidenceRefs: []string{"file:x"}, DecisionQuestions: []string{"why?"}, MatchedRepos: []store.BugMatchedRepo{{Name: "web", Branch: "dev"}}}
		got, err := e.RecordTriageResult(ctx, req)
		if err != nil || got.ColumnStatus != tc.want {
			t.Fatalf("%s: %+v %v", tc.id, got, err)
		}
		got, err = e.db.GetBugCard(ctx, c.ID)
		verdict := tc.verdict
		if verdict == "in_scope_frontend" {
			verdict = store.BoundaryFrontendLocal
		}
		if err != nil || got.AssistOnly != c.AssistOnly || got.Title != c.Title || got.ColumnStatus != tc.want || got.BoundaryVerdict != verdict || got.TriageSummary != "summary" || got.BoundaryReason != "reason" || got.HandoffDraft != "draft" || !slices.Equal(got.EvidenceRefs, req.EvidenceRefs) || !slices.Equal(got.DecisionQuestions, req.DecisionQuestions) || !slices.Equal(got.MatchedRepos, req.MatchedRepos) {
			t.Fatalf("stored %+v %v", got, err)
		}
	}
	for _, req := range []RecordTriageResultRequest{{BugID: "absent", BoundaryVerdict: "needs_human"}, {BugID: "frontend", BoundaryVerdict: "bad"}, {BugID: "frontend", BoundaryVerdict: "needs_human", ColumnStatus: "bad"}} {
		if _, err := e.RecordTriageResult(ctx, req); err == nil {
			t.Fatalf("accepted %+v", req)
		}
	}
	if got, err := e.db.GetBugCard(ctx, "frontend"); err != nil || got.TriageSummary != "summary" || got.BoundaryVerdict != store.BoundaryFrontendLocal {
		t.Fatalf("invalid write changed card %+v %v", got, err)
	}
}
