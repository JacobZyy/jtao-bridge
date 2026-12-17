package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/channel/larkcli"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/jtaocli"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type testRunner func(context.Context, string, ...string) ([]byte, []byte, error)

func (run testRunner) Run(ctx context.Context, binary string, args ...string) ([]byte, []byte, error) {
	return run(ctx, binary, args...)
}

func bridgeFixture(t *testing.T) *Bridge {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("JTAO_BRIDGE_CONFIG", filepath.Join(dir, "config.json"))
	t.Setenv("JTAO_BRIDGE_DB", filepath.Join(dir, "bridge.db"))
	t.Setenv("JTAO_BRIDGE_CREDENTIALS", filepath.Join(dir, "credentials.json"))
	t.Setenv("LARK_APP_ID", "")
	t.Setenv("LARK_APP_SECRET", "")
	cfg := config.Default()
	cfg.OwnerOpenID = "ou_owner"
	cfg.Projects = []config.BugProjectConfig{{
		ID: "web", Name: "Frontend", MeegleProjectKey: "frontend", WorkspaceRoot: dir, RepoRole: config.RepoRoleFrontend,
		OwnedPaths: []string{"src/"}, DeliveryMode: config.DeliveryModeLocalOnly, MeegleBugType: "issue", MeegleResolveFieldKey: "resolution_reason", Enabled: true,
	}}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	b, err := Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	})
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if args[0] == "auth" && args[1] == "status" {
			return []byte(`{"authenticated":true}`), nil, nil
		}
		return nil, nil, fmt.Errorf("unexpected Meegle command %v", args)
	}))
	b.engine.Meegle = b.meegle
	b.engine.Downloader = b.meegle
	return b
}

func TestOpenConfiguresTriageAttachments(t *testing.T) {
	data := t.TempDir()
	t.Setenv("JTAO_BRIDGE_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("JTAO_BRIDGE_DB", filepath.Join(data, "board.db"))
	b, err := Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if b.engine.Downloader != b.meegle || b.engine.CacheDir != filepath.Join(data, "cache") {
		t.Fatalf("downloader = %T, cache = %q", b.engine.Downloader, b.engine.CacheDir)
	}
}

func post(t *testing.T, b *Bridge, route, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	return request(t, b, http.MethodPost, route, body, want)
}

func request(t *testing.T, b *Bridge, method, route, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, route, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	b.Handler().ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s %s = %d, want %d. Body: %s", method, route, w.Code, want, w.Body)
	}
	return w
}

func responseAs[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("content type = %q", got)
	}
	var result T
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func addCard(t *testing.T, b *Bridge, card store.BugCard) {
	t.Helper()
	if card.SourceType == "" {
		card.SourceType = store.SourceManual
	}
	if card.Title == "" {
		card.Title = "Broken button layout"
	}
	if err := b.db.CreateBugCard(t.Context(), card); err != nil {
		t.Fatal(err)
	}
}

