package meegle

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
)

type CommentItem struct {
	ID         string `json:"id"`
	AuthorName string `json:"authorName"`
	CreatedAt  string `json:"createdAt"`
	Content    string `json:"content"`
}

func (c *Client) ListComments(ctx context.Context, projectKey, workItemID string) ([]CommentItem, error) {
	item := WorkItemRef{ProjectKey: projectKey, WorkItemID: workItemID}
	data, err := c.CommentList(ctx, item)
	if err != nil {
		return nil, err
	}
	comments := []CommentItem{}
	for page := 1; ; page++ {
		rows, more, err := decodeCommentPage(data)
		if err != nil {
			return nil, fmt.Errorf("decode Meegle comments: %w", err)
		}
		for _, row := range rows {
			comments = append(comments, CommentItem{
				ID: firstText(row, "comment_id", "id"), AuthorName: commentAuthor(row),
				CreatedAt: firstText(row, "created_at", "create_time", "created_time"),
				Content:   cmp.Or(richText(row["content"]), firstText(row, "text", "comment_content")),
			})
		}
		if !more || len(rows) == 0 {
			return comments, nil
		}
		data, err = c.call(ctx, "comment", "list", struct {
			WorkItemRef
			PageNum int `json:"page_num"`
		}{item, page + 1})
		if err != nil {
			return nil, err
		}
	}
}

func decodeCommentPage(data json.RawMessage) ([]map[string]any, bool, error) {
	var page struct {
		List        []map[string]any `json:"list"`
		Comments    []map[string]any `json:"comments"`
		CommentList []map[string]any `json:"comment_list"`
		Pagination  struct {
			HasMore bool `json:"has_more"`
		} `json:"pagination"`
	}
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		err := decodeData(data, &page.List)
		return page.List, false, err
	}
	if err := decodeData(data, &page); err != nil {
		return nil, false, err
	}
	if page.List == nil {
		page.List = page.Comments
	}
	if page.List == nil {
		page.List = page.CommentList
	}
	return page.List, page.Pagination.HasMore, nil
}

func commentAuthor(row map[string]any) string {
	if name := firstText(row, "author_name", "creator_name"); name != "" {
		return name
	}
	for _, key := range []string{"author", "creator", "created_by", "create_by", "user"} {
		if obj, ok := row[key].(map[string]any); ok {
			user := userInfo(obj)
			return cmp.Or(user.Name, user.Email, user.UserKey)
		}
		if name := scalarText(row[key]); name != "" {
			return name
		}
	}
	return ""
}
