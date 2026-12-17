package meegle

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const bugSelect = "SELECT `work_item_id`, `name`, `description`, `owner`, `work_item_status`"

func TestListBugsDecodesRealAndFlatRows(t *testing.T) {
	const query = bugSelect + ", `_field_linked_story` FROM `project`.`issue` WHERE `archiving_date` IS NULL AND array_contains(`current_status_operator`, current_login_user())"
	client := readFixtureClient(t, queryFixture("project", query, `{
		"session_id":"session","list":[{"count":3,"group_infos":[{"group_id":"1"}]}],
		"data":{"1":[
			{"moql_field_list":[
				{"key":"work_item_id","value":{"long_value":9007199254740993}},
				{"key":"name","value":{"string_value":"Cannot checkout"}},
				{"key":"description","value":{"string_value":"Retry opens a blank page"}},
				{"key":"owner","value":{"user_value":{"name_cn":"测试用户","email":"qa@example.invalid","user_key":"user"}}},
				{"key":"work_item_status","value":{"key_label_value_list":[{"key":"OPEN","label":"打开"}]}},
				{"key":"_field_linked_story","value":{"struct_value":{"id":9007199254740995,"name":"Checkout"}}}
			]},
			{"work_item_id":7207188230,"name":"Broken labels","description":"Labels overlap",
				"owner":"Legacy owner","url":"https://example.invalid/legacy",
				"work_item_status":"CLOSED","_field_linked_story":{"id":"42","name":"Labels"}},
			{"moql_field_list":[
				{"key":"work_item_id","value":{"long_value":123}},
				{"key":"name","value":{"string_value":"Missing price"}},
				{"key":"_field_linked_story","value_type":"key_label_value",
					"value":{"key_label_value":{"key":"7164818013","label":"兴趣寄卖迁移"}}}
			]}
		]}
	}`))
	want := []Bug{
		{
			ID: "9007199254740993", Title: "Cannot checkout", Description: "Retry opens a blank page", Reporter: "测试用户",
			URL:       "https://project.feishu.cn/product/issue/detail/9007199254740993",
			StatusKey: "OPEN", StatusName: "打开", LinkedStoryID: "9007199254740995", LinkedStoryName: "Checkout",
		},
		{
			ID: "7207188230", Title: "Broken labels", Description: "Labels overlap", Reporter: "Legacy owner",
			URL:       "https://example.invalid/legacy",
			StatusKey: "CLOSED", StatusName: "CLOSED", LinkedStoryID: "42", LinkedStoryName: "Labels",
		},
		{
			ID: "123", Title: "Missing price", URL: "https://project.feishu.cn/product/issue/detail/123",
			LinkedStoryID: "7164818013", LinkedStoryName: "兴趣寄卖迁移",
		},
	}
	got, err := client.ListBugsWithOptions(t.Context(), ListBugsOptions{ProjectKey: "project", SimpleName: "product", OnlyAssignedToMe: true, IncludeLinkedStory: true})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ListBugsWithOptions = %+v, %v, want %+v", got, err, want)
	}
}

func TestLinkedStoryValues(t *testing.T) {
	for _, tc := range []struct {
		value, id, name string
	}{
		{`{"key":"42","label":"Checkout"}`, "42", "Checkout"},
		{`{"key_label_value_list":[{"key":9007199254740993,"label":"First"},{"key":"2","label":"Second"}]}`, "9007199254740993", "First"},
		{`{"key_label_value_list":[{"label":"Missing ID"},{"key":"2","label":"Second"}]}`, "2", "Second"},
		{`{"key_label_value_list":[]}`, "", ""},
		{`{"struct_value":{"work_item_id":123,"work_item_name":"Cart"}}`, "123", "Cart"},
		{`{"string_value":"456"}`, "456", ""},
		{`{"string_value":"{\"id\":9007199254740995,\"name\":\"Legacy\"}"}`, "9007199254740995", "Legacy"},
		{`"{\"key_label_value\":{\"key\":\"789\",\"label\":\"Shipping\"}}"`, "789", "Shipping"},
	} {
		var value any
		if err := decodeData(json.RawMessage(tc.value), &value); err != nil {
			t.Fatal(err)
		}
		if id, name := linkedStory(value); id != tc.id || name != tc.name {
			t.Errorf("linkedStory(%s) = %q, %q, want %q, %q", tc.value, id, name, tc.id, tc.name)
		}
	}
}

