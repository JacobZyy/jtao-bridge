package meegle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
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
	projects map[string]*metadataEntry
}

// InvalidateIssueMetadata forces the next full schema lookup to reload this project.
func (c *Client) InvalidateIssueMetadata(projectKey string) {
	c.metadata.mu.Lock()
	defer c.metadata.mu.Unlock()
	delete(c.metadata.projects, projectKey)
}

func (c *Client) issueMetadata(ctx context.Context, projectKey string, keys []string) (map[string]fieldMetadata, error) {
	if keys != nil {
		return c.fetchIssueMetadata(ctx, projectKey, keys)
	}
	cache := &c.metadata
	cache.mu.Lock()
	if cache.projects == nil {
		cache.projects = make(map[string]*metadataEntry)
	}
	entry := cache.projects[projectKey]
	if entry != nil && time.Now().Before(entry.expires) {
		cache.mu.Unlock()
		return entry.fields, nil
	}
	if entry == nil {
		entry = &metadataEntry{}
		cache.projects[projectKey] = entry
	}
	cache.mu.Unlock()
	fields, err := c.fetchIssueMetadata(ctx, projectKey, nil)
	if err != nil {
		return nil, err
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	// A request started before invalidation must not restore stale fields.
	if cache.projects[projectKey] == entry {
		cache.projects[projectKey] = &metadataEntry{fields, time.Now().Add(15 * time.Minute)}
	}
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

// ResolveTextFields identifies the two confirmed values independently of form order.
type ResolveTextFields struct {
	RootCause, Solution ResolveFieldSpec
}

var (
	ErrMissingResolveTextFields = errors.New("rootCause and solution multi-text fields required")
	causeLabels                 = []*regexp.Regexp{
		regexp.MustCompile(`(?i)缺陷产生原因|缺陷原因|bug原因|(^|[^a-z])root[ _-]*cause([^a-z]|$)`),
		regexp.MustCompile(`原因`),
	}
	solutionLabels = []*regexp.Regexp{
		regexp.MustCompile(`(?i)解决方案|处理方案|(^|[^a-z])solution([^a-z]|$)`),
		regexp.MustCompile(`方案`),
	}
)

func resolveTextField(fields []ResolveFieldSpec, labels []*regexp.Regexp) (ResolveFieldSpec, error) {
	for _, label := range labels {
		var match ResolveFieldSpec
		for _, field := range fields {
			if field.FieldType != "multi-text" || field.FieldKey == "" {
				continue
			}
			name := field.FieldName + " " + field.FieldKey
			if !label.MatchString(name) {
				continue
			}
			if match.FieldKey != "" {
				return ResolveFieldSpec{}, fmt.Errorf("ambiguous resolution text field %q", field.FieldKey)
			}
			match = field
		}
		if match.FieldKey != "" {
			return match, nil
		}
	}
	return ResolveFieldSpec{}, ErrMissingResolveTextFields
}

func IdentifyResolveTextFields(fields []ResolveFieldSpec) (ResolveTextFields, error) {
	var pair ResolveTextFields
	var err error
	pair.RootCause, err = resolveTextField(fields, causeLabels)
	if err != nil {
		return pair, err
	}
	pair.Solution, err = resolveTextField(fields, solutionLabels)
	if err != nil {
		return pair, err
	}
	if pair.RootCause.FieldKey == pair.Solution.FieldKey {
		return pair, fmt.Errorf("distinct rootCause and solution multi-text fields required")
	}
	return pair, nil
}

// ProjectResolveTextFields reads the complete project schema, including fields
// already filled on this issue. Only this pair is shared between cards.
func (c *Client) ProjectResolveTextFields(ctx context.Context, project string) (ResolveTextFields, error) {
	meta, err := c.issueMetadata(ctx, project, nil)
	if err != nil {
		return ResolveTextFields{}, err
	}
	var fields []ResolveFieldSpec
	for _, m := range meta {
		fields = append(fields, ResolveFieldSpec{FieldKey: m.Key, FieldName: m.Name, FieldType: m.Type, Required: true, Options: []FieldOption{}})
	}
	return IdentifyResolveTextFields(fields)
}

func (p ResolveTextFields) WithUnfinished(fields []ResolveFieldSpec) []ResolveFieldSpec {
	var extra []ResolveFieldSpec
	for _, f := range fields {
		switch f.FieldKey {
		case p.RootCause.FieldKey:
			p.RootCause.CurrentValue = f.CurrentValue
		case p.Solution.FieldKey:
			p.Solution.CurrentValue = f.CurrentValue
		default:
			extra = append(extra, f)
		}
	}
	return append([]ResolveFieldSpec{p.RootCause, p.Solution}, extra...)
}

func (f ResolveFieldSpec) Accepts(value string) bool {
	if len(f.Options) == 0 {
		switch f.FieldType {
		case "select", "radio", "tree-select":
			return false
		}
		return true
	}
	var contains func([]FieldOption) bool
	contains = func(options []FieldOption) bool {
		for _, option := range options {
			if len(option.Children) > 0 {
				if contains(option.Children) {
					return true
				}
			} else if option.ID == value {
				return true
			}
		}
		return false
	}
	return contains(f.Options)
}
