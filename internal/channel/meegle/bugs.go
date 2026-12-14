package meegle

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

type Bug struct {
	ID          string
	Title       string
	Description string
	Reporter    string
	URL         string
}

type AuthStatus struct {
	Authenticated bool   `json:"authenticated"`
	Host          string `json:"host"`
}

func (c *Client) AuthStatus(ctx context.Context) (AuthStatus, error) {
	var status AuthStatus
	err := c.localJSON(ctx, &status, "auth", "status")
	return status, err
}

const mqlPageSize = 50

type ListBugsOptions struct {
	ProjectKey    string
	SimpleName    string
	WorkItemType  string
	StoryFieldKey string
	StoryName     string
}

func (c *Client) ListBugs(ctx context.Context, projectKey, workItemType string) ([]Bug, error) {
	return c.ListBugsWithOptions(ctx, ListBugsOptions{ProjectKey: projectKey, WorkItemType: workItemType})
}

func (c *Client) ListBugsWithOptions(ctx context.Context, opts ListBugsOptions) ([]Bug, error) {
	if opts.WorkItemType == "" {
		opts.WorkItemType = "issue"
	}
	if !validMQLIdentifier(opts.ProjectKey) || !validMQLIdentifier(opts.WorkItemType) {
		return nil, errors.New("Meegle project key and bug type must be MQL identifiers")
	}
	filter := "`archiving_date` IS NULL"
	if opts.StoryName != "" {
		field := opts.StoryFieldKey
		if field == "" {
			detected, err := c.storyFieldKey(ctx, opts.ProjectKey, opts.WorkItemType)
			if err != nil {
				return nil, err
			}
			field = detected
		}
		if !validMQLIdentifier(field) {
			return nil, errors.New("Meegle story field key must be an MQL identifier")
		}
		// Meegle resolves related work items by exact name.
		filter = fmt.Sprintf("`%s` = %s AND %s", field, mqlString(opts.StoryName), filter)
	}
	query := fmt.Sprintf("SELECT `work_item_id`, `name`, `description`, `owner` FROM `%s`.`%s` WHERE %s", opts.ProjectKey, opts.WorkItemType, filter)
	data, err := c.Query(ctx, QueryRequest{ProjectKey: opts.ProjectKey, MQL: query})
	if err != nil {
		return nil, err
	}
	var result struct {
		SessionID string `json:"session_id"`
		List      []struct {
			Count int `json:"count"`
		} `json:"list"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decode Meegle query page metadata: %w", err)
	}
	bugs, err := decodeBugs(data)
	if err != nil {
		return nil, err
	}
	count := 0
	if len(result.List) > 0 {
		count = result.List[0].Count
	}
	for page := 2; (page-1)*mqlPageSize < count; page++ {
		if result.SessionID == "" {
			return nil, errors.New("Meegle query omitted the pagination session")
		}
		data, err := c.Query(ctx, QueryRequest{
			ProjectKey: opts.ProjectKey, SessionID: result.SessionID,
			GroupPagination: []GroupPage{{GroupID: "1", PageNum: page}},
		})
		if err != nil {
			return nil, err
		}
		items, err := decodeBugs(data)
		if err != nil {
			return nil, err
		}
		bugs = append(bugs, items...)
	}
	if len(bugs) < count {
		return nil, fmt.Errorf("Meegle returned %d of %d expected bugs", len(bugs), count)
	}
	for i := range bugs {
		if bugs[i].URL == "" {
			bugs[i].URL = workItemURL(opts.SimpleName, opts.WorkItemType, bugs[i].ID)
		}
	}
	return bugs, nil
}

func (c *Client) storyFieldKey(ctx context.Context, projectKey, workItemType string) (string, error) {
	req := MetaFieldsRequest{
		ProjectKey: projectKey, WorkItemType: workItemType, PageNum: 1,
		FieldTypes: []string{"workitem_related_select", "workitem_related_multi_select"},
	}
	for {
		data, err := c.MetaFields(ctx, req)
		if err != nil {
			return "", err
		}
		var result struct {
			List []struct {
				Key     string `json:"field_key"`
				Related []struct {
					WorkItemType string `json:"work_item_type"`
				} `json:"related_work_item_info"`
			} `json:"list"`
			Pagination struct {
				HasMore bool `json:"has_more"`
			} `json:"pagination"`
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return "", fmt.Errorf("decode Meegle story relation fields: %w", err)
		}
		for _, field := range result.List {
			for _, related := range field.Related {
				if field.Key != "" && related.WorkItemType == "story" {
					return field.Key, nil
				}
			}
		}
		if !result.Pagination.HasMore {
			return "_field_linked_story", nil
		}
		req.PageNum++
	}
}

func workItemURL(simpleName, workItemType, id string) string {
	if simpleName == "" || id == "" {
		return ""
	}
	return fmt.Sprintf("https://project.feishu.cn/%s/%s/detail/%s", url.PathEscape(simpleName), url.PathEscape(workItemType), url.PathEscape(id))
}

func validMQLIdentifier(value string) bool {
	return value != "" && !strings.ContainsAny(value, "`\\\r\n")
}

var mqlStringEscapes = strings.NewReplacer(`\`, `\\`, "'", "''")

func mqlString(value string) string {
	return "'" + mqlStringEscapes.Replace(value) + "'"
}

func decodeBugs(data json.RawMessage) ([]Bug, error) {
	rows, err := decodeQueryRows(data)
	if err != nil {
		return nil, err
	}
	var bugs []Bug
	for _, row := range rows {
		bugs = append(bugs, Bug{
			ID: row.text("work_item_id"), Title: row.text("name"), Description: row.text("description"),
			Reporter: row.text("owner"), URL: row.text("url"),
		})
	}
	return bugs, nil
}

type queryRow map[string]any

func (row queryRow) text(key string) string {
	return stringValue(row[key])
}

func decodeQueryRows(data json.RawMessage) ([]queryRow, error) {
	// Rows can be nested beneath group data on the first page and beneath
	// the paginated group on later pages. The SELECT controls the row fields.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var page any
	if err := decoder.Decode(&page); err != nil {
		return nil, fmt.Errorf("decode Meegle query rows: %w", err)
	}
	var rows []queryRow
	if err := collectQueryRows(page, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func collectQueryRows(value any, rows *[]queryRow) error {
	switch value := value.(type) {
	case map[string]any:
		if wrapped, ok := value["moql_field_list"]; ok {
			fields, ok := wrapped.([]any)
			if !ok {
				return errors.New("Meegle query row has an invalid moql_field_list")
			}
			value = unwrapMQLFields(fields)
		} else if _, flat := value["work_item_id"]; !flat {
			for _, child := range value {
				if err := collectQueryRows(child, rows); err != nil {
					return err
				}
			}
			return nil
		}
		row := queryRow(value)
		if row.text("work_item_id") == "" || strings.TrimSpace(row.text("name")) == "" {
			return errors.New("Meegle query row has no work item ID or name")
		}
		*rows = append(*rows, row)
	case []any:
		for _, child := range value {
			if err := collectQueryRows(child, rows); err != nil {
				return err
			}
		}
	}
	return nil
}

func unwrapMQLFields(fields []any) queryRow {
	row := make(queryRow, len(fields))
	for _, raw := range fields {
		field, _ := raw.(map[string]any)
		key, _ := field["key"].(string)
		value, _ := field["value"].(map[string]any)
		switch {
		case value["long_value"] != nil:
			row[key] = value["long_value"]
		case value["string_value"] != nil:
			row[key] = value["string_value"]
		case value["user_value"] != nil:
			user, _ := value["user_value"].(map[string]any)
			row[key] = cmp.Or(stringValue(user["name_cn"]), stringValue(user["email"]), stringValue(user["user_key"]))
		}
	}
	return row
}

func stringValue(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return value
	case json.Number:
		return value.String()
	default:
		data, _ := json.Marshal(value)
		return string(data)
	}
}