func TestListBugsConfiguredStoryFieldAcrossPages(t *testing.T) {
	const query = bugSelect + ", `custom_story` FROM `project`.`issue` WHERE `archiving_date` IS NULL"
	var rows []string
	for i := 1; i <= mqlPageSize; i++ {
		rows = append(rows, fmt.Sprintf(`{"work_item_id":%d,"name":"Bug","custom_story":{"key":"42","label":"Cart"},"_field_linked_story":"other"}`, i))
	}
	firstPage := fmt.Sprintf(`{"session_id":"session","list":[{"count":%d}],"data":{"1":[%s]}}`, mqlPageSize+1, strings.Join(rows, ","))
	client := readFixtureClient(t,
		queryFixture("project", query, firstPage),
		readFixture{"workitem", "query", `{"project_key":"project","session_id":"session","group_pagination_list":[{"group_id":"1","page_num":2}]}`,
			`{"data":{"1":[{"moql_field_list":[
				{"key":"work_item_id","value":{"long_value":101}},{"key":"name","value":{"string_value":"Bug"}},
				{"key":"custom_story","value":{"key_label_value":{"key":"43","label":"Checkout"}}}
			]}]}}`},
	)
	bugs, err := client.ListBugsWithOptions(t.Context(), ListBugsOptions{
		ProjectKey: "project", StoryFieldKey: "custom_story", IncludeLinkedStory: true,
	})
	if err != nil || len(bugs) != mqlPageSize+1 {
		t.Fatalf("ListBugsWithOptions returned %d bugs, %v", len(bugs), err)
	}
	if first, last := bugs[0], bugs[mqlPageSize]; first.LinkedStoryID != "42" || first.LinkedStoryName != "Cart" ||
		last.LinkedStoryID != "43" || last.LinkedStoryName != "Checkout" {
		t.Fatalf("unexpected linked stories on first and second pages: %+v, %+v", first, last)
	}
}

func TestListBugsRejectsInvalidStoryProjection(t *testing.T) {
	client := readFixtureClient(t)
	_, err := client.ListBugsWithOptions(t.Context(), ListBugsOptions{
		ProjectKey: "project", StoryFieldKey: "bad`key", IncludeLinkedStory: true,
	})
	if err == nil || !strings.Contains(err.Error(), "story field key") {
		t.Fatalf("unexpected error: %v", err)
	}
}

const storyFieldsParams = `{"project_key":"project","work_item_type":"issue",
	"field_types":["workitem_related_select","workitem_related_multi_select"],"page_num":1}`

func TestListBugsProjectsDetectedStoryField(t *testing.T) {
	const query = bugSelect + ", `field_story` FROM `project`.`issue` WHERE `field_story` = 'Checkout' AND `archiving_date` IS NULL"
	client := readFixtureClient(t,
		readFixture{"workitem", "meta-fields", storyFieldsParams, `{"list":[{"field_key":"field_story","related_work_item_info":[{"work_item_type":"story"}]}]}`},
		queryFixture("project", query, `{"data":{"1":[{"moql_field_list":[
			{"key":"work_item_id","value":{"long_value":1}},{"key":"name","value":{"string_value":"Bug"}},
			{"key":"field_story","value_type":"key_label_value_list","value":{"key_label_value_list":[{"key":"42","label":"Checkout"}]}}
		]}]}}`),
	)
	bugs, err := client.ListBugsWithOptions(t.Context(), ListBugsOptions{
		ProjectKey: "project", StoryName: "Checkout", IncludeLinkedStory: true,
	})
	if err != nil || len(bugs) != 1 || bugs[0].LinkedStoryID != "42" || bugs[0].LinkedStoryName != "Checkout" {
		t.Fatalf("ListBugsWithOptions = %+v, %v", bugs, err)
	}
}

func TestListBugsFiltersByExactStoryName(t *testing.T) {
	for _, tc := range []struct {
		name, configuredField, metadata, wantField string
	}{
		{name: "configured", configuredField: "my_story", wantField: "my_story"},
		{
			name: "first story relation", wantField: "field_story",
			metadata: `{"list":[
				{"field_key":"field_other","related_work_item_info":[{"work_item_type":"epic"}]},
				{"field_key":"field_story","related_work_item_info":[{"work_item_type":"story"}]},
				{"field_key":"field_other_story","related_work_item_info":[{"work_item_type":"story"}]}
			]}`,
		},
		{name: "system fallback", metadata: `{"list":[]}`, wantField: "_field_linked_story"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fixtures []readFixture
			if tc.metadata != "" {
				fixtures = append(fixtures, readFixture{"workitem", "meta-fields", storyFieldsParams, tc.metadata})
			}
			query := bugSelect + " FROM `project`.`issue` WHERE `" +
				tc.wantField + "` = 'Owner''s checkout \\\\ refresh' AND `archiving_date` IS NULL"
			fixtures = append(fixtures, queryFixture("project", query, `{"list":[]}`))
			client := readFixtureClient(t, fixtures...)
			bugs, err := client.ListBugsWithOptions(t.Context(), ListBugsOptions{
				ProjectKey: "project", StoryFieldKey: tc.configuredField, StoryName: "Owner's checkout \\ refresh",
			})
			if err != nil || len(bugs) != 0 {
				t.Fatalf("ListBugsWithOptions = %+v, %v", bugs, err)
			}
		})
	}
}

