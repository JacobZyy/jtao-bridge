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
		{"workitem", "meta-fields", `{"project_key":"proj","work_item_type":"issue","field_keys":["resolution_reason"],"page_num":1}`, func(c *Client) (json.RawMessage, error) {
			return c.MetaFields(ctx, MetaFieldsRequest{ProjectKey: "proj", WorkItemType: "issue", FieldKeys: []string{"resolution_reason"}, PageNum: 1})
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

func TestWriteCommandsRequireApprovalAndSerializeParameters(t *testing.T) {
	ctx := context.Background()
	item := WorkItemRef{ProjectKey: "proj", WorkItemID: "42"}
	target := gateway.ResolutionTarget{MeegleProjectKey: item.ProjectKey, MeegleWorkItemID: item.WorkItemID}
	node := NodeTransitionRequest{WorkItemRef: item, NodeID: "verify", Action: "confirm"}
	fields := []FieldUpdate{{FieldKey: "resolution_reason", FieldValue: "Fixed\nverified"}}
	calls := 0
	client := New("meegle", runnerFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
		calls++
		switch calls {
		case 1:
			assertCommand(t, binary, args, "workflow", "transition-state", `{"project_key":"proj","work_item_id":"42","transition_id":"resolved"}`)
		case 2:
			assertCommand(t, binary, args, "workitem", "update", `{"project_key":"proj","work_item_id":"42","fields":[{"field_key":"resolution_reason","field_value":"Fixed\nverified"}]}`)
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
