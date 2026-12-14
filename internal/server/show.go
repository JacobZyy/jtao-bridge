package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type ShowBugRequest struct {
	ID           string `json:"id"`
	Live         bool   `json:"live,omitempty"`
	WithComments bool   `json:"withComments,omitempty"`
}

type BugContext struct {
	Card      store.BugCardWithLinks   `json:"card"`
	Project   *config.BugProjectConfig `json:"project,omitempty"`
	ImageURLs []string                 `json:"imageUrls"`
	Live      *LiveMeegleContext       `json:"live,omitempty"`
}

type LiveMeegleContext struct {
	WorkItem json.RawMessage `json:"workItem,omitempty"`
	Comments json.RawMessage `json:"comments,omitempty"`
	Error    string          `json:"error,omitempty"`
}

func (b *Bridge) ShowBug(ctx context.Context, req ShowBugRequest) (BugContext, error) {
	id := strings.TrimSpace(req.ID)
	id = strings.TrimSpace(strings.TrimPrefix(id, "#"))
	card, err := b.db.GetBugCard(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		card, err = b.db.GetBugCardByMeegleID(ctx, id)
	}
	if err != nil {
		return BugContext{}, err
	}
	linked, err := b.CardWithLinks(ctx, card)
	if err != nil {
		return BugContext{}, err
	}
	_, images := meegle.SplitDescription(card.Description)
	result := BugContext{
		Card:      linked,
		Project:   b.projectForBug(card),
		ImageURLs: images,
	}
	if (req.Live || req.WithComments) && card.MeegleProjectKey != "" && card.MeegleWorkItemID != "" {
		item := meegle.WorkItemRef{ProjectKey: card.MeegleProjectKey, WorkItemID: card.MeegleWorkItemID}
		live := &LiveMeegleContext{}
		var getErr, commentsErr error
		if req.Live {
			live.WorkItem, getErr = b.meegle.Get(ctx, meegle.GetRequest{WorkItemRef: item})
		}
		live.Comments, commentsErr = b.meegle.CommentList(ctx, item)
		if err := errors.Join(getErr, commentsErr); err != nil {
			live.Error = err.Error()
		}
		result.Live = live
	}
	return result, nil
}

func (b *Bridge) projectForBug(card store.BugCard) *config.BugProjectConfig {
	var byKey, byChat *config.BugProjectConfig
	for _, project := range b.currentConfig().Projects {
		if !project.Enabled {
			continue
		}
		if card.MeegleProjectKey != "" && card.MeegleProjectKey == project.MeegleProjectKey {
			if card.WorkspaceRoot != "" && filepath.Clean(card.WorkspaceRoot) == filepath.Clean(project.WorkspaceRoot) {
				byKey = &project
				break
			}
			if byKey == nil {
				byKey = &project
			}
		}
		if byChat == nil && card.SourceChatID != "" && slices.Contains(project.FeishuChatIDs, card.SourceChatID) {
			byChat = &project
		}
	}
	selected := cmp.Or(byKey, byChat)
	if selected == nil {
		return nil
	}
	project := snapshotProject(*selected)
	return &project
}

func (result BugContext) Text() string {
	var out strings.Builder
	fmt.Fprintf(&out, "%s [%s] %s\n", result.Card.ID, result.Card.ColumnStatus, result.Card.Title)
	if result.Card.Description != "" {
		fmt.Fprintln(&out, result.Card.Description)
	}
	if project := result.Project; project != nil {
		fmt.Fprintln(&out, "Project:", describeProject(*project))
		if project.StoryWorkspaceRoot != "" {
			fmt.Fprintln(&out, "storyWorkspaceRoot:", project.StoryWorkspaceRoot)
		}
	}
	for _, link := range result.Card.LinkedThreads {
		scope := "environment=" + link.EnvironmentID
		if link.ProjectID != "" {
			scope += ", project=" + link.ProjectID
		}
		fmt.Fprintf(&out, "Thread: %s [%s]", link.ThreadID, scope)
		if link.Title != "" {
			fmt.Fprint(&out, " ", link.Title)
		}
		out.WriteByte('\n')
	}
	for _, link := range result.Card.LinkedWorkItems {
		fmt.Fprintln(&out, "Work item:", link.WorkItemID, link.Title, link.Branch)
	}
	for _, url := range result.ImageURLs {
		fmt.Fprintln(&out, "Image:", url)
	}
	if live := result.Live; live != nil {
		if len(live.WorkItem) != 0 {
			fmt.Fprintln(&out, "Meegle work item:", string(live.WorkItem))
		}
		if len(live.Comments) != 0 {
			fmt.Fprintln(&out, "Comments:", string(live.Comments))
		}
		if live.Error != "" {
			fmt.Fprintln(&out, "Meegle error:", live.Error)
		}
	}
	return out.String()
}
