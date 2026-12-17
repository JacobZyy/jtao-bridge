package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func TestAssistOnlyHTTPAndSSE(t *testing.T) {
	b := bridgeFixture(t)
	post(t, b, "/api/bugs/config", `{"autoDispatchFix":true,"onlyAssignedToMe":false}`, 200)
	var fail, closed atomic.Bool
	var gets, downloads, unexpected atomic.Int32
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		switch strings.Join(args[:2], " ") {
		case "auth status":
			return []byte(`{"authenticated":true}`), nil, nil
		case "user me":
			return []byte(`{"data":{"user_key":"owner"}}`), nil, nil
		case "workitem query":
			var q meegle.QueryRequest
			if err := json.Unmarshal([]byte(args[len(args)-1]), &q); err != nil {
				return nil, nil, err
			}
			if q.SessionID != "" {
				return nil, nil, errors.New("failed page two")
			}
			if !strings.Contains(q.MQL, "current_status_operator") || strings.Contains(q.MQL, "array_contains") {
				return nil, nil, errors.New("wrong operator query")
			}
			if fail.Load() {
				return []byte(`{"data":{"session_id":"page","list":[{"count":51,"rows":[{"work_item_id":42,"name":"Cart","work_item_status":"CLOSED"}]}]}}`), nil, nil
			}
			status := "OPEN"
			if closed.Load() {
				status = "RESOLVED"
			}
			return []byte(fmt.Sprintf(`{"data":{"list":[{"work_item_id":42,"name":"Cart","owner":"owner","work_item_status":"%s","current_status_operator":{"user_value_list":[{"user_key":"other","name_cn":"小林"},{"user_key":"another","name_cn":"小陈"}]}}]}}`, status)), nil, nil
		case "workitem get":
			gets.Add(1)
			return []byte(`{"data":{"work_item_attribute":{"work_item_status":{"key":"OPEN"},"description":"![a](https://img.test/a)"}}}`), nil, nil
		case "workitem meta-fields", "comment list":
			return []byte(`{"data":{"list":[]}}`), nil, nil
		case "attachment +download":
			downloads.Add(1)
			return nil, nil, os.WriteFile(args[8], []byte("GIF89a"), 0600)
		default:
			unexpected.Add(1)
			return nil, nil, fmt.Errorf("unexpected %q", args)
		}
	}))
	srv := httptest.NewServer(b.Handler())
	defer srv.Close()
	client := http.Client{Timeout: 5 * time.Second}
	stream, err := client.Get(srv.URL + "/api/bugs/events")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)
	readSnapshot(t, reader)
	sync := func() SyncResult { return responseAs[SyncResult](t, post(t, b, "/api/bugs/sync", "", 200)) }
	r := sync()
	if r.Summary.Created != 1 || r.Snapshot.Counts != (BugCounts{Total: 1, AssistOnly: 1}) {
		t.Fatalf("import %+v", r)
	}
	snap := readSnapshot(t, reader)
	for len(snap.Cards) == 0 {
		snap = readSnapshot(t, reader)
	}
	card := snap.Cards[0]
	if !card.AssistOnly || !slices.Equal(card.CurrentOperatorNames, []string{"小林", "小陈"}) {
		t.Fatalf("SSE %+v", card)
	}
	thread := fmt.Sprintf(`{"bugId":%q,"environmentId":"env","threadId":"t"}`, card.ID)
	linked := responseAs[store.BugCardWithLinks](t, post(t, b, "/api/bugs/threads/link", thread, http.StatusOK))
	if !linked.AssistOnly || len(linked.LinkedThreads) != 1 || linked.LinkedThreads[0].EnvironmentID != "env" || linked.LinkedThreads[0].ThreadID != "t" {
		t.Fatalf("linked %+v", linked)
	}
	unlinked := responseAs[store.BugCardWithLinks](t, post(t, b, "/api/bugs/threads/unlink", thread, http.StatusOK))
	if !unlinked.AssistOnly || len(unlinked.LinkedThreads) != 0 {
		t.Fatalf("unlinked %+v", unlinked)
	}
	for route, extra := range map[string]string{
		"triage": "", "dispatch-fix": "", "move": `,"targetColumn":"fixing"`, "resolve": `,"resolutionReason":"fixed","replyInChat":false`,
		"workitems/link": `,"workspacePath":"/tmp","workItemId":"w"`, "workitems/unlink": `,"workspacePath":"/tmp","workItemId":"w"`,
	} {
		resp := post(t, b, "/api/bugs/"+route, fmt.Sprintf(`{"bugId":%q%s}`, card.ID, extra), 400)
		if !strings.Contains(resp.Body.String(), "read-only") {
			t.Errorf("%s: %s", route, resp.Body.String())
		}
	}
	fail.Store(true)
	r = sync()
	if len(r.Summary.Errors) != 1 || r.Snapshot.Counts.AssistOnly != 1 || gets.Load() != 0 {
		t.Fatalf("failed pagination %+v", r)
	}
	fail.Store(false)
	if retry := sync(); retry.Summary.Unchanged != 1 || len(retry.Summary.Errors) != 0 {
		t.Fatalf("retry %+v", retry)
	}
	for i := range 2 {
		detail := responseAs[BugDetailResponse](t, request(t, b, "GET", "/api/bugs/detail?bugId="+card.ID, "", 200))
		if !detail.Card.AssistOnly || detail.Cached != (i == 1) || detail.Detail == nil {
			t.Fatalf("detail %+v", detail)
		}
		request(t, b, "GET", "/api/bugs/image?bugId="+card.ID+"&index=0", "", 200)
	}
	closed.Store(true)
	if result := sync(); result.Summary.Updated != 1 || len(result.Snapshot.Cards) != 0 {
		t.Fatalf("closed %+v", result)
	}
	if gets.Load() != 1 || downloads.Load() != 1 || unexpected.Load() != 0 {
		t.Fatalf("gets %d downloads %d unexpected %d", gets.Load(), downloads.Load(), unexpected.Load())
	}
}
