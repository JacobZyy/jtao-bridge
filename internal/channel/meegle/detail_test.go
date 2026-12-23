package meegle

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const categoryMetadata = `{"field_key":"field_category","field_name":"Category","field_type":"tree-select",
	"option":[{"option_id":"ui","option_name":"UI","children":[{"option_id":9007199254740995,"option_name":"Layout"}]}]}`

func TestListUnfinishedResolveFields(t *testing.T) {
	calls := 0
	client := New("", runnerFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
		calls++
		switch calls {
		case 1:
			want := []string{"workflow", "list-state-required", "--project-key", "project", "--work-item-id", "42",
				"--work-item-type-key", "issue", "--state-key", "RESOLVED", "--mode", "unfinished", "--format", "json", "--envelope"}
			if binary != "meegle" || !slices.Equal(args, want) {
				t.Fatalf("unexpected command %s %q", binary, args)
			}
			return []byte(`{"data":{"form_items":[
				{"class":"field","key":"field_category","field_type_key":"select","finished":false},
				{"class":"field","key":"field_done","field_type_key":"text","finished":true},
				{"class":"role","key":"operator","finished":false},
				{"class":"field","key":"field_summary","field_type_key":"text","value":"draft"},
				{"class":"field","key":"field_summary"},{"key":""}
			]}}`), nil, nil
		case 2:
			assertCommand(t, binary, args, "workitem", "meta-fields", `{"project_key":"project","work_item_type":"issue",
				"page_num":1,"field_keys":["field_category","field_summary"]}`)
			return []byte(`{"data":{"list":[{"field_key":"field_summary","field_name":"Summary"}],"pagination":{"has_more":true}}}`), nil, nil
		default:
			assertCommand(t, binary, args, "workitem", "meta-fields", `{"project_key":"project","work_item_type":"issue",
				"page_num":2,"field_keys":["field_category","field_summary"]}`)
			return []byte(`{"data":{"list":[` + categoryMetadata + `]}}`), nil, nil
		}
	}))
	fields, err := client.ListUnfinishedResolveFields(t.Context(), "project", "42", "RESOLVED")
	if err != nil || calls != 3 {
		t.Fatalf("ListUnfinishedResolveFields = %+v, %v, calls = %d", fields, err, calls)
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	const expected = `[
		{"fieldKey":"field_category","fieldName":"Category","fieldType":"tree-select","required":true,"currentValue":"",
		 "options":[{"id":"ui","label":"UI","children":[{"id":"9007199254740995","label":"Layout","children":[]}]}]},
		{"fieldKey":"field_summary","fieldName":"Summary","fieldType":"text","required":true,"currentValue":"draft","options":[]}
	]`
	var got, want any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("field specs = %s, want %s", raw, expected)
	}
}

func TestDetailRejectsRepeatedPageToken(t *testing.T) {
	const page = `{"next_page_token":"next"}`
	client := detailFixtureClient(t,
		readFixture{"workitem", "meta-fields", detailMetaParams, `{"list":[]}`},
		readFixture{"comment", "list", itemParams, `{"list":[]}`},
		readFixture{"workitem", "get", allFieldsParams, page},
		readFixture{"workitem", "get", `{"project_key":"project","work_item_id":"42","fields":["_all"],"page_token":"next"}`, page},
	)
	if _, err := client.GetWorkItemDetail(t.Context(), "project", "42"); err == nil || !strings.Contains(err.Error(), "repeated") {
		t.Fatalf("GetWorkItemDetail err = %v", err)
	}
}

func TestNoUnfinishedResolveFieldsSkipsMetadata(t *testing.T) {
	client := New("", runnerFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if args[1] != "list-state-required" {
			t.Fatalf("unexpected request %q", args)
		}
		return []byte(`{"data":{"form_items":[{"class":"field","key":"field_summary","finished":true}]}}`), nil, nil
	}))
	fields, err := client.ListUnfinishedResolveFields(t.Context(), "project", "42", "RESOLVED")
	if err != nil || fields == nil || len(fields) != 0 {
		t.Fatalf("unexpected fields %+v, %v", fields, err)
	}
}

const (
	allFieldsParams  = `{"project_key":"project","work_item_id":"42","fields":["_all"]}`
	itemParams       = `{"project_key":"project","work_item_id":"42"}`
	detailMetaParams = `{"project_key":"project","work_item_type":"issue","page_num":1}`
)

// Each paginated operation is sequential, but operations can interleave.
func detailFixtureClient(t *testing.T, fixtures ...readFixture) *Client {
	byOp := map[string][]readFixture{}
	for _, f := range fixtures {
		byOp[f.operation] = append(byOp[f.operation], f)
	}
	clients := map[string]*Client{}
	for op, group := range byOp {
		clients[op] = readFixtureClient(t, group...)
	}
	return New("", runnerFunc(func(ctx context.Context, binary string, args ...string) ([]byte, []byte, error) {
		return clients[args[1]].runner.Run(ctx, binary, args...)
	}))
}

