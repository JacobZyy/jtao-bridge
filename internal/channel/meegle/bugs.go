package meegle

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

var (
	missingWorkItem = regexp.MustCompile(`(?i)\b(WorkItemNotFound|work item [0-9]+ was not found)\b`)
	retryFlag       = regexp.MustCompile(`(?i)\bretr[iy]able\b"?\s*[:=]\s*"?(true|false)\b`)
)

// IsWorkItemNotFound requires an explicit non-retryable response from workitem get.
// CLI stderr uses retriable=false while JSON envelopes can use "retryable": false.
func IsWorkItemNotFound(err error) bool {
	if err == nil || !missingWorkItem.MatchString(err.Error()) {
		return false
	}
	flags := retryFlag.FindAllStringSubmatch(err.Error(), -1)
	for _, flag := range flags {
		if strings.EqualFold(flag[1], "true") {
			return false
		}
	}
	return len(flags) > 0
}

type Bug struct {
	CurrentStatusOperators []UserInfo
	ID                     string
	Title                  string
	Description            string
	Reporter               string
	URL                    string
	StatusKey              string
	StatusName             string
	LinkedStoryID          string
	LinkedStoryName        string
}

func IsTerminalStatus(statusKey, statusName string) bool {
	for _, value := range []string{statusKey, statusName} {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "resolved", "closed", "systemended", "已解决", "已关闭", "已终止":
			return true
		}
	}
	return false
}

