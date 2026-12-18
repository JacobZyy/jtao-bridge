package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/jtaocli"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func TestBugLinkRoutes(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "a"})
	addCard(t, b, store.BugCard{ID: "b"})
	wantColumn := store.ColumnTriaging
	change := func(route, body string) store.BugCardWithLinks {
		t.Helper()
		w := post(t, b, "/api/bugs/"+route, body, http.StatusOK)
		card := responseAs[store.BugCardWithLinks](t, w)
		if card.LinkedThreads == nil || card.LinkedWorkItems == nil || card.ColumnStatus != wantColumn {
			t.Fatalf("unexpected card from %s: %s", route, w.Body)
		}
		return card
	}

	const thread = `{"bugId":"a","environmentId":"dev","threadId":"t1","projectId":"web","title":"Investigate"}`
	first := change("threads/link", thread)
	if first.ID != "a" || len(first.LinkedThreads) != 1 || len(first.LinkedWorkItems) != 0 {
		t.Fatalf("first link = %+v", first)
	}
	link := first.LinkedThreads[0]
	if link.BugID != "a" || link.EnvironmentID != "dev" || link.ThreadID != "t1" || link.ProjectID != "web" ||
		link.Title != "Investigate" || link.CreatedAt.IsZero() || link.UpdatedAt != link.CreatedAt {
		t.Fatalf("thread = %+v", link)
	}
	if again := change("threads/link", thread); !reflect.DeepEqual(again, first) {
		t.Fatalf("duplicate link changed the card: %+v", again)
	}
	change("threads/link", `{"bugId":"a","environmentId":"dev","threadId":"t2"}`)
	change("threads/link", `{"bugId":"b","environmentId":"dev","threadId":"t1"}`)
	change("threads/link", `{"bugId":"a","environmentId":"dev","threadId":"t1","title":"Fix"}`)
	wantColumn = store.ColumnFixing
	const item = `{"bugId":"a","workspacePath":"/repo","workItemId":"wi1","title":"Layout","state":"running","branch":"fix","commitHash":"abc"}`
	change("workitems/link", item)
	change("workitems/link", item)
	change("workitems/link", `{"bugId":"a","workspacePath":"/repo","workItemId":"wi1","state":"done"}`)
	card := change("workitems/link", `{"bugId":"a","workspacePath":"/repo","workItemId":"wi2"}`)
	if len(card.LinkedThreads) != 2 || card.LinkedThreads[0].Title != "Fix" || card.LinkedThreads[0].ProjectID != "web" ||
		card.LinkedThreads[0].CreatedAt != link.CreatedAt || card.LinkedThreads[1].ThreadID != "t2" {
		t.Fatalf("threads after upsert = %+v", card.LinkedThreads)
	}
	wantItems := []store.BugWorkItemLink{
		{WorkspacePath: "/repo", WorkItemID: "wi1", Title: "Layout", State: "done", Branch: "fix", CommitHash: "abc"},
		{WorkspacePath: "/repo", WorkItemID: "wi2"},
	}
	if !reflect.DeepEqual(card.LinkedWorkItems, wantItems) {
		t.Fatalf("work items after upsert = %+v", card.LinkedWorkItems)
	}

	overview := responseAs[BugOverviewSnapshot](t, request(t, b, "GET", "/api/bugs/overview", "", http.StatusOK))
	if len(overview.Cards) != 2 || !reflect.DeepEqual(overview.Cards[0], card) ||
		len(overview.Cards[1].LinkedThreads) != 1 || overview.Cards[1].LinkedThreads[0].ThreadID != "t1" ||
		overview.Cards[1].LinkedWorkItems == nil || len(overview.Cards[1].LinkedWorkItems) != 0 {
		t.Fatalf("board = %+v", overview.Cards)
	}
	w := request(t, b, "GET", "/api/bugs/detail?bugId=a", "", http.StatusOK)
	if got := responseAs[BugDetailResponse](t, w); !got.OK || !reflect.DeepEqual(got.Card, card) {
		t.Fatalf("detail = %s", w.Body)
	}
	for _, key := range []string{"linkedWorkItems", "linkedThreads", "bugId", "environmentId", "threadId", "projectId", "createdAt", "updatedAt"} {
		if !strings.Contains(w.Body.String(), `"`+key+`":`) {
			t.Errorf("missing %s in %s", key, w.Body)
		}
	}
	change("threads/unlink", `{"bugId":"a","environmentId":"dev","threadId":"t1"}`)
	left := change("workitems/unlink", `{"bugId":"a","workspacePath":"/repo","workItemId":"wi1"}`)
	if !reflect.DeepEqual(left.LinkedThreads, card.LinkedThreads[1:]) || !reflect.DeepEqual(left.LinkedWorkItems, wantItems[1:]) {
		t.Fatalf("remaining links = %+v", left)
	}
	other := responseAs[BugDetailResponse](t, request(t, b, "GET", "/api/bugs/detail?bugId=b", "", http.StatusOK))
	if !reflect.DeepEqual(other.Card, overview.Cards[1]) {
		t.Fatalf("unlink affected another bug: %+v", other.Card)
	}
}

