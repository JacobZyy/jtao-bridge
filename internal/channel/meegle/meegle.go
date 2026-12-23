package meegle

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/channel"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

type Client struct {
	binary   string
	runner   channel.Runner
	metadata issueMetadataCache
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
	// Only transition discovery needs the configured work item type.
	WorkflowType string `json:"-"`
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
	FieldKey   string `json:"fieldKey"`
	FieldValue string `json:"fieldValue"`
}

// Read methods return the CLI's data JSON. The schema of custom fields and MQL
// result rows is determined by the project and caller's query.
func (c *Client) Query(ctx context.Context, req QueryRequest) (json.RawMessage, error) {
	return c.call(ctx, "workitem", "query", req)
}

func (c *Client) Get(ctx context.Context, req GetRequest) (json.RawMessage, error) {
	return c.call(ctx, "workitem", "get", req)
}

func (c *Client) CommentList(ctx context.Context, item WorkItemRef) (json.RawMessage, error) {
	return c.call(ctx, "comment", "list", item)
}

// DownloadAttachment lets the CLI handle the signed download and write destPath.
func (c *Client) DownloadAttachment(ctx context.Context, projectKey, workItemID, fileURL, destPath string) error {
	_, err := c.run(ctx, "attachment", "+download", fileURL,
		"--project-key", projectKey, "--work-item-id", workItemID, "--output", destPath, "--overwrite")
	return err
}

func (c *Client) MetaFields(ctx context.Context, req MetaFieldsRequest) (json.RawMessage, error) {
	return c.call(ctx, "workitem", "meta-fields", req)
}

func (c *Client) ListStateTransitions(ctx context.Context, req StateTransitionsRequest) (json.RawMessage, error) {
	return c.call(ctx, "workflow", "list-state-transitions", req)
}