func (c *Client) GetBugStatus(ctx context.Context, item WorkItemRef) (statusKey, statusName string, err error) {
	data, err := c.Get(ctx, GetRequest{WorkItemRef: item})
	if err != nil {
		return "", "", err
	}
	result, err := decodeWorkItem(data)
	if err != nil {
		return "", "", fmt.Errorf("decode Meegle bug status: %w", err)
	}
	return result.status()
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

const (
	mqlPageSize          = 50
	defaultStoryFieldKey = "_field_linked_story"
)

type ListBugsOptions struct {
	ProjectKey         string
	SimpleName         string
	WorkItemType       string
	StoryFieldKey      string
	StoryID            string
	StoryName          string
	OnlyAssignedToMe   bool
	IncludeLinkedStory bool
	IncludeOperators   bool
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
	// Related-item predicates use exact names. Never broaden an ID-only binding.
	if opts.StoryID != "" && opts.StoryName == "" {
		story, err := c.GetStory(ctx, opts.ProjectKey, opts.StoryID)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(story.Name) == "" {
			return nil, errors.New("bound story has no name")
		}
		opts.StoryName = story.Name
	}
	storyField := opts.StoryFieldKey
	if storyField == "" && opts.StoryName != "" {
		detected, err := c.storyFieldKey(ctx, opts.ProjectKey, opts.WorkItemType)
		if err != nil {
			return nil, err
		}
		storyField = detected
	}
	storyField = cmp.Or(storyField, defaultStoryFieldKey)
	if (opts.IncludeLinkedStory || opts.StoryName != "") && !validMQLIdentifier(storyField) {
		return nil, errors.New("Meegle story field key must be an MQL identifier")
	}
	filter := "`archiving_date` IS NULL"
	if opts.StoryName != "" {
		// Meegle resolves related work items by exact name.
		filter = fmt.Sprintf("`%s` = %s AND %s", storyField, mqlString(opts.StoryName), filter)
	}
	if opts.OnlyAssignedToMe {
		filter += " AND array_contains(`current_status_operator`, current_login_user())"
	}
	query := func(includeStory bool) (json.RawMessage, error) {
		fields := "`work_item_id`, `name`, `description`, `owner`, `work_item_status`"
		if opts.IncludeOperators {
			fields += ", `current_status_operator`"
		}
		if includeStory {
			fields += ", `" + storyField + "`"
		}
		mql := fmt.Sprintf("SELECT %s FROM `%s`.`%s` WHERE %s", fields, opts.ProjectKey, opts.WorkItemType, filter)
		return c.Query(ctx, QueryRequest{ProjectKey: opts.ProjectKey, MQL: mql})
	}
	data, err := query(opts.IncludeLinkedStory)
	if err != nil && opts.IncludeLinkedStory && missingStoryField(err, storyField) {
		// Only the projected column is optional. Never broaden a scoped WHERE.
		data, err = query(false)
	}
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
	bugs, err := decodeBugs(data, storyField)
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
		items, err := decodeBugs(data, storyField)
		if err != nil {
			return nil, err
		}
		bugs = append(bugs, items...)
	}
	if count > 0 && opts.IncludeOperators {
		ids := map[string]bool{}
		for _, item := range bugs {
			if ids[item.ID] {
				return nil, fmt.Errorf("duplicate Meegle bug %s across query pages", item.ID)
			}
			ids[item.ID] = true
		}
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

func missingStoryField(err error, storyField string) bool {
	message := strings.ToLower(err.Error())
	// A short key like "story" may also occur inside another field key.
	fieldPattern := `(^|\W)` + regexp.QuoteMeta(strings.ToLower(storyField)) + `(\W|$)`
	matched, _ := regexp.MatchString(fieldPattern, message)
	return matched &&
		(strings.Contains(message, "metadata") || strings.Contains(message, "元数据") ||
			strings.Contains(message, "not found") || strings.Contains(message, "unknown") ||
			strings.Contains(message, "does not exist") || strings.Contains(message, "不存在"))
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
			return "", nil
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

func decodeBugs(data json.RawMessage, storyField string) ([]Bug, error) {
	rows, err := decodeQueryRows(data, "work_item_status", "current_status_operator", storyField)
	if err != nil {
		return nil, err
	}
	var bugs []Bug
	for _, row := range rows {
		statusKey, statusName := bugStatus(row["work_item_status"])
		storyID, storyName := linkedStory(row[storyField])
		bugs = append(bugs, Bug{
			CurrentStatusOperators: operatorUsers(row["current_status_operator"]),
			ID:                     row.text("work_item_id"),
			Title:                  row.text("name"), Description: row.text("description"),
			Reporter: row.text("owner"), URL: row.text("url"),
			StatusKey: statusKey, StatusName: statusName, LinkedStoryID: storyID, LinkedStoryName: storyName,
		})
	}
	return bugs, nil
}

func operatorUsers(value any) []UserInfo {
	switch v := value.(type) {
	case nil:
		return nil
	case []any:
		var result []UserInfo
		for _, entry := range v {
			result = append(result, operatorUsers(entry)...)
		}
		return result
	case map[string]any:
		for _, key := range []string{"user_value_list", "user_values", "users", "user_list", "user_value", "key_label_value_list", "key_label_value", "struct_value"} {
			if nested, ok := v[key]; ok {
				return operatorUsers(nested)
			}
		}
		user := userInfo(v)
		user.Name = cmp.Or(user.Name, firstText(v, "label", "display_name"))
		if user != (UserInfo{}) {
			return []UserInfo{user}
		}
		return nil
	default:
		return users(value)
	}
}

func bugStatus(value any) (string, string) {
	if field, ok := value.(map[string]any); ok {
		if labels, ok := field["key_label_value_list"].([]any); ok && len(labels) > 0 {
			return bugStatus(labels[0])
		}
		if field["key"] != nil || field["name"] != nil || field["label"] != nil {
			return scalarText(field["key"]), cmp.Or(scalarText(field["name"]), scalarText(field["label"]))
		}
	}
	status := scalarText(value)
	return status, status
}

func linkedStory(value any) (string, string) {
	switch field := value.(type) {
	case map[string]any:
		if nested := field["struct_value"]; nested != nil {
			return linkedStory(nested)
		}
		if nested := field["key_label_value"]; nested != nil {
			return linkedStory(nested)
		}
		// A bug stores one linked story. Keep the first relation with an ID.
		if labels, ok := field["key_label_value_list"].([]any); ok {
			for _, label := range labels {
				if id, name := linkedStory(label); id != "" {
					return id, name
				}
			}
		}
		if id := firstText(field, "id", "work_item_id", "key"); id != "" {
			return id, firstText(field, "name", "work_item_name", "label")
		}
		if nested := field["string_value"]; nested != nil {
			return linkedStory(nested)
		}
	case string:
		// Some spaces serialize the related work item as a JSON string.
		if strings.HasPrefix(strings.TrimSpace(field), "{") {
			var object map[string]any
			decoder := json.NewDecoder(strings.NewReader(field))
			decoder.UseNumber()
			if decoder.Decode(&object) != nil {
				return "", ""
			}
			return linkedStory(object)
		}
	}
	return scalarText(value), ""
}

func scalarText(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return v.String()
	case map[string]any:
		if v["long_value"] != nil {
			return scalarText(v["long_value"])
		}
		return scalarText(v["string_value"])
	}
	return ""
}

type queryRow map[string]any

func (row queryRow) text(key string) string {
	return stringValue(row[key])
}

func decodeQueryRows(data json.RawMessage, rawFields ...string) ([]queryRow, error) {
	// Rows can be nested beneath group data on the first page and beneath
	// the paginated group on later pages. The SELECT controls the row fields.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var page any
	if err := decoder.Decode(&page); err != nil {
		return nil, fmt.Errorf("decode Meegle query rows: %w", err)
	}
	var rows []queryRow
	if err := collectQueryRows(page, rawFields, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func collectQueryRows(value any, rawFields []string, rows *[]queryRow) error {
	switch value := value.(type) {
	case map[string]any:
		if wrapped, ok := value["moql_field_list"]; ok {
			fields, ok := wrapped.([]any)
			if !ok {
				return errors.New("Meegle query row has an invalid moql_field_list")
			}
			value = unwrapMQLFields(fields, rawFields)
		} else if _, flat := value["work_item_id"]; !flat {
			for _, child := range value {
				if err := collectQueryRows(child, rawFields, rows); err != nil {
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
			if err := collectQueryRows(child, rawFields, rows); err != nil {
				return err
			}
		}
	}
	return nil
}

func unwrapMQLFields(fields []any, rawFields []string) queryRow {
	row := make(queryRow, len(fields))
	for _, raw := range fields {
		field, _ := raw.(map[string]any)
		key, _ := field["key"].(string)
		if slices.Contains(rawFields, key) {
			row[key] = field["value"]
			continue
		}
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