func TestListBugsOptionalStoryFallbackKeepsFilters(t *testing.T) {
	const scope = " FROM `project`.`issue` WHERE `custom_story` = 'Checkout' AND `archiving_date` IS NULL AND array_contains(`current_status_operator`, current_login_user())"
	for _, tc := range []struct {
		message string
		retry   bool
	}{
		{"custom_story not found", true},
		{"字段 CUSTOM_STORY 不存在", true},
		{"metadata error: custom_story not found", true},
		{"metadata error: _field_linked_story not found", false},
		{"custom_story_extra not found", false},
		{"Permission denied", false},
	} {
		t.Run(tc.message, func(t *testing.T) {
			calls := 0
			client := New("", runnerFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
				calls++
				if calls == 1 {
					want := queryFixture("project", bugSelect+", `custom_story`"+scope, "")
					assertCommand(t, binary, args, "workitem", "query", want.params)
					return []byte(`{"error":{"message":"` + tc.message + `"}}`), nil, nil
				}
				want := queryFixture("project", bugSelect+scope, "")
				assertCommand(t, binary, args, "workitem", "query", want.params)
				return []byte(`{"data":{"list":[{"work_item_id":1,"name":"Broken page","work_item_status":"OPEN"}]}}`), nil, nil
			}))
			got, err := client.ListBugsWithOptions(t.Context(), ListBugsOptions{
				ProjectKey: "project", StoryFieldKey: "custom_story", StoryName: "Checkout",
				IncludeLinkedStory: true, OnlyAssignedToMe: true,
			})
			if tc.retry {
				if err != nil || calls != 2 || len(got) != 1 || got[0].StatusKey != "OPEN" || got[0].LinkedStoryID != "" {
					t.Fatalf("fallback = %+v, %v, calls = %d", got, err, calls)
				}
			} else if err == nil || calls != 1 || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("unexpected retry or error = %v, calls = %d", err, calls)
			}
		})
	}
}

func TestBugStatusAndRelationValues(t *testing.T) {
	bugs, err := decodeBugs(json.RawMessage(`[
		{"work_item_id":1,"name":"A","work_item_status":{"key_label_value_list":[{"key":"systemEnded","label":"已终止"}]},"_field_linked_story":9007199254740997},
		{"work_item_id":2,"name":"B","work_item_status":"已解决","_field_linked_story":"42"},
		{"moql_field_list":[{"key":"work_item_id","value":{"long_value":3}},{"key":"name","value":{"string_value":"C"}},
			{"key":"work_item_status","value":{"string_value":"resolved"}},
			{"key":"_field_linked_story","value":{"struct_value":"{\"id\":43,\"name\":\"Story\"}"}}]}
	]`), defaultStoryFieldKey)
	if err != nil || len(bugs) != 3 || bugs[0].StatusName != "已终止" || bugs[2].LinkedStoryName != "Story" {
		t.Fatalf("decode = %+v, %v", bugs, err)
	}
	for i, id := range []string{"9007199254740997", "42", "43"} {
		if bugs[i].LinkedStoryID != id || !IsTerminalStatus(bugs[i].StatusKey, bugs[i].StatusName) {
			t.Errorf("bug %d = %+v", i, bugs[i])
		}
	}
	for _, status := range []string{"RESOLVED", "Closed", "systemEnded", "已解决", "已关闭", "已终止"} {
		if !IsTerminalStatus(status, "") || !IsTerminalStatus("custom", status) {
			t.Errorf("unrecognized terminal status %q", status)
		}
	}
	if IsTerminalStatus("UNRESOLVED", "未解决") || IsTerminalStatus("", "") {
		t.Fatal("open or unknown status treated as terminal")
	}
}

func TestSearchAllProjectPages(t *testing.T) {
	client := readFixtureClient(t,
		readFixture{"project", "search", `{"page_num":1}`, `{"projects":[{"project_key":"a"}],"pagination":{"has_more":true}}`},
		readFixture{"project", "search", `{"page_num":2}`, `{"projects":[{"project_key":"b"}]}`},
	)
	got, err := client.SearchProjects(t.Context(), "")
	if err != nil || len(got) != 2 || got[0].ProjectKey != "a" || got[1].ProjectKey != "b" {
		t.Fatalf("projects = %+v, %v", got, err)
	}
}