func TestBugLinkRequestErrors(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug"})
	changed := b.changes()
	for _, tc := range []struct{ resource, scope, target string }{
		{"threads", "environmentId", "threadId"},
		{"workitems", "workspacePath", "workItemId"},
	} {
		for _, action := range []string{"link", "unlink"} {
			path := "/api/bugs/" + tc.resource + "/" + action
			request(t, b, "GET", path, "", http.StatusMethodNotAllowed)
			post(t, b, path, `{}`, http.StatusBadRequest)
			for _, field := range []string{"bugId", tc.scope, tc.target} {
				req := map[string]string{"bugId": "bug", tc.scope: "local", tc.target: "id"}
				req[field] = " \t "
				body, err := json.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				post(t, b, path, string(body), http.StatusBadRequest)
			}
			body := `{"bugId":"missing","` + tc.scope + `":"local","` + tc.target + `":"id"}`
			post(t, b, path, body, http.StatusNotFound)
			if action == "unlink" {
				post(t, b, path, strings.Replace(body, "missing", "bug", 1), http.StatusNotFound)
			}
		}
	}
	select {
	case <-changed:
		t.Fatal("invalid requests triggered an SSE refresh")
	default:
	}
}

func TestBugLinkEvents(t *testing.T) {
	b := bridgeFixture(t)
	b.engine = bug.New(b.ctx, b.db, b.currentConfig, nil, &linkedWork{state: "running"})
	addCard(t, b, store.BugCard{ID: "bug"})
	listener := httptest.NewServer(b.Handler())
	defer listener.Close()
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(listener.URL + "/api/bugs/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	initial := readSnapshot(t, reader)
	if len(initial.Cards) != 1 || initial.Cards[0].LinkedThreads == nil || initial.Cards[0].LinkedWorkItems == nil {
		t.Fatalf("initial snapshot = %+v", initial)
	}
	const thread = `{"bugId":"bug","environmentId":"dev","threadId":"t1"}`
	const item = `{"bugId":"bug","workspacePath":"/repo","workItemId":"wi1"}`
	for _, tc := range []struct{ path, body string }{
		{"threads/link", thread}, {"workitems/link", item}, {"threads/unlink", thread}, {"workitems/unlink", item},
	} {
		changed := b.changes()
		card := responseAs[store.BugCardWithLinks](t, post(t, b, "/api/bugs/"+tc.path, tc.body, http.StatusOK))
		select {
		case <-changed:
		default:
			t.Fatalf("%s did not signal the event stream", tc.path)
		}
		if got := readSnapshot(t, reader); len(got.Cards) != 1 || !reflect.DeepEqual(got.Cards[0], card) {
			t.Fatalf("snapshot after %s = %+v", tc.path, got)
		}
	}
}

type linkedWork struct {
	testWorkItems
	state string
}

func (w *linkedWork) Status(_ context.Context, _, id string) (jtaocli.WorkStatus, error) {
	if w.state == "" {
		return jtaocli.WorkStatus{}, errors.New("offline")
	}
	return jtaocli.WorkStatus{WorkItem: jtaocli.WorkItem{ID: id, Status: w.state}, DoneGate: &jtaocli.DoneGate{OK: true}}, nil
}

type unavailableProgress struct {
	bug.MeegleProgress
	calls int
}

func (p *unavailableProgress) TransitionInProgress(context.Context, *gateway.HumanApprovalToken, meegle.WorkItemRef) (bool, error) {
	p.calls++
	return false, errors.New("offline")
}

func TestLinkWorkItemReconcilesSolo(t *testing.T) {
	ctx := t.Context()
	b := bridgeFixture(t)
	work := &linkedWork{state: "active"}
	b.engine = bug.New(b.ctx, b.db, b.currentConfig, nil, work)
	progress := &unavailableProgress{}
	b.engine.Meegle = progress
	addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42"})
	req := LinkWorkItemRequest{WorkItemLinkKey: WorkItemLinkKey{BugID: "bug", WorkspacePath: "/repo", WorkItemID: "wi"}}
	for range 2 {
		got, err := b.LinkWorkItem(ctx, req)
		if err != nil || got.ColumnStatus != store.ColumnFixing || len(got.LinkedWorkItems) != 1 || progress.calls != 1 {
			t.Fatalf("link = %+v, err = %v, sync calls = %d", got, err, progress.calls)
		}
	}
	work.state = jtaocli.WorkDone
	if changed, err := b.engine.ReconcileOnce(ctx); err != nil || !changed {
		t.Fatalf("reconcile = %v, %v", changed, err)
	}
	card, err := b.db.GetBugCard(ctx, "bug")
	if err != nil || card.ColumnStatus != store.ColumnPendingVerify || card.VerifyGuide == "" {
		t.Fatalf("reconciled card = %+v, %v", card, err)
	}
	addCard(t, b, store.BugCard{ID: "late"})
	req.BugID = "late"
	late, err := b.LinkWorkItem(ctx, req)
	if err != nil || late.ColumnStatus != store.ColumnTriaging || len(late.LinkedWorkItems) != 1 || late.LinkedWorkItems[0].State != jtaocli.WorkDone {
		t.Fatalf("late link = %+v, %v", late, err)
	}
}

func TestLinkWorkItemColumns(t *testing.T) {
	b := bridgeFixture(t)
	work := &linkedWork{}
	b.engine = bug.New(b.ctx, b.db, b.currentConfig, nil, work)
	for _, tc := range []struct {
		name       string
		from, want store.ColumnStatus
		state      string
	}{
		{"needs human", store.ColumnNeedsHuman, store.ColumnFixing, "running"},
		{"fixing", store.ColumnFixing, store.ColumnFixing, "active"},
		{"pending", store.ColumnPendingVerify, store.ColumnPendingVerify, "active"},
		{"resolved", store.ColumnResolved, store.ColumnResolved, "active"},
		{"assist", store.ColumnTriaging, store.ColumnTriaging, "active"},
		{"done", store.ColumnTriaging, store.ColumnTriaging, "done"},
		{"completed", store.ColumnNeedsHuman, store.ColumnNeedsHuman, "completed"},
		{"cancelled", store.ColumnTriaging, store.ColumnTriaging, "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assist := tc.name == "assist"
			addCard(t, b, store.BugCard{ID: tc.name, ColumnStatus: tc.from, AssistOnly: assist})
			req := LinkWorkItemRequest{WorkItemLinkKey: WorkItemLinkKey{BugID: tc.name, WorkspacePath: "/repo", WorkItemID: "wi"}, State: tc.state}
			got, err := b.LinkWorkItem(t.Context(), req)
			if assist {
				if !errors.Is(err, bug.ErrInvalidTransition) {
					t.Fatalf("assist link error = %v", err)
				}
			} else if err != nil || got.ColumnStatus != tc.want || len(got.LinkedWorkItems) != 1 {
				t.Fatalf("link = %+v, %v", got, err)
			}
			if tc.state == "done" {
				req.State = ""
				if _, err := b.LinkWorkItem(t.Context(), req); err != nil {
					t.Fatal(err)
				}
			}
			card, err := b.db.GetBugCard(t.Context(), tc.name)
			if err != nil || card.ColumnStatus != tc.want {
				t.Fatalf("stored card = %+v, %v", card, err)
			}
		})
	}
}