func TestHealthAndOverviewWireShape(t *testing.T) {
	b := bridgeFixture(t)
	health := responseAs[Health](t, request(t, b, "GET", "/api/health", "", http.StatusOK))
	if !health.OK || health.Version != "0.1.0" || health.Lark.Mode != config.ChannelModeLarkCLI || !health.Meegle.Authenticated {
		t.Fatalf("health = %+v", health)
	}
	w := request(t, b, "GET", "/api/bugs/overview", "", http.StatusOK)
	empty := responseAs[BugOverviewSnapshot](t, w)
	if !empty.Health.Meegle.Authenticated || empty.ResolveFieldsByProject != nil {
		t.Fatalf("expected last auth result and no field cache: %s", w.Body)
	}
	if empty.Counts != (BugCounts{}) || empty.Cards == nil || empty.GeneratedAt.IsZero() || len(empty.Projects) != 1 {
		t.Fatalf("empty overview = %+v", empty)
	}
	if empty.Projects[0].FeishuChatIDs == nil || empty.Projects[0].APIClientPaths == nil {
		t.Fatalf("project arrays must be present: %s", w.Body)
	}
	for _, column := range []store.ColumnStatus{
		store.ColumnTriaging, store.ColumnFixing, store.ColumnNeedsHuman, store.ColumnOutOfScope, store.ColumnPendingVerify, store.ColumnResolved,
	} {
		addCard(t, b, store.BugCard{ID: string(column), ColumnStatus: column})
	}
	link := store.BugWorkItemLink{BugID: "fixing", WorkspacePath: "/fixture", WorkItemID: "fix-1", Title: "Fix bug", State: "running"}
	if err := b.db.CreateBugWorkItemLink(t.Context(), link); err != nil {
		t.Fatal(err)
	}
	overview := responseAs[BugOverviewSnapshot](t, request(t, b, "GET", "/api/bugs/overview", "", http.StatusOK))
	if overview.Counts != (BugCounts{Total: 6, Triaging: 1, Fixing: 1, NeedsHuman: 1, OutOfScope: 1, PendingVerify: 1, Resolved: 1}) {
		t.Fatalf("counts = %+v", overview.Counts)
	}
	for _, card := range overview.Cards {
		if card.EvidenceRefs == nil || card.DecisionQuestions == nil || card.LinkedWorkItems == nil {
			t.Fatalf("card arrays were null: %+v", card)
		}
		if card.ID == "fixing" && (len(card.LinkedWorkItems) != 1 || card.LinkedWorkItems[0].WorkItemID != link.WorkItemID) {
			t.Fatalf("linked work items = %+v", card.LinkedWorkItems)
		}
	}
}

func TestSyncImportsAndRefreshesMeegleBugs(t *testing.T) {
	b := bridgeFixture(t)
	post(t, b, "/api/bugs/config", `{"projects":[{"id":"web","name":"Frontend","meegleProjectKey":"frontend",
		"meegleSimpleName":"product","meegleStoryId":"42","meegleStoryName":"Team's story","meegleStoryFieldKey":"story_field",
		"repoRole":"frontend","deliveryMode":"local_only","meegleBugType":"issue","enabled":true}]}`, http.StatusOK)
	firstPage := make([]map[string]any, 50)
	for i := range firstPage {
		firstPage[i] = map[string]any{"current_status_operator": []string{"me"}, "story_field": "42", "work_item_id": 9007199254740993 + int64(i), "name": "Button layout", "description": "Layout moves"}
	}
	lastPage := []map[string]any{{"current_status_operator": []string{"me"}, "story_field": "42", "work_item_id": 9007199254741043, "name": "Page layout"}}
	var queryCount int
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if args[0] == "auth" {
			return []byte(`{"authenticated":true}`), nil, nil
		}
		if args[0] == "user" {
			return []byte(`{"data":{"user_key":"me"}}`), nil, nil
		}
		if args[0] != "workitem" || args[1] != "query" {
			return nil, nil, fmt.Errorf("unexpected Meegle command %v", args)
		}
		queryCount++
		var req meegle.QueryRequest
		if err := json.Unmarshal([]byte(args[len(args)-1]), &req); err != nil {
			return nil, nil, err
		}
		if req.ProjectKey != "frontend" {
			return nil, nil, fmt.Errorf("project key = %q", req.ProjectKey)
		}
		if req.SessionID == "" {
			if !strings.Contains(req.MQL, "`frontend`.`issue` WHERE `story_field` = 'Team''s story' AND `archiving_date` IS NULL") {
				return nil, nil, fmt.Errorf("unexpected MQL %q", req.MQL)
			}
			rows, _ := json.Marshal(firstPage)
			return []byte(fmt.Sprintf(`{"data":{"session_id":"session-1","list":[{"count":51,"group_infos":[{"group_id":"1","rows":%s}]}]}}`, rows)), nil, nil
		}
		if req.MQL != "" || req.SessionID != "session-1" || !reflect.DeepEqual(req.GroupPagination, []meegle.GroupPage{{GroupID: "1", PageNum: 2}}) {
			return nil, nil, fmt.Errorf("wrong pagination request %+v", req)
		}
		rows, _ := json.Marshal(lastPage)
		return []byte(fmt.Sprintf(`{"data":{"list":null,"group_data":{"rows":%s}}}`, rows)), nil, nil
	}))
	post(t, b, "/api/bugs/sync", `{"projectId":"missing"}`, http.StatusNotFound)
	result := responseAs[SyncResult](t, post(t, b, "/api/bugs/sync", `{"projectId":"web"}`, http.StatusOK))
	if queryCount != 2 || result.Summary.Created != 51 || result.Snapshot.Counts.NeedsHuman != 51 || result.Snapshot.Health.Meegle.LastSyncAt == "" {
		t.Fatalf("sync summary = %+v, counts = %+v, health = %+v", result.Summary, result.Snapshot.Counts, result.Snapshot.Health)
	}
	card, err := b.db.GetBugCardByMeegleWorkItem(t.Context(), "frontend", "9007199254740993")
	if err != nil || card.SourceType != store.SourceMeegle || card.WorkspaceRoot != "" ||
		card.MeegleURL != "https://project.feishu.cn/product/issue/detail/9007199254740993" {
		t.Fatalf("imported card = %+v, err = %v", card, err)
	}
	card.ColumnStatus = store.ColumnPendingVerify
	card.VerifyGuide = "Check the button again."
	if err := b.db.UpdateBugCard(t.Context(), card); err != nil {
		t.Fatal(err)
	}
	firstPage[0]["name"] = "Updated button layout"
	result = responseAs[SyncResult](t, post(t, b, "/api/bugs/sync", "", http.StatusOK))
	if result.Summary.Created != 0 || result.Summary.Updated != 1 || result.Summary.Unchanged != 50 || result.Snapshot.Counts.PendingVerify != 1 {
		t.Fatalf("second sync = %+v, counts = %+v", result.Summary, result.Snapshot.Counts)
	}
	updated, err := b.db.GetBugCard(t.Context(), card.ID)
	if err != nil || updated.Title != "Updated button layout" || updated.VerifyGuide != card.VerifyGuide {
		t.Fatalf("refreshed card = %+v, err = %v", updated, err)
	}
}

