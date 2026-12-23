package meegle

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

type runnerFunc func(context.Context, string, ...string) ([]byte, []byte, error)

func (f runnerFunc) Run(ctx context.Context, binary string, args ...string) ([]byte, []byte, error) {
	return f(ctx, binary, args...)
}

func TestReadCommands(t *testing.T) {
	ctx := context.Background()
	item := WorkItemRef{ProjectKey: "proj", WorkItemID: "9007199254740993"}
	for _, tt := range []struct {
		resource, command, params string
		read                      func(*Client) (json.RawMessage, error)
	}{
		{"workitem", "query", `{"project_key":"proj","mql":"SELECT name FROM issue"}`, func(c *Client) (json.RawMessage, error) {
			return c.Query(ctx, QueryRequest{ProjectKey: "proj", MQL: "SELECT name FROM issue"})
		}},
		{"workitem", "query", `{"project_key":"proj","session_id":"session","group_pagination_list":[{"group_id":"1","page_num":2}]}`, func(c *Client) (json.RawMessage, error) {
			return c.Query(ctx, QueryRequest{ProjectKey: "proj", SessionID: "session", GroupPagination: []GroupPage{{GroupID: "1", PageNum: 2}}})
		}},
		{"workitem", "get", `{"project_key":"proj","work_item_id":"9007199254740993","fields":["_all"],"page_size":100,"page_token":"next"}`, func(c *Client) (json.RawMessage, error) {
			return c.Get(ctx, GetRequest{WorkItemRef: item, Fields: []string{"_all"}, PageSize: 100, PageToken: "next"})
		}},
		{"comment", "list", `{"project_key":"proj","work_item_id":"9007199254740993"}`, func(c *Client) (json.RawMessage, error) {
			return c.CommentList(ctx, item)
		}},
		{"workitem", "meta-fields", `{"project_key":"proj","work_item_type":"issue","field_keys":["field_3329ac"],"page_num":1}`, func(c *Client) (json.RawMessage, error) {
			return c.MetaFields(ctx, MetaFieldsRequest{ProjectKey: "proj", WorkItemType: "issue", FieldKeys: []string{"field_3329ac"}, PageNum: 1})
		}},
		{"workflow", "list-state-transitions", `{"project_key":"proj","work_item_id":"9007199254740993","work_item_type":"issue","user_key":"user"}`, func(c *Client) (json.RawMessage, error) {
			return c.ListStateTransitions(ctx, StateTransitionsRequest{WorkItemRef: item, WorkItemType: "issue", UserKey: "user"})
		}},
	} {
		t.Run(tt.command, func(t *testing.T) {
			const data = `{"work_item_id":9007199254740993}`
			client := New("", runnerFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
				assertCommand(t, binary, args, tt.resource, tt.command, tt.params)
				return []byte(`{"data":` + data + `,"error":null,"meta":{}}`), nil, nil
			}))
			got, err := tt.read(client)
			if err != nil || string(got) != data {
				t.Fatalf("data=%s, err=%v", got, err)
			}
		})
	}
}

func TestDownloadAttachment(t *testing.T) {
	const fileURL = "https://images.example.org/shot.png?x=1&y=2"
	const dest = "cache path/img-0.png"
	ctx := t.Context()
	calls := 0
	client := New("", runnerFunc(func(got context.Context, binary string, args ...string) ([]byte, []byte, error) {
		calls++
		want := []string{"attachment", "+download", fileURL, "--project-key", "proj",
			"--work-item-id", "9007199254740993", "--output", dest, "--overwrite"}
		if got != ctx || binary != "meegle" || !slices.Equal(args, want) {
			t.Fatalf("unexpected download command: %q %q", binary, args)
		}
		return []byte("download complete"), nil, nil
	}))
	if err := client.DownloadAttachment(ctx, "proj", "9007199254740993", fileURL, dest); err != nil || calls != 1 {
		t.Fatalf("download calls = %d, err = %v", calls, err)
	}
}

