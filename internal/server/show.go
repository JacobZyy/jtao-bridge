package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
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
	projects := b.currentConfig().Projects
	if project, ok := bug.ProjectForCard(projects, card); ok {
		result := snapshotProject(project)
		return &result
	}
	if card.MeegleStoryID != "" || card.ProjectID != "" || card.MeegleProjectKey == "" {
		return nil
	}
	// Legacy cards can still display a unique workspace context. Never use
	// this to assign a story to a chat report or pick between shared repos.
	var selected *config.BugProjectConfig
	for _, project := range projects {
		if !project.Enabled || project.MeegleProjectKey != card.MeegleProjectKey ||
			(card.SourceChatID != "" && project.MeegleStoryID != "") ||
			(card.WorkspaceRoot != "" && filepath.Clean(card.WorkspaceRoot) != filepath.Clean(project.WorkspaceRoot)) {
			continue
		}
		if selected != nil {
			return nil
		}
		selected = &project
	}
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
	card := result.Card
	for _, field := range []struct{ label, value string }{
		{"rootCauseDraft", card.RootCauseDraft}, {"solutionDraft", card.SolutionDraft}, {"verifyGuide", card.VerifyGuide},
		{"rootCauseFinal", card.RootCauseFinal}, {"solutionFinal", card.SolutionFinal}, {"Legacy resolution", card.ResolutionReasonFinal},
	} {
		if field.value != "" {
			fmt.Fprintln(&out, field.label+":", field.value)
		}
	}
	if project := result.Project; project != nil {
		fmt.Fprintln(&out, "Project:", describeProject(*project))
		if project.StoryWorkspaceRoot != "" {
			fmt.Fprintln(&out, "storyWorkspaceRoot:", project.StoryWorkspaceRoot)
		}
	}
	if len(result.Card.MatchedRepos) > 0 {
		fmt.Fprintln(&out, "matchedRepos:")
		for _, repo := range result.Card.MatchedRepos {
			fmt.Fprintf(&out, "  - %s [%s] %s", repo.Name, repo.RepoRole, repo.WorkspaceRoot)
			if repo.Branch != "" {
				fmt.Fprintf(&out, " (%s)", repo.Branch)
			}
			if repo.Reason != "" {
				fmt.Fprint(&out, " — ", repo.Reason)
			}
			out.WriteByte('\n')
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