type testClassifier func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result

func (classify testClassifier) Classify(ctx context.Context, project config.BugProjectConfig, report boundary.Report) boundary.Result {
	return classify(ctx, project, report)
}

type testWorkItems struct {
	create  jtaocli.CreateRequest
	started chan string
}

func (work *testWorkItems) Create(_ context.Context, req jtaocli.CreateRequest) (jtaocli.WorkItem, error) {
	work.create = req
	return jtaocli.WorkItem{ID: req.ID, Title: req.Title}, nil
}

func (work *testWorkItems) RunSolo(ctx context.Context, workspace, id string, _ jtaocli.SoloOptions) (jtaocli.SoloResult, error) {
	work.started <- id
	<-ctx.Done()
	return jtaocli.SoloResult{}, ctx.Err()
}

func (work *testWorkItems) Status(context.Context, string, string) (jtaocli.WorkStatus, error) {
	return jtaocli.WorkStatus{}, errors.New("unexpected status call")
}

func TestTriageDispatchAndMove(t *testing.T) {
	b := bridgeFixture(t)
	project := b.currentConfig().Projects[0]
	addCard(t, b, store.BugCard{ID: "bug1", WorkspaceRoot: project.WorkspaceRoot})
	work := &testWorkItems{started: make(chan string, 1)}
	b.engine = bug.New(b.ctx, b.db, b.currentConfig, testClassifier(func(_ context.Context, project config.BugProjectConfig, report boundary.Report) boundary.Result {
		if project.ID != "web" || report.ExtraContext != "Narrow viewport" {
			t.Errorf("triage did not receive inputs: %+v %+v", project, report)
		}
		return boundary.Result{Verdict: store.BoundaryFrontendLocal, EvidenceRefs: []string{"file:src/Button.tsx:12"}}
	}), work)
	post(t, b, "/api/bugs/dispatch-fix", `{"bugId":"bug1"}`, http.StatusBadRequest)
	post(t, b, "/api/bugs/move", `{"bugId":"bug1","targetColumn":"resolved"}`, http.StatusBadRequest)
	post(t, b, "/api/bugs/move", `{"bugId":"absent","targetColumn":"triaging"}`, http.StatusNotFound)
	post(t, b, "/api/bugs/move", `{"bugId":"bug1","targetColumn":"needs_human","note":"Review alignment"}`, http.StatusOK)
	card := responseAs[store.BugCardWithLinks](t, post(t, b, "/api/bugs/triage", `{"bugId":"bug1","extraContext":"Narrow viewport"}`, http.StatusOK))
	if card.ColumnStatus != store.ColumnTriaging || card.BoundaryVerdict != store.BoundaryFrontendLocal {
		t.Fatalf("triaged card = %+v", card)
	}
	card = responseAs[store.BugCardWithLinks](t, post(t, b, "/api/bugs/dispatch-fix", `{"bugId":"bug1","objectiveOverride":"Preserve the button size","deliveryMode":"local_only"}`, http.StatusOK))
	if card.ColumnStatus != store.ColumnFixing || len(card.LinkedWorkItems) != 1 || !strings.Contains(work.create.Objective, "Preserve the button size") {
		t.Fatalf("dispatched card = %+v, create = %+v", card, work.create)
	}
	select {
	case id := <-work.started:
		if id != card.LinkedWorkItems[0].WorkItemID {
			t.Fatalf("started %q, linked %+v", id, card.LinkedWorkItems)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Solo did not start")
	}
}

func TestResolveRequiresApprovalAndHonorsReplyFlag(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reply     bool
		failWrite bool
		calls     []string
	}{
		{name: "resolve without a reply", calls: []string{"workitem update", "workflow transition-state", "comment add"}},
		{name: "resolve and reply", reply: true, calls: []string{"workitem update", "workflow transition-state", "comment add", "im +messages-reply"}},
		{name: "record external failure", reply: true, failWrite: true, calls: []string{"workitem update"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bridgeFixture(t)
			addCard(t, b, store.BugCard{
				ID: "bug1", SourceType: store.SourceLarkIM, SourceMessageID: "om_42", MeegleProjectKey: "frontend", MeegleWorkItemID: "123",
				WorkspaceRoot: b.currentConfig().Projects[0].WorkspaceRoot, ColumnStatus: store.ColumnPendingVerify,
			})
			var calls []string
			runner := testRunner(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
				calls = append(calls, strings.Join(args[:2], " "))
				if binary == "lark-cli" {
					if args[5] != "om_42" {
						t.Errorf("Feishu reply arguments = %v", args)
					}
					return []byte(`{"ok":true}`), nil, nil
				}
				if tc.failWrite {
					return []byte(`{"error":{"message":"Meegle unavailable"}}`), nil, nil
				}
				params := args[len(args)-1]
				if !strings.Contains(params, `"work_item_id":"123"`) {
					t.Errorf("Meegle write target = %s", params)
				}
				return []byte(`{"data":{}}`), nil, nil
			})
			b.meegle = meegle.New("", runner)
			b.channel = func(config.ChannelMode) (gateway.ChannelAdapter, error) { return larkcli.New("", nil, runner), nil }
			post(t, b, "/api/bugs/resolve", `{"bugId":"bug1","resolutionReason":"Fixed and verified"}`, http.StatusBadRequest)
			post(t, b, "/api/bugs/resolve", `{"bugId":"bug1","resolutionReason":" ","replyInChat":false}`, http.StatusBadRequest)
			body := fmt.Sprintf(`{"bugId":"bug1","resolutionReason":"Fixed and verified","transitionId":"close","replyInChat":%t}`, tc.reply)
			card := responseAs[store.BugCardWithLinks](t, post(t, b, "/api/bugs/resolve", body, http.StatusOK))
			if card.ColumnStatus != store.ColumnResolved || card.ResolutionReasonFinal != "Fixed and verified" {
				t.Fatalf("resolved card = %+v", card)
			}
			if tc.failWrite {
				if card.ExternalSyncStatus != store.SyncFailed || !strings.Contains(card.ExternalSyncError, "Meegle unavailable") {
					t.Fatalf("failed resolution = %+v", card)
				}
			} else {
				if card.ExternalSyncStatus != store.SyncSynced || card.ExternalSyncError != "" {
					t.Fatalf("sync result = %+v", card)
				}
				post(t, b, "/api/bugs/resolve", body, http.StatusBadRequest)
			}
			if !reflect.DeepEqual(calls, tc.calls) {
				t.Fatalf("write calls = %v, want %v", calls, tc.calls)
			}
		})
	}
}