func TestGetWorkItemDetail(t *testing.T) {
	client := detailFixtureClient(t,
		readFixture{"workitem", "get", allFieldsParams, `{
			"work_item_attribute":{"work_item_status":{"key":"OPEN","name":"Open"}},
			"role_members":{"reporter":{"key":"qa","name":"Tester"},"operator":[{"key":"owner","name":"Owner"}]},
			"work_item_fields":[
				{"key":"description","value":"Open cart\n![screen](https://img.test/a.png)<!--token-->\n<img src='https://img.test/b?x=1&amp;y=2'>\n![](https://img.test/a.png)\nRetry"},
				{"key":"current_status_operator","value":[{"key":"dev","name":"Dev"}]},
				{"key":"_field_linked_story","value":{"id":123,"name":"Cart"}},
				{"key":"field_category","value":{"option_id":9007199254740995}},
				{"key":"field_summary","value":" Label overlaps "},
				{"key":"field_empty","value":null}
			],"next_page_token":"more"
		}`},
		readFixture{"workitem", "get", `{"project_key":"project","work_item_id":"42","fields":["_all"],"page_token":"more"}`,
			`{"work_item_fields":[
				{"key":"field_tags","name":"Tags","type":"multi-select","value":[{"label":"One"},{"option_name":"Two"}]},
				{"key":"field_count","value":0},{"key":"field_flag","value":false}
			]}`},
		readFixture{"workitem", "meta-fields", detailMetaParams, `{"list":[` + categoryMetadata + `,
			{"field_key":"field_summary","field_name":"Summary","field_type":"text"}]}`},
		readFixture{"comment", "list", itemParams, `{"list":[
			{"comment_id":9007199254740993,"created_by":{"name_cn":"Tester"},"created_at":1710000000123,"content":"Reproduced"}
		],"pagination":{"has_more":true}}`},
		readFixture{"comment", "list", `{"project_key":"project","work_item_id":"42","page_num":2}`,
			`{"comments":[{"id":"next","author":{"name":"Dev"},"create_time":"2026-01-02T12:00:00Z","text":"Checking"}]}`},
	)
	got, err := client.GetWorkItemDetail(t.Context(), "project", "42")
	want := WorkItemDetail{
		HasLinkedStory: true,
		ProjectKey:     "project", WorkItemID: "42", StatusKey: "OPEN", StatusName: "Open",
		Reporter: UserInfo{UserKey: "qa", Name: "Tester"}, Operators: []UserInfo{{UserKey: "owner", Name: "Owner"}},
		CurrentOperators: []UserInfo{{UserKey: "dev", Name: "Dev"}}, LinkedStoryID: "123", LinkedStoryName: "Cart",
		CleanDescription: "Open cart\nRetry", ImageURLs: []string{"https://img.test/a.png", "https://img.test/b?x=1&y=2"},
		DisplayFields: []DisplayField{
			{"field_category", "Category", "tree-select", "Layout"},
			{"field_summary", "Summary", "text", "Label overlaps"},
			{"field_tags", "Tags", "multi-select", "One、Two"},
			{"field_count", "field_count", "", "0"}, {"field_flag", "field_flag", "", "false"},
		},
		Comments: []CommentItem{
			{"9007199254740993", "Tester", "1710000000123", "Reproduced"},
			{"next", "Dev", "2026-01-02T12:00:00Z", "Checking"},
		},
	}
	if got.Description == nil || !strings.Contains(*got.Description, "![screen]") {
		t.Fatal("missing original description")
	}
	got.Description = nil
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("detail = %+v, %v, want %+v", got, err, want)
	}
}

