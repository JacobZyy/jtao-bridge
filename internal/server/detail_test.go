package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

// Compare wire keys independently of the response structs' JSON tags.
func assertWireJSON(t *testing.T, body []byte, expected string) {
	t.Helper()
	var got, want any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s, want %s", body, expected)
	}
}

func TestBugReadEndpointsRequireLocalIDAndSkipUnlinkedCards(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "local", MeegleProjectKey: "frontend", Description: "Stored description"})
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		t.Fatalf("unexpected upstream call %v", args)
		return nil, nil, nil
	}))
	for _, path := range []string{"/api/bugs/detail", "/api/bugs/resolve-fields"} {
		request(t, b, "GET", path, "", http.StatusBadRequest)
		request(t, b, "GET", path+"?bugId=%20", "", http.StatusBadRequest)
		request(t, b, "GET", path+"?bugId=missing", "", http.StatusNotFound)
		post(t, b, path+"?bugId=local", "{}", http.StatusMethodNotAllowed)
	}
	fields := request(t, b, "GET", "/api/bugs/resolve-fields?bugId=local", "", http.StatusOK)
	assertWireJSON(t, fields.Body.Bytes(), `{
		"ok":true,"bugId":"local","targetStateKey":"RESOLVED","targetStateName":"已解决","fields":[]
	}`)
	result := responseAs[BugDetailResponse](t, request(t, b, "GET", "/api/bugs/detail?bugId=local", "", http.StatusOK))
	if !result.OK || result.Card.ID != "local" || result.Card.Description != "Stored description" ||
		result.Card.LinkedWorkItems == nil || result.Detail != nil || result.DetailError != "" {
		t.Fatalf("local detail = %+v", result)
	}
}

func TestResolveFieldsReturnsUnfinishedFieldsForFailedSync(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{
		ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42",
		ColumnStatus: store.ColumnResolved, ExternalSyncStatus: store.SyncFailed,
	})
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		switch strings.Join(args[:2], " ") {
		case "workflow list-state-required":
			flags := strings.Join(args[2:], " ")
			for _, want := range []string{"--project-key frontend", "--work-item-id 42", "--state-key RESOLVED", "--mode unfinished"} {
				if !strings.Contains(flags, want) {
					t.Fatalf("missing %q in %s", want, flags)
				}
			}
			return []byte(`{"data":{"form_items":[
				{"class":"field","key":"category","current_value":"layout"},
				{"class":"field","key":"notes","finished":true}
			]}}`), nil, nil
		case "workitem meta-fields":
			return []byte(`{"data":{"list":[{"field_key":"category","field_name":"Category","field_type":"tree-select",
				"option":[{"option_id":"ui","option_name":"UI","children":[{"option_id":"layout","option_name":"Layout"}]}]}]}}`), nil, nil
		default:
			t.Fatalf("unexpected command %v", args)
			return nil, nil, nil
		}
	}))
	w := request(t, b, "GET", "/api/bugs/resolve-fields?bugId=bug", "", http.StatusOK)
	assertWireJSON(t, w.Body.Bytes(), `{
		"ok":true,"bugId":"bug","targetStateKey":"RESOLVED","targetStateName":"已解决",
		"fields":[{"fieldKey":"category","fieldName":"Category","fieldType":"tree-select","currentValue":"layout",
			"required":true,"options":[{"id":"ui","label":"UI","children":[{"id":"layout","label":"Layout","children":[]}]}]}]
	}`)
}

func TestBugDetailIncludesLinksAndNormalizedWorkItem(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Description: "Local copy"})
	link := store.BugWorkItemLink{BugID: "bug", WorkspacePath: "/fixture", WorkItemID: "fix", State: "done"}
	if err := b.db.CreateBugWorkItemLink(t.Context(), link); err != nil {
		t.Fatal(err)
	}
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		switch strings.Join(args[:2], " ") {
		case "workitem get":
			return []byte(`{"data":{
				"work_item_attribute":{"work_item_status":{"key":"OPEN","name":"Open"}},
				"role_members":{"reporter":{"key":"qa","name":"Tester"}},
				"work_item_fields":[{"key":"description","value":"Live copy"},{"key":"notes","value":"Check size"}]}}`), nil, nil
		case "workitem meta-fields":
			return []byte(`{"data":{"list":[{"field_key":"notes","field_name":"Notes","field_type":"text"}]}}`), nil, nil
		case "comment list":
			return []byte(`{"data":{"list":[{"id":7,"author_name":"Tester","created_at":123,"content":"Confirmed"}]}}`), nil, nil
		default:
			t.Fatalf("unexpected command %v", args)
			return nil, nil, nil
		}
	}))
	w := request(t, b, "GET", "/api/bugs/detail?bugId=bug", "", http.StatusOK)
	result := responseAs[BugDetailResponse](t, w)
	if !result.OK || result.Card.ID != "bug" || result.Card.Description != "Local copy" || result.DetailError != "" ||
		len(result.Card.LinkedWorkItems) != 1 || result.Card.LinkedWorkItems[0].WorkItemID != link.WorkItemID {
		t.Fatalf("detail = %s", w.Body)
	}
	raw := responseAs[map[string]json.RawMessage](t, w)
	assertWireJSON(t, raw["detail"], `{
		"workItemId":"42","projectKey":"frontend","statusKey":"OPEN","statusName":"Open",
		"reporter":{"userKey":"qa","name":"Tester","email":"","avatarUrl":""},"operators":[],"currentOperators":[],
		"linkedStoryId":"","linkedStoryName":"","cleanDescription":"Live copy","imageUrls":[],
		"displayFields":[{"fieldKey":"notes","fieldName":"Notes","fieldType":"text","valueText":"Check size"}],
		"comments":[{"id":"7","authorName":"Tester","createdAt":"123","content":"Confirmed"}]
	}`)
}

func TestBugReadsWhenUpstreamIsOffline(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Description: "Cached"})
	b.meegle = meegle.New("", testRunner(func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, nil, errors.New("offline")
	}))
	w := request(t, b, "GET", "/api/bugs/detail?bugId=bug", "", http.StatusOK)
	raw := responseAs[map[string]json.RawMessage](t, w)
	card := responseAs[BugDetailResponse](t, w).Card
	if string(raw["ok"]) != "true" || raw["detail"] != nil || !strings.Contains(string(raw["detailError"]), "offline") ||
		card.ID != "bug" || card.Description != "Cached" || card.LinkedWorkItems == nil {
		t.Fatalf("degraded detail = %s", w.Body)
	}
	w = request(t, b, "GET", "/api/bugs/resolve-fields?bugId=bug", "", http.StatusBadGateway)
	if !strings.Contains(responseAs[map[string]string](t, w)["error"], "offline") {
		t.Fatalf("field discovery error = %s", w.Body)
	}
}