func TestResolveRetriesFailedFieldUpdateWithExplicitValues(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{
		ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42",
		ColumnStatus: store.ColumnPendingVerify, WorkspaceRoot: b.currentConfig().Projects[0].WorkspaceRoot,
	})
	var calls []string
	b.meegle = meegle.New("", testRunner(func(ctx context.Context, _ string, args ...string) ([]byte, []byte, error) {
		op := strings.Join(args[:2], " ")
		calls = append(calls, op)
		if op == "workitem update" {
			saved, err := b.db.GetBugCard(ctx, "bug")
			if err != nil || saved.ExternalSyncStatus != store.SyncInProgress || saved.ExternalSyncError != "" {
				t.Fatalf("update without sync claim: %+v, %v", saved, err)
			}
			if len(calls) == 1 {
				return nil, nil, errors.New("missing category")
			}
			assertWireJSON(t, []byte(args[len(args)-1]), `{
				"project_key":"frontend","work_item_id":"42","fields":[
					{"field_key":"category","field_value":"leaf-1"},
					{"field_key":"resolution_reason","field_value":"Edited notes"}
				]
			}`)
		}
		return []byte(`{"data":{}}`), nil, nil
	}))
	const path = "/api/bugs/resolve"
	const base = `{"bugId":"bug","resolutionReason":"Verified","transitionId":"finish","replyInChat":false`
	for _, invalid := range []string{
		`{"fieldKey":" ", "fieldValue":"notes"}`,
		`{"field_key":"category","field_value":"leaf"}`,
		`{"fieldKey":"category","fieldValue":42}`,
	} {
		post(t, b, path, base+`,"fields":[`+invalid+`]}`, http.StatusBadRequest)
	}
	first := responseAs[store.BugCardWithLinks](t, post(t, b, path, base+`}`, http.StatusOK))
	if first.ColumnStatus != store.ColumnResolved || first.ExternalSyncStatus != store.SyncFailed ||
		!strings.Contains(first.ExternalSyncError, "missing category") || !reflect.DeepEqual(calls, []string{"workitem update"}) {
		t.Fatalf("first attempt = %+v, calls = %v", first, calls)
	}
	retry := base + `,"fields":[{"fieldKey":"category","fieldValue":"leaf-1"},{"fieldKey":"resolution_reason","fieldValue":"Edited notes"}]}`
	card := responseAs[store.BugCardWithLinks](t, post(t, b, path, retry, http.StatusOK))
	if card.ColumnStatus != store.ColumnResolved || card.ExternalSyncStatus != store.SyncSynced ||
		card.ExternalSyncError != "" || card.ResolutionReasonFinal != "Verified" {
		t.Fatalf("retry = %+v", card)
	}
	post(t, b, path, retry, http.StatusBadRequest)
	if want := []string{"workitem update", "workitem update", "workflow transition-state", "comment add"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

func TestConcurrentResolutionClaimsAcrossBridgeInstances(t *testing.T) {
	first := bridgeFixture(t)
	second, err := Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := second.Close(); err != nil {
			t.Error(err)
		}
	})
	addCard(t, first, store.BugCard{
		ID: "bug1", MeegleProjectKey: "frontend", MeegleWorkItemID: "123",
		WorkspaceRoot: first.currentConfig().Projects[0].WorkspaceRoot, ColumnStatus: store.ColumnPendingVerify,
	})
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	var writes atomic.Int32
	client := meegle.New("", testRunner(func(ctx context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if args[1] == "list-state-transitions" {
			ready <- struct{}{}
			select {
			case <-release:
				return []byte(`{"data":[{"transition_id":"close","to_status_name":"Resolved"}]}`), nil, nil
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		writes.Add(1)
		return []byte(`{"data":{}}`), nil, nil
	}))
	first.meegle, second.meegle = client, client
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	responses := make(chan *httptest.ResponseRecorder, 2)
	for _, bridge := range []*Bridge{first, second} {
		go func() {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/bugs/resolve", strings.NewReader(`{"bugId":"bug1","resolutionReason":"Verified","replyInChat":false}`))
			bridge.Handler().ServeHTTP(w, req)
			responses <- w
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("both resolutions did not reach the transition lookup")
		}
	}
	close(release)
	statuses := map[int]int{}
	for range 2 {
		select {
		case w := <-responses:
			statuses[w.Code]++
		case <-ctx.Done():
			t.Fatal("both resolutions did not complete")
		}
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusBadRequest] != 1 || writes.Load() != 3 {
		t.Fatalf("statuses = %v, external writes = %d, want one resolution and three writes", statuses, writes.Load())
	}
}

type testListener struct {
	started chan struct{}
	stopped chan struct{}
	handler chan gateway.EventHandler
}

func (listener testListener) Listen(ctx context.Context, ready func(), handle gateway.EventHandler) error {
	ready()
	close(listener.started)
	if listener.handler != nil {
		listener.handler <- handle
	}
	<-ctx.Done()
	close(listener.stopped)
	return ctx.Err()
}

func TestGatewayAppliesConfigWithoutRestartingListener(t *testing.T) {
	b := bridgeFixture(t)
	b.serving = true
	listener := testListener{started: make(chan struct{}), stopped: make(chan struct{}), handler: make(chan gateway.EventHandler, 1)}
	var starts atomic.Int32
	b.channel = func(config.ChannelMode) (gateway.ChannelAdapter, error) {
		if starts.Add(1) != 1 {
			return nil, errors.New("unexpected listener restart")
		}
		return listener, nil
	}
	post(t, b, "/api/bugs/config", `{"channelMode":"sdk_ws","botEnabled":true,"groupChatMuted":false}`, http.StatusOK)
	var handle gateway.EventHandler
	select {
	case handle = <-listener.handler:
	case <-time.After(3 * time.Second):
		t.Fatal("listener did not start")
	}
	send := func(messageID string) {
		t.Helper()
		err := handle(t.Context(), gateway.InboundEvent{
			Channel: gateway.ChannelLarkIM, ChatType: gateway.ChatGroup, ChatID: "oc_bound", MessageID: messageID,
			SenderOpenID: "ou_owner", MentionOpenIDs: []string{"ou_bot"}, Content: "Hello",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	send("before")
	post(t, b, "/api/bugs/config", `{"projects":[{"id":"story","name":"Story","meegleProjectKey":"project",
		"feishuChatIds":["oc_bound"],"repoRole":"backend","deliveryMode":"local_only","enabled":true}]}`, http.StatusOK)
	send("bound")
	post(t, b, "/api/bugs/config", `{"projects":[]}`, http.StatusOK)
	send("unbound")
	post(t, b, "/api/bugs/config", `{"allowedChatIds":["oc_bound"]}`, http.StatusOK)
	send("explicit")
	post(t, b, "/api/bugs/config", `{"groupChatMuted":true}`, http.StatusOK)
	send("muted")

	select {
	case <-listener.stopped:
		t.Fatal("allowlist change stopped the listener")
	default:
	}
	events, err := b.db.ListBotEvents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, event := range events {
		got[event.MessageID] = event.Status
	}
	want := map[string]string{"bound": "ignored", "explicit": "ignored"}
	if starts.Load() != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("listener starts = %d, events = %v, want %v", starts.Load(), got, want)
	}
}

func (testListener) Reply(context.Context, *gateway.HumanApprovalToken, string, string) error {
	return errors.New("unexpected reply")
}

func TestMeeglePollingRespectsLiveIntervalAndDisable(t *testing.T) {
	b := bridgeFixture(t)
	var calls atomic.Int32
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if args[0] != "workitem" || args[1] != "query" {
			t.Errorf("unexpected poll command %q", args)
		}
		calls.Add(1)
		return []byte(`{"data":{"list":[]}}`), nil, nil
	}))
	type timer struct {
		delay time.Duration
		tick  chan time.Time
	}
	timers := make(chan timer)
	b.startPoller(func(delay time.Duration) <-chan time.Time {
		tick := make(chan time.Time)
		select {
		case timers <- timer{delay, tick}:
		case <-b.ctx.Done():
		}
		return tick
	})
	next := func(delay time.Duration, wantCalls int32) chan time.Time {
		t.Helper()
		select {
		case scheduled := <-timers:
			if scheduled.delay > delay || scheduled.delay < delay-time.Second || calls.Load() != wantCalls {
				t.Fatalf("delay = %s, queries = %d, want %s, %d", scheduled.delay, calls.Load(), delay, wantCalls)
			}
			return scheduled.tick
		case <-time.After(3 * time.Second):
			t.Fatal("poll was not scheduled")
			return nil
		}
	}
	close(next(20*time.Minute, 0))
	stale := next(20*time.Minute, 1)
	post(t, b, "/api/bugs/config", `{"meeglePollIntervalMinutes":0}`, http.StatusOK)
	close(stale)
	if _, err := b.syncMeegle(t.Context(), bug.SyncRequest{}); err != nil {
		t.Fatal(err)
	}
	post(t, b, "/api/bugs/config", `{"meeglePollIntervalMinutes":5}`, http.StatusOK)
	close(next(5*time.Minute, 2))
	next(5*time.Minute, 3)
}

