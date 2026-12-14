package meegle

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestListBugsDecodesRealAndFlatRows(t *testing.T) {
	const query = "SELECT `work_item_id`, `name`, `description`, `owner` FROM `project`.`issue` WHERE `archiving_date` IS NULL"
	client := readFixtureClient(t, queryFixture("project", query, `{
		"session_id":"session","list":[{"count":2,"group_infos":[{"group_id":"1"}]}],
		"data":{"1":[
			{"moql_field_list":[
				{"key":"work_item_id","value":{"long_value":9007199254740993}},
				{"key":"name","value":{"string_value":"Cannot checkout"}},
				{"key":"description","value":{"string_value":"Retry opens a blank page"}},
				{"key":"owner","value":{"user_value":{"name_cn":"测试用户","email":"qa@example.invalid","user_key":"user"}}},
				{"key":"work_item_status","value":{"key_label_value_list":[{"key":"OPEN","label":"打开"}]}}
			]},
			{"work_item_id":7207188230,"name":"Broken labels","description":"Labels overlap",
				"owner":"Legacy owner","url":"https://example.invalid/legacy"}
		]}
	}`))
	want := []Bug{
		{
			ID: "9007199254740993", Title: "Cannot checkout", Description: "Retry opens a blank page", Reporter: "测试用户",
			URL: "https://project.feishu.cn/product/issue/detail/9007199254740993",
		},
		{
			ID: "7207188230", Title: "Broken labels", Description: "Labels overlap", Reporter: "Legacy owner",
			URL: "https://example.invalid/legacy",
		},
	}
	got, err := client.ListBugsWithOptions(t.Context(), ListBugsOptions{ProjectKey: "project", SimpleName: "product"})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ListBugsWithOptions = %+v, %v, want %+v", got, err, want)
	}
}

func TestListBugsFiltersByExactStoryName(t *testing.T) {
	const fieldsParams = `{"project_key":"project","work_item_type":"issue",
		"field_types":["workitem_related_select","workitem_related_multi_select"],"page_num":1}`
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
				fixtures = append(fixtures, readFixture{"workitem", "meta-fields", fieldsParams, tc.metadata})
			}
			query := "SELECT `work_item_id`, `name`, `description`, `owner` FROM `project`.`issue` WHERE `" +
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