func TestDownloadAttachmentError(t *testing.T) {
	failure := errors.New("exit status 1")
	client := New("custom-meegle", runnerFunc(func(_ context.Context, binary string, _ ...string) ([]byte, []byte, error) {
		if binary != "custom-meegle" {
			t.Fatalf("wrong binary: %q", binary)
		}
		return nil, []byte("access denied\n"), failure
	}))
	err := client.DownloadAttachment(t.Context(), "proj", "42", "https://images.example.org/shot", "out.png")
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "access denied") {
		t.Fatalf("download error = %v", err)
	}
}

func TestGetBugStatus(t *testing.T) {
	const params = `{"project_key":"proj","work_item_id":"9007199254740993"}`
	item := WorkItemRef{ProjectKey: "proj", WorkItemID: "9007199254740993"}
	for _, tc := range []struct {
		test, data, key, name string
	}{
		{"attribute takes precedence", `{
			"work_item_attribute":{"work_item_status":{"key":"RESOLVED","name":"已解决"}},
			"work_item_fields":[{"key":"work_item_status","value":{"key":"OPEN","name":"打开"}}]
		}`, "RESOLVED", "已解决"},
		{"name only", `{"work_item_attribute":{"work_item_status":{"name":"已关闭"}}}`, "", "已关闭"},
		{"status field", `{"work_item_attribute":{"work_item_status":null},"work_item_fields":[
			{"key":"name","value":"Other field"},
			{"key":"work_item_status","value":{"key":"REOPENED","name":"重新打开"}}
		]}`, "REOPENED", "重新打开"},
		{"label list", `{"work_item_fields":[{"key":"work_item_status",
			"value":{"key_label_value_list":[{"key":"CLOSED","label":"已关闭"}]}}]}`, "CLOSED", "已关闭"},
		{"plain status", `{"work_item_fields":[{"key":"work_item_status","value":"RESOLVED"}]}`, "RESOLVED", "RESOLVED"},
	} {
		t.Run(tc.test, func(t *testing.T) {
			client := readFixtureClient(t, readFixture{"workitem", "get", params, tc.data})
			key, name, err := client.GetBugStatus(t.Context(), item)
			if err != nil || key != tc.key || name != tc.name {
				t.Fatalf("status = %q, %q, %v, want %q, %q", key, name, err, tc.key, tc.name)
			}
		})
	}
}

func TestGetBugStatusErrors(t *testing.T) {
	for _, tc := range []struct{ response, want string }{
		{`{"error":{"message":"permission denied"}}`, "permission denied"},
		{`{"data":[]}`, "decode Meegle bug status"},
		{`{"data":{"work_item_fields":[{"key":"name","value":"CLOSED"}]}}`, "no status"},
	} {
		client := New("", runnerFunc(func(context.Context, string, ...string) ([]byte, []byte, error) {
			return []byte(tc.response), nil, nil
		}))
		key, name, err := client.GetBugStatus(t.Context(), WorkItemRef{ProjectKey: "proj", WorkItemID: "42"})
		if err == nil || !strings.Contains(err.Error(), tc.want) || key != "" || name != "" {
			t.Errorf("status for %s = %q, %q, %v", tc.response, key, name, err)
		}
	}
}

func TestFindStateTransitionID(t *testing.T) {
	const params = `{"project_key":"proj","work_item_id":"42","work_item_type":"issue","user_key":"current_login_user()"}`
	const data = `{"state_key":"OPEN","state_name":"打开","transition":[
		{"id":39731680,"state_key":"RESOLVED","state_name":"已解决"},
		{"id":"t_close","state_key":"CLOSED","state_name":"已关闭"},
		{"id":9007199254740993,"state_key":"REVIEW","state_name":"待验证"}]}`
	for _, tc := range []struct{ key, name, id string }{
		{"resolved", "", "39731680"}, {"", "已关闭", "t_close"}, {"REVIEW", "", "9007199254740993"}, {"OPEN", "打开", ""},
	} {
		client := readFixtureClient(t, readFixture{"workflow", "list-state-transitions", params, data})
		key, id, found, err := client.FindStateTransitionID(t.Context(), WorkItemRef{ProjectKey: "proj", WorkItemID: "42"}, []string{tc.key}, []string{tc.name})
		if err != nil || key != "OPEN" || id != tc.id || found != (tc.id != "") {
			t.Errorf("target %+v = %q, %q, %t, %v", tc, key, id, found, err)
		}
	}
}