func TestSyncConfigPatchPreservesExplicitZeroAndFalse(t *testing.T) {
	b := bridgeFixture(t)
	const route = "/api/bugs/config"
	post(t, b, route, `{"meeglePollIntervalMinutes":0,"onlyAssignedToMe":false,"groupChatMuted":false}`, http.StatusOK)
	post(t, b, route, `{"meeglePollIntervalMinutes":-1}`, http.StatusBadRequest)
	post(t, b, route, `{"meeglePollIntervalMinutes":1441}`, http.StatusBadRequest)
	post(t, b, route, `{"allowedChatIds":["oc_team"]}`, http.StatusOK)
	cfg := responseAs[config.Config](t, request(t, b, http.MethodGet, route, "", http.StatusOK))
	saved, err := config.Load()
	if err != nil || cfg.PollInterval() != 0 || cfg.SyncOnlyAssignedToMe() || cfg.IsGroupChatMuted() || !reflect.DeepEqual(cfg, wireConfig(saved)) {
		t.Fatalf("config = %+v, persisted = %+v, err = %v", cfg, saved, err)
	}
}

func TestConfigAndBotToggle(t *testing.T) {
	b := bridgeFixture(t)
	b.serving = true
	listener := testListener{started: make(chan struct{}), stopped: make(chan struct{})}
	b.channel = func(config.ChannelMode) (gateway.ChannelAdapter, error) { return listener, nil }
	post(t, b, "/api/bugs/config", `{"channelMode":"invalid"}`, http.StatusBadRequest)
	post(t, b, "/api/bugs/config", `{"allowedChatIds":["oc_allowed"],"channelMode":"sdk_ws"}`, http.StatusOK)
	post(t, b, "/api/bot/toggle", `{}`, http.StatusBadRequest)
	post(t, b, "/api/bot/toggle", `{"enabled":true}`, http.StatusOK)
	select {
	case <-listener.started:
	case <-time.After(3 * time.Second):
		t.Fatal("listener did not start")
	}
	health := responseAs[Health](t, request(t, b, "GET", "/api/health", "", http.StatusOK))
	if health.Lark.Mode != config.ChannelModeSDKWS || !health.Lark.Ready || !health.Lark.Connected {
		t.Fatalf("enabled listener health = %+v", health.Lark)
	}
	post(t, b, "/api/bot/toggle", `{"enabled":false}`, http.StatusOK)
	select {
	case <-listener.stopped:
	default:
		t.Fatal("listener did not stop")
	}
	health = responseAs[Health](t, request(t, b, "GET", "/api/health", "", http.StatusOK))
	if health.Lark.Ready || health.Lark.Connected {
		t.Fatalf("disabled listener health = %+v", health.Lark)
	}
	cfg := responseAs[config.Config](t, request(t, b, "GET", "/api/bugs/config", "", http.StatusOK))
	saved, err := config.Load()
	if err != nil || cfg.OwnerOpenID != "ou_owner" || cfg.BotEnabled || cfg.ChannelMode != config.ChannelModeSDKWS || len(cfg.Projects) != 1 || !reflect.DeepEqual(cfg, wireConfig(saved)) {
		t.Fatalf("config = %+v, persisted = %+v, err = %v", cfg, saved, err)
	}
}