func (c *Client) FindStateTransitionID(ctx context.Context, item WorkItemRef, targetKeys, targetNames []string) (currentStateKey, transitionID string, found bool, err error) {
	data, err := c.ListStateTransitions(ctx, StateTransitionsRequest{
		WorkItemRef: item, WorkItemType: cmp.Or(item.WorkflowType, "issue"), UserKey: "current_login_user()",
	})
	if err != nil {
		return "", "", false, err
	}
	type transition struct {
		ID   any    `json:"id"`
		Key  string `json:"state_key"`
		Name string `json:"state_name"`
		// Older CLI versions return an array or list of transition_id entries.
		LegacyID     any    `json:"transition_id"`
		ToStatusName string `json:"to_status_name"`
		StatusName   string `json:"status_name"`
		ToStatus     struct {
			Name  string `json:"name"`
			Label string `json:"label"`
			Key   string `json:"key"`
		} `json:"to_status"`
	}
	var state struct {
		Key         string       `json:"state_key"`
		Name        string       `json:"state_name"`
		Transitions []transition `json:"transition"`
		List        []transition `json:"list"`
		Legacy      []transition `json:"transitions"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		err = decoder.Decode(&state.Transitions)
	} else {
		err = decoder.Decode(&state)
	}
	if err != nil {
		return "", "", false, fmt.Errorf("decode Meegle state transitions: %w", err)
	}
	matches := func(targets []string, value string) bool {
		value = strings.TrimSpace(value)
		return value != "" && slices.ContainsFunc(targets, func(target string) bool {
			return strings.EqualFold(value, strings.TrimSpace(target))
		})
	}
	currentStateKey = cmp.Or(strings.TrimSpace(state.Key), strings.TrimSpace(state.Name))
	terminalTarget := slices.ContainsFunc(slices.Concat(targetKeys, targetNames), func(s string) bool {
		return IsTerminalStatus(s, "")
	})
	for _, candidate := range slices.Concat(state.Transitions, state.List, state.Legacy) {
		key := cmp.Or(candidate.Key, candidate.ToStatus.Key)
		name := cmp.Or(candidate.Name, candidate.ToStatusName, candidate.ToStatus.Name, candidate.ToStatus.Label, candidate.StatusName)
		if !matches(targetKeys, key) && !matches(targetNames, name) && !matches(targetKeys, name) {
			continue
		}
		// Never allow a localized label to redirect a start operation to a terminal state.
		if IsTerminalStatus(key, name) && !terminalTarget {
			continue
		}
		id := cmp.Or(scalarText(candidate.ID), scalarText(candidate.LegacyID))
		if id == "" {
			continue
		}
		if transitionID != "" && transitionID != id {
			return currentStateKey, "", false, nil
		}
		transitionID = id
	}
	return currentStateKey, transitionID, transitionID != "", nil
}

const StartComment = "已接手处理中"

func (c *Client) CommentAdd(ctx context.Context, approval *gateway.HumanApprovalToken, item WorkItemRef, content string) error {
	if approval.IsSystemInProgress() && content != StartComment {
		return gateway.ErrHumanApprovalRequired
	}
	if err := approval.AuthorizeMeegleComment(item.ProjectKey, item.WorkItemID); err != nil {
		return err
	}
	_, err := c.call(ctx, "comment", "add", struct {
		WorkItemRef
		Content string `json:"content"`
	}{item, content})
	return err
}

func (c *Client) TransitionState(ctx context.Context, approval *gateway.HumanApprovalToken, item WorkItemRef, transitionID string) error {
	if transitionID == "" {
		return errors.New("Meegle state transition ID is required")
	}
	if err := approval.AuthorizeMeegleTransition(item.ProjectKey, item.WorkItemID); err != nil {
		return err
	}
	return c.transitionState(ctx, item, transitionID)
}

// TransitionInProgress never accepts a caller-supplied transition ID. Only
// IDs discovered for this work item and destination can use a system token.
func (c *Client) TransitionInProgress(ctx context.Context, approval *gateway.HumanApprovalToken, item WorkItemRef) (bool, error) {
	if err := approval.AuthorizeMeegleInProgress(item.ProjectKey, item.WorkItemID); err != nil {
		return false, err
	}
	current, id, found, err := c.FindStateTransitionID(ctx, item, []string{"IN PROGRESS", "IN_PROGRESS"}, []string{"处理中"})
	if err != nil {
		return false, fmt.Errorf("discover Meegle IN PROGRESS transition: %w", err)
	}
	switch strings.ToUpper(strings.TrimSpace(current)) {
	case "IN PROGRESS", "IN_PROGRESS", "处理中":
		return false, nil
	}
	if !found {
		return false, errors.New("no unique Meegle IN PROGRESS transition found")
	}
	if err := c.transitionState(ctx, item, id); err != nil {
		return false, fmt.Errorf("transition Meegle work item to IN PROGRESS: %w", err)
	}
	return true, nil
}

func (c *Client) transitionState(ctx context.Context, item WorkItemRef, transitionID string) error {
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

func ValidateFieldUpdates(fields []FieldUpdate) error {
	seen := make(map[string]bool, len(fields))
	for _, field := range fields {
		key := strings.TrimSpace(field.FieldKey)
		if key == "" || seen[key] || strings.TrimSpace(field.FieldValue) == "" {
			return fmt.Errorf("invalid or duplicate field %q", key)
		}
		seen[key] = true
	}
	return nil
}

func (c *Client) Update(ctx context.Context, approval *gateway.HumanApprovalToken, item WorkItemRef, fields []FieldUpdate) error {
	if len(fields) == 0 {
		return errors.New("Meegle work item update requires fields")
	}
	if err := ValidateFieldUpdates(fields); err != nil {
		return err
	}
	if err := approval.AuthorizeMeegleUpdate(item.ProjectKey, item.WorkItemID); err != nil {
		return err
	}
	// The CLI expects snake_case even though the resolution API uses camelCase.
	type cliFieldUpdate struct {
		FieldKey   string `json:"field_key"`
		FieldValue string `json:"field_value"`
	}
	updates := make([]cliFieldUpdate, len(fields))
	for i, field := range fields {
		updates[i] = cliFieldUpdate(field)
	}
	_, err := c.call(ctx, "workitem", "update", struct {
		WorkItemRef
		Fields []cliFieldUpdate `json:"fields"`
	}{item, updates})
	return err
}

func (c *Client) run(ctx context.Context, resource, operation string, args ...string) ([]byte, error) {
	stdout, stderr, err := c.runner.Run(ctx, c.binary, append([]string{resource, operation}, args...)...)
	if err != nil {
		if detail := strings.TrimSpace(string(stderr)); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		return nil, fmt.Errorf("meegle %s %s: %w", resource, operation, err)
	}
	return stdout, nil
}

// Local commands such as auth status and url decode return unwrapped JSON.
func (c *Client) localJSON(ctx context.Context, result any, resource, operation string, flags ...string) error {
	stdout, err := c.run(ctx, resource, operation, append(flags, "--format", "json")...)
	if err != nil {
		return err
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
	return c.envelope(ctx, resource, operation, "--format", "json", "--envelope", "--params", string(request))
}

func (c *Client) readIssue(ctx context.Context, resource, operation, projectKey, workItemID string, flags ...string) (json.RawMessage, error) {
	item := []string{"--project-key", projectKey, "--work-item-id", workItemID}
	flags = append(flags, "--format", "json", "--envelope")
	args := append(item, "--work-item-type-key", "issue")
	data, err := c.envelope(ctx, resource, operation, append(args, flags...)...)
	// Some CLI versions infer the type from the ID and reject the type flag locally.
	if err != nil && strings.Contains(err.Error(), "unknown flag: --work-item-type-key") {
		return c.envelope(ctx, resource, operation, append(item, flags...)...)
	}
	return data, err
}

func (c *Client) envelope(ctx context.Context, resource, operation string, args ...string) (json.RawMessage, error) {
	stdout, stderr, runErr := c.runner.Run(ctx, c.binary, append([]string{resource, operation}, args...)...)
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