func TestCommentAdd(t *testing.T) {
	client := readFixtureClient(t, readFixture{"comment", "add", `{"project_key":"proj","work_item_id":"42","content":"one\ntwo"}`, `null`})
	target := gateway.ResolutionTarget{MeegleProjectKey: "proj", MeegleWorkItemID: "42"}
	if err := gateway.WithCLIResolution(t.Context(), true, target, func(token *gateway.HumanApprovalToken) error {
		return client.CommentAdd(t.Context(), token, WorkItemRef{ProjectKey: "proj", WorkItemID: "42"}, "one\ntwo")
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSystemTokenCannotChooseTransitionIDOrCommentText(t *testing.T) {
	ctx := t.Context()
	item := WorkItemRef{ProjectKey: "proj", WorkItemID: "42"}
	var calls []string
	client := New("", runnerFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		calls = append(calls, args[1])
		if args[1] == "list-state-transitions" {
			return []byte(`{"data":{"state_key":"OPEN","transition":[{"id":"91","state_key":"RESOLVED","state_name":"处理中"}]}}`), nil, nil
		}
		return []byte(`{"data":null}`), nil, nil
	}))
	err := gateway.WithSystemInProgressTransition(item.ProjectKey, item.WorkItemID, func(token *gateway.HumanApprovalToken) error {
		for _, err := range []error{
			client.TransitionState(ctx, token, item, "91"),
			client.Transition(ctx, token, NodeTransitionRequest{WorkItemRef: item, NodeID: "finish", Action: "confirm"}),
			client.Update(ctx, token, item, []FieldUpdate{{FieldKey: "field", FieldValue: "value"}}),
			client.CommentAdd(ctx, token, item, "已解决：done"),
			client.CommentAdd(ctx, token, WorkItemRef{ProjectKey: "other", WorkItemID: "42"}, StartComment),
		} {
			if !errors.Is(err, gateway.ErrHumanApprovalRequired) {
				t.Fatalf("system token allowed an unrelated write: %v", err)
			}
		}
		if changed, err := client.TransitionInProgress(ctx, token, item); changed || err == nil {
			t.Fatalf("accepted a conflicting terminal state: %t, %v", changed, err)
		}
		return nil
	})
	if err != nil || !slices.Equal(calls, []string{"list-state-transitions"}) {
		t.Fatalf("system token issued unexpected commands %v, %v", calls, err)
	}
}

func TestWriteCommandsRequireApprovalAndSerializeParameters(t *testing.T) {
	ctx := context.Background()
	item := WorkItemRef{ProjectKey: "proj", WorkItemID: "42"}
	target := gateway.ResolutionTarget{MeegleProjectKey: item.ProjectKey, MeegleWorkItemID: item.WorkItemID}
	node := NodeTransitionRequest{WorkItemRef: item, NodeID: "verify", Action: "confirm"}
	fields := []FieldUpdate{{FieldKey: "field_3329ac", FieldValue: "Root cause"}, {FieldKey: "field_9d1ca1", FieldValue: "Fixed\nverified"}}
	calls := 0
	client := New("meegle", runnerFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
		calls++
		switch calls {
		case 1:
			assertCommand(t, binary, args, "workflow", "transition-state", `{"project_key":"proj","work_item_id":"42","transition_id":"resolved"}`)
		case 2:
			assertCommand(t, binary, args, "workitem", "update", `{"project_key":"proj","work_item_id":"42","fields":[{"field_key":"field_3329ac","field_value":"Root cause"},{"field_key":"field_9d1ca1","field_value":"Fixed\nverified"}]}`)
		case 3:
			assertCommand(t, binary, args, "workflow", "transition", `{"project_key":"proj","work_item_id":"42","node_id":"verify","action":"confirm"}`)
		default:
			t.Fatal("unapproved extra CLI command")
		}
		return []byte(`{"data":null,"error":null,"meta":{}}`), nil, nil
	}))
	for _, err := range []error{
		client.TransitionState(ctx, nil, item, "resolved"),
		client.Transition(ctx, nil, node),
		client.Update(ctx, nil, item, fields),
		client.CommentAdd(ctx, nil, item, StartComment),
	} {
		if !errors.Is(err, gateway.ErrHumanApprovalRequired) {
			t.Fatalf("unauthorized write got %v", err)
		}
	}
	if calls != 0 {
		t.Fatalf("ran %d commands without approval", calls)
	}
	if err := gateway.WithCLIResolution(ctx, true, target, func(token *gateway.HumanApprovalToken) error {
		if err := client.Update(ctx, token, WorkItemRef{ProjectKey: "proj", WorkItemID: "wrong"}, fields); !errors.Is(err, gateway.ErrHumanApprovalRequired) {
			t.Fatalf("unapproved work item got %v", err)
		}
		if err := client.TransitionState(ctx, token, item, "resolved"); err != nil {
			return err
		}
		if err := client.Transition(ctx, token, node); !errors.Is(err, gateway.ErrHumanApprovalRequired) {
			t.Fatalf("second transition got %v", err)
		}
		return client.Update(ctx, token, item, fields)
	}); err != nil {
		t.Fatal(err)
	}
	if err := gateway.WithCLIResolution(ctx, true, target, func(token *gateway.HumanApprovalToken) error {
		return client.Transition(ctx, token, node)
	}); err != nil || calls != 3 {
		t.Fatalf("node transition err=%v, commands=%d", err, calls)
	}
}

