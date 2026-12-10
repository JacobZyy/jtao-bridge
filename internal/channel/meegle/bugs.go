package meegle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	stdout, stderr, err := c.runner.Run(ctx, c.binary, "auth", "status", "--format", "json")
	if err != nil {
		if detail := strings.TrimSpace(string(stderr)); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		return AuthStatus{}, fmt.Errorf("meegle auth status: %w", err)
	}
	var status AuthStatus
	if err := json.Unmarshal(stdout, &status); err != nil {
		return AuthStatus{}, fmt.Errorf("decode Meegle auth status: %w", err)
	}
	return status, nil
}

const mqlPageSize = 50

func (c *Client) ListBugs(ctx context.Context, projectKey, workItemType string) ([]Bug, error) {
	if workItemType == "" {
		workItemType = "issue"
	}
	if strings.ContainsAny(projectKey+workItemType, "`\r\n") {
		return nil, errors.New("Meegle project key and bug type must be MQL identifiers")
	}
	query := fmt.Sprintf("SELECT `work_item_id`, `name`, `description`, `owner` FROM `%s`.`%s` WHERE `archiving_date` IS NULL", projectKey, workItemType)
	data, err := c.Query(ctx, QueryRequest{ProjectKey: projectKey, MQL: query})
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
	if len(result.List) == 0 {
		return bugs, nil
	}
	count := result.List[0].Count
	for page := 2; (page-1)*mqlPageSize < count; page++ {
		if result.SessionID == "" {
			return nil, errors.New("Meegle query omitted the pagination session")
		}
		data, err := c.Query(ctx, QueryRequest{
			ProjectKey: projectKey, SessionID: result.SessionID,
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
	return bugs, nil
}

func decodeBugs(data json.RawMessage) ([]Bug, error) {
	// Rows can be nested beneath group data on the first page and beneath
	// the paginated group on later pages. The SELECT controls the row fields.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var page any
	if err := decoder.Decode(&page); err != nil {
		return nil, fmt.Errorf("decode Meegle bug rows: %w", err)
	}
	var bugs []Bug
	if err := collectBugs(page, &bugs); err != nil {
		return nil, err
	}
	return bugs, nil
}

func collectBugs(value any, bugs *[]Bug) error {
	switch value := value.(type) {
	case map[string]any:
		if rawID, ok := value["work_item_id"]; ok {
			id, title := stringValue(rawID), stringValue(value["name"])
			if id == "" || strings.TrimSpace(title) == "" {
				return errors.New("Meegle bug row has no work item ID or name")
			}
			*bugs = append(*bugs, Bug{
				ID: id, Title: title, Description: stringValue(value["description"]),
				Reporter: stringValue(value["owner"]), URL: stringValue(value["url"]),
			})
			return nil
		}
		for _, child := range value {
			if err := collectBugs(child, bugs); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range value {
			if err := collectBugs(child, bugs); err != nil {
				return err
			}
		}
	}
	return nil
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