func TestWorkItemDetailFallback(t *testing.T) {
	for _, message := range []string{"unsupported field _all", "permission denied"} {
		var calls atomic.Int32
		client := New("", runnerFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
			calls.Add(1)
			switch args[1] {
			case "get":
				if strings.Contains(args[len(args)-1], "_all") {
					assertCommand(t, binary, args, "workitem", "get", allFieldsParams)
					return []byte(`{"error":{"message":"` + message + `"}}`), nil, nil
				}
				assertCommand(t, binary, args, "workitem", "get", itemParams)
				return []byte(`{"data":{"work_item_fields":[{"key":"work_item_status","value":"OPEN"}]}}`), nil, nil
			case "meta-fields":
				assertCommand(t, binary, args, "workitem", "meta-fields", detailMetaParams)
				return []byte(`{"data":{"list":[]}}`), nil, nil
			default:
				assertCommand(t, binary, args, "comment", "list", itemParams)
				return []byte(`{"data":[{"id":1,"author_name":"Reporter","content":"Check"}]}`), nil, nil
			}
		}))
		detail, err := client.GetWorkItemDetail(t.Context(), "project", "42")
		if message == "permission denied" {
			if calls.Load() != 3 || err == nil || !strings.Contains(err.Error(), message) {
				t.Fatalf("unexpected retry or error: %d, %v", calls.Load(), err)
			}
		} else if err != nil || calls.Load() != 4 || detail.StatusKey != "OPEN" || len(detail.Comments) != 1 ||
			detail.Comments[0].AuthorName != "Reporter" || detail.DisplayFields == nil || detail.ImageURLs == nil {
			t.Fatalf("fallback detail = %+v, %v, calls = %d", detail, err, calls.Load())
		}
	}
}

func TestConcurrentDetailAndMetadataExpiry(t *testing.T) {
	var started, metadata atomic.Int32
	ready := make(chan struct{})
	client := New("", runnerFunc(func(ctx context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if started.Add(1) == 3 {
			close(ready)
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		if args[1] == "meta-fields" {
			metadata.Add(1)
		}
		return []byte(`{"data":{"list":[],"work_item_attribute":{"work_item_status":{"key":"OPEN"}}}}`), nil, nil
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for i, project := range []string{"one", "one", "two", "one"} {
		if i == 3 {
			entry := client.metadata.projects[project]
			entry.expires = time.Now().Add(-time.Second)
			client.metadata.projects[project] = entry
		}
		if _, err := client.GetWorkItemDetail(ctx, project, "42"); err != nil {
			t.Fatal(err)
		}
		if metadata.Load() != []int32{1, 1, 2, 3}[i] {
			t.Fatalf("step %d metadata calls %d", i, metadata.Load())
		}
	}
}

func TestIdentifyResolveTextFields(t *testing.T) {
	cause := ResolveFieldSpec{FieldKey: "field_3329ac", FieldName: "缺陷产生原因", FieldType: "multi-text"}
	fix := ResolveFieldSpec{FieldKey: "field_9d1ca1", FieldName: "解决方案", FieldType: "multi-text"}
	for _, fields := range [][]ResolveFieldSpec{{fix, cause}, {cause, fix}} {
		pair, err := IdentifyResolveTextFields(fields)
		if err != nil || pair.RootCause.FieldKey != cause.FieldKey || pair.Solution.FieldKey != fix.FieldKey {
			t.Fatalf("%+v %v", pair, err)
		}
	}
	for _, fields := range [][]ResolveFieldSpec{{cause}, {cause, fix, fix}, {cause, {FieldKey: "resolution_reason", FieldType: "multi-text"}}, {cause, {FieldKey: "solution", FieldType: "text"}}} {
		if _, err := IdentifyResolveTextFields(fields); err == nil {
			t.Fatalf("accepted %+v", fields)
		}
	}
}

func TestResolveFieldAcceptsOnlySelectableLeaves(t *testing.T) {
	for _, kind := range []string{"select", "radio", "tree-select"} {
		field := ResolveFieldSpec{FieldType: kind}
		if field.Accepts("unknown") {
			t.Errorf("%s accepted a value without options", kind)
		}
		field.Options = []FieldOption{{ID: "parent", Children: []FieldOption{{ID: "leaf"}}}}
		if field.Accepts("parent") || field.Accepts("unknown") || !field.Accepts("leaf") {
			t.Errorf("%s must accept only a known leaf", kind)
		}
	}
	if !(ResolveFieldSpec{FieldType: "multi-text"}).Accepts("details") {
		t.Error("rejected free text")
	}
}

func TestResolveTextLabelPriorityAndFallback(t *testing.T) {
	fields := []ResolveFieldSpec{
		{FieldKey: "delay", FieldName: "延期原因", FieldType: "multi-text"},
		{FieldKey: "plan", FieldName: "测试方案", FieldType: "multi-text"},
		{FieldKey: "fix", FieldName: "处理方案", FieldType: "multi-text"},
		{FieldKey: "cause", FieldName: "缺陷原因", FieldType: "multi-text"},
	}
	for _, tc := range []struct {
		count           int
		cause, solution string
	}{
		{4, "cause", "fix"},
		{3, "delay", "fix"},
		{2, "delay", "plan"},
	} {
		pair, err := IdentifyResolveTextFields(fields[:tc.count])
		if err != nil || pair.RootCause.FieldKey != tc.cause || pair.Solution.FieldKey != tc.solution {
			t.Fatalf("%d fields: %+v, %v", tc.count, pair, err)
		}
	}
}