func TestDecodeURLAndSearchProjects(t *testing.T) {
	const rawURL = "https://project.feishu.cn/product/story/detail/42"
	client := New("", runnerFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
		if binary != "meegle" || !slices.Equal(args, []string{"url", "decode", "--url", rawURL, "--format", "json"}) {
			t.Fatalf("unexpected CLI command %q %q", binary, args)
		}
		return []byte(`{"url_kind":"workitem_detail","host":"project.feishu.cn","simple_name":"product",
			"work_item_type":"story","work_item_id":"42","raw":"` + rawURL + `"}`), nil, nil
	}))
	decoded, err := client.DecodeURL(t.Context(), rawURL)
	if err != nil || decoded.URLKind != "workitem_detail" || decoded.WorkItemType != "story" || decoded.WorkItemID != "42" || decoded.Raw != rawURL {
		t.Fatalf("DecodeURL = %+v, %v", decoded, err)
	}
	client = readFixtureClient(t, readFixture{
		"project", "search", `{"project_key":"product","page_num":1}`,
		`{"projects":[{"project_key":"project","name":"Product","simple_name":"product"}]}`,
	})
	projects, err := client.SearchProjects(t.Context(), decoded.SimpleName)
	want := []ProjectInfo{{ProjectKey: "project", Name: "Product", SimpleName: "product"}}
	if err != nil || !reflect.DeepEqual(projects, want) {
		t.Fatalf("SearchProjects = %+v, %v", projects, err)
	}
}

func TestListMyWorkDone(t *testing.T) {
	client := readFixtureClient(t, readFixture{
		"mywork", "todo", `{"action":"done","page_num":1}`, `{"list":[{
			"project_key":"project","work_item_info":{"work_item_id":9007199254740995,"work_item_name":"Shipped","work_item_type_key":"story"}
		}]}`,
	})
	items, err := client.ListMyWork(t.Context(), "done")
	want := []MyWorkItem{{WorkItemRef: WorkItemRef{ProjectKey: "project", WorkItemID: "9007199254740995"}, Name: "Shipped", WorkItemType: "story"}}
	if err != nil || !reflect.DeepEqual(items, want) {
		t.Fatalf("ListMyWork = %+v, %v, want %+v", items, err, want)
	}
}

func TestFindStoryByChatIDUsesTodoGroupBinding(t *testing.T) {
	client := readFixtureClient(t,
		readFixture{"mywork", "todo", `{"action":"todo","page_num":1}`, `{"list":[
			{"project_key":"project","work_item_info":{"work_item_id":1,"work_item_type_key":"issue"}},
			{"project_key":"project","work_item_info":{"work_item_id":2,"work_item_type_key":"story"}},
			{"project_key":"project","work_item_info":{"work_item_id":2,"work_item_type_key":"story"}},
			{"project_key":"project","work_item_info":{"work_item_id":42,"work_item_type_key":"story"}}
		]}`},
		readFixture{"workitem", "get", `{"project_key":"project","work_item_id":"2","fields":["group_type"]}`,
			`{"work_item_attribute":{"work_item_name":"Another story"},"work_item_fields":[{"key":"group_type","value":null}]}`},
		readFixture{"workitem", "get", `{"project_key":"project","work_item_id":"42","fields":["group_type"]}`, `{
			"work_item_attribute":{
				"work_item_name":"Checkout","work_item_id":"42","work_item_type":{"key":"story"},
				"owned_project":{"key":"project","name":"Product","simple_name":"product"}
			},
			"work_item_fields":[{"key":"group_type","value":{"group_id":"oc_checkout","value":"auto"}}]
		}`},
	)
	want := StoryInfo{
		ProjectKey: "project", ProjectName: "Product", SimpleName: "product", WorkItemID: "42", Name: "Checkout",
		URL: "https://project.feishu.cn/product/story/detail/42", GroupID: "oc_checkout", GroupType: "auto",
	}
	got, err := client.FindStoryByChatID(t.Context(), "oc_checkout", "QA group with a different title")
	if err != nil || got != want {
		t.Fatalf("FindStoryByChatID = %+v, %v, want %+v", got, err, want)
	}
}

