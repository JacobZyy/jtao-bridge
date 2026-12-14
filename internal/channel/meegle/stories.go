package meegle

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

type DecodedURL struct {
	URLKind      string `json:"url_kind"`
	Host         string `json:"host"`
	Pathname     string `json:"pathname"`
	SimpleName   string `json:"simple_name"`
	WorkItemType string `json:"work_item_type"`
	WorkItemID   string `json:"work_item_id"`
	Raw          string `json:"raw"`
}

type ProjectInfo struct {
	ProjectKey string `json:"project_key"`
	Name       string `json:"name"`
	SimpleName string `json:"simple_name"`
}

type StoryInfo struct {
	ProjectKey  string
	ProjectName string
	SimpleName  string
	WorkItemID  string
	Name        string
	URL         string
	GroupID     string
	GroupType   string
}

func (p ProjectInfo) Story(id, name string) StoryInfo {
	return StoryInfo{
		ProjectKey: p.ProjectKey, ProjectName: p.Name, SimpleName: p.SimpleName,
		WorkItemID: id, Name: name, URL: workItemURL(p.SimpleName, "story", id),
	}
}

type MyWorkItem struct {
	WorkItemRef
	WorkItemType string
	Name         string
}

func (c *Client) DecodeURL(ctx context.Context, rawURL string) (DecodedURL, error) {
	var decoded DecodedURL
	err := c.localJSON(ctx, &decoded, "url", "decode", "--url", rawURL)
	return decoded, err
}

func (c *Client) SearchProjects(ctx context.Context, query string) ([]ProjectInfo, error) {
	req := struct {
		ProjectKey string `json:"project_key,omitempty"`
		PageNum    int    `json:"page_num"`
	}{ProjectKey: query, PageNum: 1}
	var projects []ProjectInfo
	for {
		data, err := c.call(ctx, "project", "search", req)
		if err != nil {
			return nil, err
		}
		var result struct {
			Projects   []ProjectInfo `json:"projects"`
			Pagination struct {
				HasMore bool `json:"has_more"`
			} `json:"pagination"`
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return nil, fmt.Errorf("decode Meegle projects: %w", err)
		}
		projects = append(projects, result.Projects...)
		if !result.Pagination.HasMore || len(result.Projects) == 0 {
			return projects, nil
		}
		req.PageNum++
	}
}

func (c *Client) GetStory(ctx context.Context, projectKey, workItemID string) (StoryInfo, error) {
	data, err := c.Get(ctx, GetRequest{
		WorkItemRef: WorkItemRef{ProjectKey: projectKey, WorkItemID: workItemID},
		Fields:      []string{"group_type"},
	})
	if err != nil {
		return StoryInfo{}, err
	}
	var result struct {
		Attribute struct {
			WorkItemID   json.Number `json:"work_item_id"`
			WorkItemName string      `json:"work_item_name"`
			Name         string      `json:"name"`
			WorkItemType struct {
				Key string `json:"key"`
			} `json:"work_item_type"`
			Project struct {
				Key        string `json:"key"`
				Name       string `json:"name"`
				SimpleName string `json:"simple_name"`
			} `json:"owned_project"`
		} `json:"work_item_attribute"`
		Fields []struct {
			Key   string          `json:"key"`
			Value json.RawMessage `json:"value"`
		} `json:"work_item_fields"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return StoryInfo{}, fmt.Errorf("decode Meegle story: %w", err)
	}
	attr := result.Attribute
	if key := attr.WorkItemType.Key; key != "" && key != "story" {
		return StoryInfo{}, fmt.Errorf("Meegle work item %q has type %q, expected story", workItemID, key)
	}
	project := ProjectInfo{
		ProjectKey: cmp.Or(attr.Project.Key, projectKey), Name: attr.Project.Name, SimpleName: attr.Project.SimpleName,
	}
	story := project.Story(cmp.Or(attr.WorkItemID.String(), workItemID), cmp.Or(attr.WorkItemName, attr.Name))
	for _, field := range result.Fields {
		switch field.Key {
		case "group_type":
			var group struct {
				ID   string `json:"group_id"`
				Type string `json:"value"`
			}
			if err := json.Unmarshal(field.Value, &group); err != nil {
				return StoryInfo{}, fmt.Errorf("decode Meegle story group_type: %w", err)
			}
			story.GroupID, story.GroupType = group.ID, group.Type
		case "name":
			if story.Name == "" {
				if err := json.Unmarshal(field.Value, &story.Name); err != nil {
					return StoryInfo{}, fmt.Errorf("decode Meegle story name: %w", err)
				}
			}
		}
	}
	return story, nil
}

func (c *Client) ListMyWork(ctx context.Context, action string) ([]MyWorkItem, error) {
	data, err := c.call(ctx, "mywork", "todo", struct {
		Action  string `json:"action"`
		PageNum int    `json:"page_num"`
	}{Action: action, PageNum: 1})
	if err != nil {
		return nil, err
	}
	var result struct {
		List []struct {
			ProjectKey string `json:"project_key"`
			WorkItem   struct {
				ID   json.Number `json:"work_item_id"`
				Type string      `json:"work_item_type_key"`
				Name string      `json:"work_item_name"`
			} `json:"work_item_info"`
		} `json:"list"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decode Meegle my work: %w", err)
	}
	items := make([]MyWorkItem, 0, len(result.List))
	for _, item := range result.List {
		items = append(items, MyWorkItem{
			WorkItemRef:  WorkItemRef{ProjectKey: item.ProjectKey, WorkItemID: item.WorkItem.ID.String()},
			WorkItemType: item.WorkItem.Type, Name: item.WorkItem.Name,
		})
	}
	return items, nil
}

