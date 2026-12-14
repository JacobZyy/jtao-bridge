package meegle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/channel"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

type Client struct {
	binary string
	runner channel.Runner
}

func New(binary string, runner channel.Runner) *Client {
	if binary == "" {
		binary = "meegle"
	}
	if runner == nil {
		runner = channel.ExecRunner{}
	}
	return &Client{binary: binary, runner: runner}
}

type QueryRequest struct {
	ProjectKey      string      `json:"project_key"`
	MQL             string      `json:"mql,omitempty"`
	SessionID       string      `json:"session_id,omitempty"`
	GroupPagination []GroupPage `json:"group_pagination_list,omitempty"`
}

type GroupPage struct {
	GroupID string `json:"group_id"`
	PageNum int    `json:"page_num"`
}

type WorkItemRef struct {
	ProjectKey string `json:"project_key"`
	WorkItemID string `json:"work_item_id"`
}

type GetRequest struct {
	WorkItemRef
	Fields    []string `json:"fields,omitempty"`
	PageSize  int      `json:"page_size,omitempty"`
	PageToken string   `json:"page_token,omitempty"`
}

type MetaFieldsRequest struct {
	ProjectKey   string   `json:"project_key"`
	WorkItemType string   `json:"work_item_type"`
	FieldKeys    []string `json:"field_keys,omitempty"`
	FieldTypes   []string `json:"field_types,omitempty"`
	FieldQuery   string   `json:"field_query,omitempty"`
	PageNum      int      `json:"page_num,omitempty"`
}

type StateTransitionsRequest struct {
	WorkItemRef
	WorkItemType string `json:"work_item_type,omitempty"`
	UserKey      string `json:"user_key,omitempty"`
}

type NodeTransitionRequest struct {
	WorkItemRef
	NodeID         string `json:"node_id"`
	Action         string `json:"action"`
	RollbackReason string `json:"rollback_reason,omitempty"`
}

type FieldUpdate struct {
	FieldKey   string `json:"field_key"`
	FieldValue string `json:"field_value"`
}

// Read methods return the CLI's data JSON. The schema of custom fields and MQL
// result rows is determined by the project and caller's query.
func (c *Client) Query(ctx context.Context, req QueryRequest) (json.RawMessage, error) {
	return c.call(ctx, "workitem", "query", req)
}

func (c *Client) Get(ctx context.Context, req GetRequest) (json.RawMessage, error) {
	return c.call(ctx, "workitem", "get", req)
}

func (c *Client) MetaFields(ctx context.Context, req MetaFieldsRequest) (json.RawMessage, error) {
	return c.call(ctx, "workitem", "meta-fields", req)
}

func (c *Client) ListStateTransitions(ctx context.Context, req StateTransitionsRequest) (json.RawMessage, error) {
	return c.call(ctx, "workflow", "list-state-transitions", req)
}

func (c *Client) TransitionState(ctx context.Context, approval *gateway.HumanApprovalToken, item WorkItemRef, transitionID string) error {
	if transitionID == "" {
		return errors.New("Meegle state transition ID is required")
	}
	if err := approval.AuthorizeMeegleTransition(item.ProjectKey, item.WorkItemID); err != nil {
		return err
	}
	_, err := c.call(ctx, "workflow", "transition-state", struct {
		WorkItemRef
		TransitionID string `json:"transition_id"`
	}{item, transitionID})
	return err
}

func (c *Client) Transition(ctx context.Context, approval *gateway.HumanApprovalToken, req NodeTransitionRequest) error {
	if req.NodeID == "" || (req.Action != "confirm" && req.Action != "rollback") {
		return errors.New("Meegle node transition requires a node ID and confirm or rollback action")
	}
	if req.Action == "rollback" && strings.TrimSpace(req.RollbackReason) == "" {
		return errors.New("Meegle node rollback requires a reason")
	}
	if err := approval.AuthorizeMeegleTransition(req.ProjectKey, req.WorkItemID); err != nil {
		return err
	}
	_, err := c.call(ctx, "workflow", "transition", req)
	return err
}

func (c *Client) Update(ctx context.Context, approval *gateway.HumanApprovalToken, item WorkItemRef, fields []FieldUpdate) error {
	if len(fields) == 0 {
		return errors.New("Meegle work item update requires fields")
	}
	if err := approval.AuthorizeMeegleUpdate(item.ProjectKey, item.WorkItemID); err != nil {
		return err
	}
	_, err := c.call(ctx, "workitem", "update", struct {
		WorkItemRef
		Fields []FieldUpdate `json:"fields"`
	}{item, fields})
	return err
}

// Local commands such as auth status and url decode return unwrapped JSON.
func (c *Client) localJSON(ctx context.Context, result any, resource, operation string, flags ...string) error {
	args := append([]string{resource, operation}, flags...)
	stdout, stderr, err := c.runner.Run(ctx, c.binary, append(args, "--format", "json")...)
	if err != nil {
		if detail := strings.TrimSpace(string(stderr)); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		return fmt.Errorf("meegle %s %s: %w", resource, operation, err)
	}
	if err := json.Unmarshal(stdout, result); err != nil {
		return fmt.Errorf("decode Meegle %s %s: %w", resource, operation, err)
	}
	return nil
}

func (c *Client) call(ctx context.Context, resource, operation string, params any) (json.RawMessage, error) {
	request, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("encode Meegle %s %s parameters: %w", resource, operation, err)
	}
	stdout, stderr, runErr := c.runner.Run(ctx, c.binary, resource, operation, "--format", "json", "--envelope", "--params", string(request))
	var result struct {
		Data  json.RawMessage `json:"data"`
		Error json.RawMessage `json:"error"`
	}
	decodeErr := json.Unmarshal(stdout, &result)
	if len(result.Error) > 0 && !bytes.Equal(result.Error, []byte("null")) {
		return nil, fmt.Errorf("meegle %s %s failed: %w", resource, operation, errors.Join(runErr, errors.New(string(result.Error))))
	}
	if runErr != nil {
		if detail := strings.TrimSpace(string(stderr)); detail != "" {
			runErr = fmt.Errorf("%w: %s", runErr, detail)
		}
		return nil, fmt.Errorf("meegle %s %s: %w", resource, operation, runErr)
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("decode Meegle %s %s result: %w", resource, operation, decodeErr)
	}
	if result.Data == nil {
		return nil, fmt.Errorf("Meegle %s %s result has no data", resource, operation)
	}
	return result.Data, nil
}
