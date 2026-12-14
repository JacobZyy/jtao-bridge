package meegle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
)

type WorkItemDetail struct {
	WorkItemID       string         `json:"workItemId"`
	ProjectKey       string         `json:"projectKey"`
	StatusKey        string         `json:"statusKey"`
	StatusName       string         `json:"statusName"`
	Reporter         UserInfo       `json:"reporter"`
	Operators        []UserInfo     `json:"operators"`
	CurrentOperators []UserInfo     `json:"currentOperators"`
	LinkedStoryID    string         `json:"linkedStoryId"`
	LinkedStoryName  string         `json:"linkedStoryName"`
	CleanDescription string         `json:"cleanDescription"`
	ImageURLs        []string       `json:"imageUrls"`
	DisplayFields    []DisplayField `json:"displayFields"`
	Comments         []CommentItem  `json:"comments"`
}

type DisplayField struct {
	FieldKey  string `json:"fieldKey"`
	FieldName string `json:"fieldName"`
	FieldType string `json:"fieldType"`
	ValueText string `json:"valueText"`
}

func (c *Client) GetWorkItemDetail(ctx context.Context, projectKey, workItemID string) (WorkItemDetail, error) {
	item, err := c.getAllFields(ctx, WorkItemRef{ProjectKey: projectKey, WorkItemID: workItemID})
	if err != nil {
		return WorkItemDetail{}, err
	}
	snapshot, err := item.snapshot()
	if err != nil {
		return WorkItemDetail{}, err
	}
	metadata, err := c.issueMetadata(ctx, projectKey, nil)
	if err != nil {
		return WorkItemDetail{}, err
	}
	comments, err := c.ListComments(ctx, projectKey, workItemID)
	if err != nil {
		return WorkItemDetail{}, err
	}
	description := cmp.Or(richText(item.value("description")), richText(item.Attribute["description"]))
	text, images := SplitDescription(description)
	detail := WorkItemDetail{
		WorkItemID: workItemID, ProjectKey: projectKey,
		StatusKey: snapshot.StatusKey, StatusName: snapshot.StatusName,
		Reporter: snapshot.Reporter, Operators: snapshot.RoleOperators, CurrentOperators: snapshot.CurrentStatusOperators,
		LinkedStoryID: snapshot.LinkedStoryID, LinkedStoryName: snapshot.LinkedStoryName,
		CleanDescription: text, ImageURLs: images, Comments: comments, DisplayFields: []DisplayField{},
	}
	seen := make(map[string]bool)
	for _, field := range item.Fields {
		switch field.Key {
		case "", "description", "work_item_status", "current_status_operator", "_field_linked_story":
			continue
		}
		meta := metadata[field.Key]
		value := displayValue(field.Value, meta.Options)
		if value == "" || seen[field.Key] {
			continue
		}
		seen[field.Key] = true
		detail.DisplayFields = append(detail.DisplayFields, DisplayField{
			FieldKey: field.Key, FieldName: cmp.Or(meta.Name, field.Name, field.Key),
			FieldType: cmp.Or(meta.Type, field.Type), ValueText: value,
		})
	}
	return detail, nil
}

func (c *Client) getAllFields(ctx context.Context, ref WorkItemRef) (workItemData, error) {
	req := GetRequest{WorkItemRef: ref, Fields: []string{"_all"}}
	var item workItemData
	seen := make(map[string]bool)
	for {
		data, err := c.Get(ctx, req)
		if err != nil && req.PageToken == "" && rejectsAllFields(err) {
			// Keep the same work item and let older versions select their default fields.
			req.Fields = nil
			data, err = c.Get(ctx, req)
		}
		if err != nil {
			return workItemData{}, err
		}
		page, err := decodeWorkItem(data)
		if err != nil {
			return workItemData{}, fmt.Errorf("decode Meegle work item detail: %w", err)
		}
		if req.PageToken == "" {
			item = page
		} else {
			item.Fields = append(item.Fields, page.Fields...)
		}
		if req.Fields == nil || page.NextPageToken == "" {
			return item, nil
		}
		if seen[page.NextPageToken] {
			return workItemData{}, errors.New("Meegle repeated a work item field page token")
		}
		req.PageToken = page.NextPageToken
		seen[req.PageToken] = true
	}
}

func rejectsAllFields(err error) bool {
	message := strings.ToLower(err.Error())
	if !strings.Contains(message, "_all") {
		return strings.Contains(message, "unknown flag: --fields") ||
			strings.Contains(message, "unsupported fields") || strings.Contains(message, "fields not supported")
	}
	for _, reason := range []string{"invalid", "unknown", "not found", "does not exist", "not supported", "unsupported", "rejected", "不支持", "不存在"} {
		if strings.Contains(message, reason) {
			return true
		}
	}
	return false
}

func displayValue(value any, options []metaOption) string {
	switch v := value.(type) {
	case nil:
		return ""
	case []any:
		var values []string
		for _, element := range v {
			if text := displayValue(element, options); text != "" {
				values = append(values, text)
			}
		}
		return strings.Join(values, "、")
	case map[string]any:
		if label := firstText(v, "label", "option_name", "name", "name_cn", "name_en", "text", "email"); label != "" {
			return label
		}
		if v["value"] != nil {
			return displayValue(v["value"], options)
		}
		value = firstText(v, "option_id", "id", "key", "string_value", "long_value")
	}
	text := strings.TrimSpace(stringValue(value))
	if text == "" {
		return ""
	}
	return cmp.Or(optionLabel(options, text), text)
}

func optionLabel(options []metaOption, id string) string {
	for _, option := range options {
		if scalarText(option.ID) == id {
			return option.Name
		}
		if name := optionLabel(option.Children, id); name != "" {
			return name
		}
	}
	return ""
}