func (c *Client) FindStoryByChatID(ctx context.Context, chatID, chatName string) (StoryInfo, error) {
	if chatID == "" {
		return StoryInfo{}, errors.New("chat ID is required to find a Meegle story")
	}
	var failures []error
	checked := make(map[WorkItemRef]StoryInfo)
	lookup := func(ref WorkItemRef) StoryInfo {
		if story, ok := checked[ref]; ok {
			return story
		}
		story, err := c.GetStory(ctx, ref.ProjectKey, ref.WorkItemID)
		if err != nil {
			failures = append(failures, fmt.Errorf("get Meegle story %s/%s: %w", ref.ProjectKey, ref.WorkItemID, err))
			return StoryInfo{}
		}
		checked[ref] = story
		return story
	}
	items, err := c.ListMyWork(ctx, "todo")
	if err != nil {
		failures = append(failures, err)
	}
	for _, item := range items {
		if item.WorkItemType == "story" && item.ProjectKey != "" && item.WorkItemID != "" {
			if story := lookup(item.WorkItemRef); story.GroupID == chatID {
				return story, nil
			}
		}
	}

	var fallback StoryInfo
	if chatName != "" && ctx.Err() == nil {
		projects, err := c.SearchProjects(ctx, "")
		if err != nil {
			failures = append(failures, err)
		}
		for _, project := range projects {
			refs, err := c.searchStoriesByName(ctx, project.ProjectKey, chatName)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			for _, ref := range refs {
				story := lookup(ref)
				if story.GroupID == chatID {
					return story, nil
				}
				if story.Name == chatName && fallback.WorkItemID == "" {
					fallback = story
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return StoryInfo{}, err
	}
	if fallback.WorkItemID != "" {
		return fallback, nil
	}
	return StoryInfo{}, errors.Join(fmt.Errorf("no Meegle story found for chat %q", chatID), errors.Join(failures...))
}

func (c *Client) searchStoriesByName(ctx context.Context, projectKey, name string) ([]WorkItemRef, error) {
	if !validMQLIdentifier(projectKey) {
		return nil, errors.New("Meegle project key must be an MQL identifier")
	}
	query := fmt.Sprintf("SELECT `work_item_id`, `name` FROM `%s`.`story` WHERE `name` LIKE %s LIMIT 10", projectKey, mqlString("%"+name+"%"))
	data, err := c.Query(ctx, QueryRequest{ProjectKey: projectKey, MQL: query})
	if err != nil {
		return nil, fmt.Errorf("search Meegle stories in %q: %w", projectKey, err)
	}
	rows, err := decodeQueryRows(data)
	if err != nil {
		return nil, err
	}
	refs := make([]WorkItemRef, 0, len(rows))
	for _, row := range rows {
		refs = append(refs, WorkItemRef{ProjectKey: projectKey, WorkItemID: row.text("work_item_id")})
	}
	return refs, nil
}