func TestFindStoryByChatIDSearchesByName(t *testing.T) {
	const query = "SELECT `work_item_id`, `name` FROM `project`.`story` WHERE `name` LIKE '%Team''s story%' LIMIT 10"
	for _, tc := range []struct {
		test, firstName, groupID, wantID string
	}{
		{"group binding wins", "Team's story", "oc_team", "2"},
		{"exact name fallback", "Team's story", "oc_other", "1"},
		{"partial name without binding", "Old Team's story", "oc_other", ""},
	} {
		t.Run(tc.test, func(t *testing.T) {
			client := readFixtureClient(t,
				readFixture{"mywork", "todo", `{"action":"todo","page_num":1}`, `{"list":[]}`},
				readFixture{"project", "search", `{"page_num":1}`, `{"projects":[{"project_key":"project","simple_name":"product"}]}`},
				queryFixture("project", query, `{"data":{"1":[
					{"work_item_id":1,"name":"`+tc.firstName+`"},
					{"moql_field_list":[
						{"key":"work_item_id","value":{"long_value":2}},
						{"key":"name","value":{"string_value":"Team's story follow-up"}}
					]}
				]}}`),
				readFixture{"workitem", "get", `{"project_key":"project","work_item_id":"1","fields":["group_type"]}`,
					`{"work_item_fields":[{"key":"name","value":"` + tc.firstName + `"},{"key":"group_type","value":{"value":"disabled"}}]}`},
				readFixture{"workitem", "get", `{"project_key":"project","work_item_id":"2","fields":["group_type"]}`, `{
					"work_item_attribute":{"work_item_name":"Team's story follow-up"},
					"work_item_fields":[{"key":"group_type","value":{"group_id":"` + tc.groupID + `","value":"bind"}}]
				}`},
			)
			got, err := client.FindStoryByChatID(t.Context(), "oc_team", "Team's story")
			if tc.wantID == "" {
				if err == nil || !strings.Contains(err.Error(), "no Meegle story found") {
					t.Fatalf("FindStoryByChatID = %+v, %v, want not found", got, err)
				}
			} else if err != nil || got.WorkItemID != tc.wantID {
				t.Fatalf("FindStoryByChatID = %+v, %v, want item %s", got, err, tc.wantID)
			}
		})
	}
}

type readFixture struct {
	resource, operation string
	params, data        string
}

func readFixtureClient(t *testing.T, fixtures ...readFixture) *Client {
	t.Helper()
	calls := 0
	t.Cleanup(func() {
		if calls != len(fixtures) {
			t.Errorf("made %d Meegle calls, want %d", calls, len(fixtures))
		}
	})
	return New("", runnerFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
		t.Helper()
		if calls >= len(fixtures) {
			t.Fatalf("unexpected CLI call %q %q", binary, args)
		}
		fixture := fixtures[calls]
		calls++
		assertCommand(t, binary, args, fixture.resource, fixture.operation, fixture.params)
		return []byte(`{"data":` + fixture.data + `,"error":null}`), nil, nil
	}))
}

func queryFixture(projectKey, mql, data string) readFixture {
	params, _ := json.Marshal(map[string]string{"project_key": projectKey, "mql": mql})
	return readFixture{"workitem", "query", string(params), data}
}

func TestOperatorQueryResolvesStoryIDBeforeReadingBugs(t *testing.T) {
	const query = bugSelect + ", `current_status_operator`, `story` FROM `project`.`issue` WHERE `story` = 'Cart' AND `archiving_date` IS NULL"
	client := readFixtureClient(t,
		readFixture{"workitem", "get", `{"project_key":"project","work_item_id":"42","fields":["group_type"]}`, `{"work_item_attribute":{"work_item_name":"Cart","work_item_id":42}}`},
		queryFixture("project", query, `{"list":[{"moql_field_list":[
 {"key":"work_item_id","value":{"long_value":9}},
 {"key":"name","value":{"string_value":"Cart bug"}},
 {"key":"story","value":{"key_label_value":{"key":"42","label":"Cart"}}},
 {"key":"current_status_operator","value":{"user_value_list":[
 {"user_key":"a","name_cn":"Alex"},{"user_key":"b","name_en":"Bob"}]}}
 ]}]}`))
	rows, err := client.ListBugsWithOptions(t.Context(), ListBugsOptions{ProjectKey: "project", StoryFieldKey: "story", StoryID: "42", IncludeLinkedStory: true, IncludeOperators: true})
	if err != nil || len(rows) != 1 || rows[0].LinkedStoryID != "42" || !slices.Equal(rows[0].CurrentStatusOperators, []UserInfo{{UserKey: "a", Name: "Alex"}, {UserKey: "b", Name: "Bob"}}) {
		t.Fatalf("rows %+v, %v", rows, err)
	}
}