func TestSDKChannelUsesStoredCredentials(t *testing.T) {
	b := bridgeFixture(t)
	t.Setenv("LARK_APP_ID", "")
	t.Setenv("LARK_APP_SECRET", "")
	t.Setenv("JTAO_BRIDGE_CREDENTIALS", filepath.Join(t.TempDir(), "credentials.json"))
	const secret = "fixture-app-secret"
	if err := config.SaveCredentials(config.Credentials{LarkAppID: "cli_stored", LarkAppSecret: secret}); err != nil {
		t.Fatal(err)
	}

	updated := post(t, b, "/api/bugs/config", `{"channelMode":"sdk_ws"}`, http.StatusOK)
	if _, err := b.channel(b.currentConfig().ChannelMode); err != nil {
		t.Fatalf("SDK channel could not use stored credentials: %v", err)
	}
	current := request(t, b, "GET", "/api/bugs/config", "", http.StatusOK)
	rejected := post(t, b, "/api/bugs/config", `{"larkAppSecret":"`+secret+`"}`, http.StatusBadRequest)
	for _, response := range []*httptest.ResponseRecorder{updated, current, rejected} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatal("config response exposed the app secret")
		}
	}
	data, err := os.ReadFile(os.Getenv("JTAO_BRIDGE_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "larkAppSecret") || strings.Contains(string(data), secret) {
		t.Fatal("bridge config persisted the app secret")
	}
}