func TestWriteSurfacesEnvelopeErrorAndDoesNotReplay(t *testing.T) {
	ctx := context.Background()
	item := WorkItemRef{ProjectKey: "proj", WorkItemID: "42"}
	calls := 0
	client := New("", runnerFunc(func(context.Context, string, ...string) ([]byte, []byte, error) {
		calls++
		return []byte(`{"data":null,"error":{"message":"transition forbidden"}}`), nil, nil
	}))
	err := gateway.WithCLIResolution(ctx, true, gateway.ResolutionTarget{MeegleProjectKey: "proj", MeegleWorkItemID: "42"}, func(token *gateway.HumanApprovalToken) error {
		first := client.TransitionState(ctx, token, item, "resolved")
		if retry := client.TransitionState(ctx, token, item, "resolved"); !errors.Is(retry, gateway.ErrHumanApprovalRequired) {
			t.Fatalf("replayed transition got %v", retry)
		}
		return first
	})
	if err == nil || !strings.Contains(err.Error(), "transition forbidden") || calls != 1 {
		t.Fatalf("transition err=%v, commands=%d", err, calls)
	}
}

func assertCommand(t *testing.T, binary string, args []string, resource, command, params string) {
	t.Helper()
	want := []string{resource, command, "--format", "json", "--envelope", "--params"}
	if binary != "meegle" || len(args) != len(want)+1 || !slices.Equal(args[:len(want)], want) {
		t.Fatalf("unexpected CLI command: %q %q", binary, args)
	}
	var gotParams, wantParams any
	if err := json.Unmarshal([]byte(args[len(want)]), &gotParams); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(params), &wantParams); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotParams, wantParams) {
		t.Fatalf("got params %s, want %s", args[len(want)], params)
	}
}

func TestIsWorkItemNotFound(t *testing.T) {
	for _, tc := range []struct {
		message string
		want    bool
	}{
		{"error=WorkItemNotFound,message=work item 7217479043 was not found.,retriable=false", true},
		{`{"code":"WorkItemNotFound","retryable": false}`, true},
		{"work item 42 was not found. retryable=false", true},
		{"WorkItemNotFound", false},
		{"WorkItemNotFound retryable=true", false},
		{"WorkItemNotFound retryable=false retriable=true", false},
		{"auth token was not found, retriable=false", false},
		{"HTTP 503 service unavailable", false},
		{"429 rate limit retryable=true", false},
		{"timeout", false},
	} {
		if got := IsWorkItemNotFound(errors.New(tc.message)); got != tc.want {
			t.Errorf("IsWorkItemNotFound(%q) = %v, want %v", tc.message, got, tc.want)
		}
	}
}
