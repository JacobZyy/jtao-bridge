package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"html"
	"path/filepath"
	"regexp"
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
	result := BugContext{
		Card:      linked,
		Project:   b.projectForBug(card),
		ImageURLs: bugImageURLs(card.Description),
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
	for _, project := range b.ListProjects() {
		if !project.Enabled {
			continue
		}
		if card.MeegleProjectKey != "" && card.MeegleProjectKey == project.MeegleProjectKey {
			if card.WorkspaceRoot != "" && filepath.Clean(card.WorkspaceRoot) == filepath.Clean(project.WorkspaceRoot) {
				return &project
			}
			if byKey == nil {
				byKey = &project
			}
		}
		if byChat == nil && card.SourceChatID != "" && slices.Contains(project.FeishuChatIDs, card.SourceChatID) {
			byChat = &project
		}
	}
	return cmp.Or(byKey, byChat)
}

// Match both formats in one pass so mixed Markdown and HTML keep their source order.
var bugImagePattern = regexp.MustCompile(
	`(?i)!\[[^\]\n]*\]\(\s*<?(https?://(?:[^\s()<>]|\([^\s()]*\))+)>?(?:\s+"[^"]*"|\s+'[^']*')?\s*\)` +
		`|<img\b[^>]*?\s+src\s*=\s*["'](https?://[^\s"'<>]+)["']`)

func bugImageURLs(description string) []string {
	urls := []string{}
	seen := make(map[string]bool)
	for _, match := range bugImagePattern.FindAllStringSubmatch(description, -1) {
		url := match[1]
		if url == "" {
			url = html.UnescapeString(match[2])
		}
		if !seen[url] {
			seen[url] = true
			urls = append(urls, url)
		}
	}
	return urls
}
