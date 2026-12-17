package meegle

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

type StateRequiredItem struct {
	Class        string `json:"class"`
	FieldTypeKey string `json:"field_type_key"`
	Finished     bool   `json:"finished"`
	Key          string `json:"key"`
	CurrentValue any    `json:"current_value"`
	Value        any    `json:"value"`
}

type ResolveFieldSpec struct {
	FieldKey     string        `json:"fieldKey"`
	FieldName    string        `json:"fieldName"`
	FieldType    string        `json:"fieldType"`
	Required     bool          `json:"required"`
	CurrentValue string        `json:"currentValue"`
	Options      []FieldOption `json:"options"`
}

type FieldOption struct {
	ID       string        `json:"id"`
	Label    string        `json:"label"`
	Children []FieldOption `json:"children"`
}

func (c *Client) ListStateRequired(ctx context.Context, projectKey, workItemID, stateKey string) ([]StateRequiredItem, error) {
	data, err := c.readIssue(ctx, "workflow", "list-state-required", projectKey, workItemID,
		"--state-key", stateKey, "--mode", "unfinished")
	if err != nil {
		return nil, err
	}
	var result struct {
		Items []StateRequiredItem `json:"form_items"`
	}
	if err := decodeData(data, &result); err != nil {
		return nil, fmt.Errorf("decode Meegle state requirements: %w", err)
	}
	return result.Items, nil
}

func (c *Client) ListUnfinishedResolveFields(ctx context.Context, projectKey, workItemID, stateKey string) ([]ResolveFieldSpec, error) {
	items, err := c.ListStateRequired(ctx, projectKey, workItemID, stateKey)
	if err != nil {
		return nil, err
	}
	fields := []ResolveFieldSpec{}
	var keys []string
	seen := make(map[string]bool)
	for _, item := range items {
		key := strings.TrimSpace(item.Key)
		if item.Finished || key == "" || seen[key] || (item.Class != "" && !strings.Contains(strings.ToLower(item.Class), "field")) {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
		fields = append(fields, ResolveFieldSpec{
			FieldKey: key, FieldType: item.FieldTypeKey, Required: true,
			CurrentValue: cmp.Or(stringValue(item.CurrentValue), stringValue(item.Value)),
		})
	}
	if len(keys) == 0 {
		return fields, nil
	}
	metadata, err := c.issueMetadata(ctx, projectKey, keys)
	if err != nil {
		return nil, err
	}
	for i := range fields {
		field := &fields[i]
		meta := metadata[field.FieldKey]
		field.FieldName = cmp.Or(meta.Name, field.FieldKey)
		field.FieldType = cmp.Or(meta.Type, field.FieldType)
		field.Options = fieldOptions(meta.Options)
	}
	return fields, nil
}

type fieldMetadata struct {
	Key     string       `json:"field_key"`
	Name    string       `json:"field_name"`
	Type    string       `json:"field_type"`
	Options []metaOption `json:"option"`
}

type metaOption struct {
	ID       any          `json:"option_id"`
	Name     string       `json:"option_name"`
	Children []metaOption `json:"children"`
}

func fieldOptions(raw []metaOption) []FieldOption {
	options := make([]FieldOption, 0, len(raw))
	for _, option := range raw {
		options = append(options, FieldOption{
			ID: scalarText(option.ID), Label: option.Name, Children: fieldOptions(option.Children),
		})
	}
	return options
}

type metadataEntry struct {
	fields  map[string]fieldMetadata
	expires time.Time
}
type issueMetadataCache struct {
	mu       sync.Mutex
	projects map[string]metadataEntry
}

func (c *Client) issueMetadata(ctx context.Context, projectKey string, keys []string) (map[string]fieldMetadata, error) {
	if keys != nil {
		return c.fetchIssueMetadata(ctx, projectKey, keys)
	}
	cache := &c.metadata
	cache.mu.Lock()
	entry := cache.projects[projectKey]
	cache.mu.Unlock()
	if time.Now().Before(entry.expires) {
		return entry.fields, nil
	}
	fields, err := c.fetchIssueMetadata(ctx, projectKey, nil)
	if err != nil {
		return nil, err
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.projects == nil {
		cache.projects = make(map[string]metadataEntry)
	}
	cache.projects[projectKey] = metadataEntry{fields, time.Now().Add(15 * time.Minute)}
	return fields, nil
}

func (c *Client) fetchIssueMetadata(ctx context.Context, projectKey string, keys []string) (map[string]fieldMetadata, error) {
	req := MetaFieldsRequest{ProjectKey: projectKey, WorkItemType: "issue", FieldKeys: keys, PageNum: 1}
	fields := make(map[string]fieldMetadata)
	for {
		data, err := c.MetaFields(ctx, req)
		if err != nil {
			return nil, err
		}
		var result struct {
			List       []fieldMetadata `json:"list"`
			Pagination struct {
				HasMore bool `json:"has_more"`
			} `json:"pagination"`
		}
		if err := decodeData(data, &result); err != nil {
			return nil, fmt.Errorf("decode Meegle field metadata: %w", err)
		}
		for _, field := range result.List {
			fields[field.Key] = field
		}
		if !result.Pagination.HasMore || len(result.List) == 0 {
			return fields, nil
		}
		req.PageNum++
	}
}