func TestThreadTriageHTTP(t *testing.T) {
	t.Setenv("JTAO_BRIDGE_TRIAGE_MODE", "")
	b := bridgeFixture(t)
	post(t, b, "/api/bugs/config", `{"triageMode":"bad"}`, 400)
	cfg := responseAs[config.Config](t, post(t, b, "/api/bugs/config", `{"triageMode":"t3_thread","autoDispatchFix":true}`, 200))
	if cfg.TriageMode != "t3_thread" {
		t.Fatal(cfg.TriageMode)
	}
	for _, route := range []string{"/api/bugs/config", "/api/bugs/overview"} {
		got := responseAs[map[string]any](t, request(t, b, "GET", route, "", 200))
		if got["triageMode"] != "t3_thread" {
			t.Fatalf("%s: %v", route, got)
		}
	}
	addCard(t, b, store.BugCard{ID: "one", WorkspaceRoot: cfg.Projects[0].WorkspaceRoot, ColumnStatus: store.ColumnNeedsHuman, BoundaryVerdict: store.BoundaryNeedsHuman})
	calls := 0
	work := &testWorkItems{started: make(chan string, 1)}
	b.engine = bug.New(b.ctx, b.db, b.currentConfig, testClassifier(func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result {
		calls++
		return boundary.Result{Verdict: store.BoundaryFrontendLocal, EvidenceRefs: []string{"file:src/Button.tsx:12"}}
	}), work)
	update := func(route, body string) store.BugCardWithLinks {
		t.Helper()
		before := b.changes()
		card := responseAs[store.BugCardWithLinks](t, post(t, b, "/api/bugs/"+route, body, 200))
		select {
		case <-before:
		default:
			t.Fatal("missing SSE signal")
		}
		return card
	}
	got := update("triage", `{"bugId":"one"}`)
	if calls != 0 || got.ColumnStatus != "triaging" || got.BoundaryVerdict != "unknown" {
		t.Fatalf("%+v calls=%d", got, calls)
	}
	got = update("triage", `{"bugId":"one","forceHeadless":true}`)
	if calls != 1 || work.create.ID != "" || got.BoundaryVerdict != "frontend_local" || len(got.LinkedWorkItems) != 0 {
		t.Fatalf("%+v calls=%d", got, calls)
	}
	post(t, b, "/api/bugs/triage-result", `{"bugId":"one","boundaryVerdict":"bad"}`, 400)
	post(t, b, "/api/bugs/triage-result", `{"bugId":"missing","boundaryVerdict":"needs_human"}`, 404)
	got = update("triage-result", `{"bugId":"one","boundaryVerdict":"in_scope_frontend","triageSummary":"layout"}`)
	if got.ColumnStatus != "needs_human" || got.TriageSummary != "layout" || calls != 1 {
		t.Fatalf("%+v", got)
	}
}
