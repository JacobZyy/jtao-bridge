package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/store"
)

var errInvalidLink = errors.New("invalid bug link")

type threadLinkKey struct {
	BugID         string `json:"bugId"`
	EnvironmentID string `json:"environmentId"`
	ThreadID      string `json:"threadId"`
}

type linkThreadRequest struct {
	threadLinkKey
	ProjectID string `json:"projectId,omitempty"`
	Title     string `json:"title,omitempty"`
}

func (key *threadLinkKey) normalize() error {
	key.BugID = strings.TrimSpace(key.BugID)
	key.EnvironmentID = strings.TrimSpace(key.EnvironmentID)
	key.ThreadID = strings.TrimSpace(key.ThreadID)
	if key.BugID == "" || key.EnvironmentID == "" || key.ThreadID == "" {
		return fmt.Errorf("%w: bugId, environmentId and threadId are required", errInvalidLink)
	}
	return nil
}

func (b *Bridge) linkThread(ctx context.Context, req linkThreadRequest) (store.BugCardWithLinks, error) {
	if err := req.normalize(); err != nil {
		return store.BugCardWithLinks{}, err
	}
	return b.changeBugLinks(ctx, threadLink, req.BugID, func() error {
		return b.db.UpsertBugThreadLink(ctx, store.BugThreadLink{
			BugID: req.BugID, EnvironmentID: req.EnvironmentID, ThreadID: req.ThreadID,
			ProjectID: strings.TrimSpace(req.ProjectID), Title: req.Title,
		})
	})
}

func (b *Bridge) unlinkThread(ctx context.Context, key threadLinkKey) (store.BugCardWithLinks, error) {
	if err := key.normalize(); err != nil {
		return store.BugCardWithLinks{}, err
	}
	return b.changeBugLinks(ctx, threadLink, key.BugID, func() error {
		return b.db.DeleteBugThreadLink(ctx, key.BugID, key.EnvironmentID, key.ThreadID)
	})
}

type WorkItemLinkKey struct {
	BugID         string `json:"bugId"`
	WorkspacePath string `json:"workspacePath"`
	WorkItemID    string `json:"workItemId"`
}

type LinkWorkItemRequest struct {
	WorkItemLinkKey
	Title      string `json:"title,omitempty"`
	State      string `json:"state,omitempty"`
	Branch     string `json:"branch,omitempty"`
	CommitHash string `json:"commitHash,omitempty"`
}

func (key *WorkItemLinkKey) normalize() error {
	key.BugID = strings.TrimSpace(key.BugID)
	key.WorkspacePath = strings.TrimSpace(key.WorkspacePath)
	key.WorkItemID = strings.TrimSpace(key.WorkItemID)
	if key.BugID == "" || key.WorkspacePath == "" || key.WorkItemID == "" {
		return fmt.Errorf("%w: bugId, workspacePath and workItemId are required", errInvalidLink)
	}
	return nil
}

func (b *Bridge) LinkWorkItem(ctx context.Context, req LinkWorkItemRequest) (store.BugCardWithLinks, error) {
	if err := req.normalize(); err != nil {
		return store.BugCardWithLinks{}, err
	}
	card, err := b.engine.LinkWorkItem(ctx, store.BugWorkItemLink{
		BugID: req.BugID, WorkspacePath: req.WorkspacePath, WorkItemID: req.WorkItemID,
		Title: req.Title, State: req.State, Branch: req.Branch, CommitHash: req.CommitHash,
	})
	if err != nil {
		return store.BugCardWithLinks{}, err
	}
	b.notify()
	return b.CardWithLinks(ctx, card)
}

func (b *Bridge) unlinkWorkItem(ctx context.Context, key WorkItemLinkKey) (store.BugCardWithLinks, error) {
	if err := key.normalize(); err != nil {
		return store.BugCardWithLinks{}, err
	}
	return b.changeBugLinks(ctx, workItemLink, key.BugID, func() error {
		return b.db.DeleteBugWorkItemLink(ctx, key.BugID, key.WorkspacePath, key.WorkItemID)
	})
}

type bugLinkKind int

const (
	threadLink bugLinkKind = iota
	workItemLink
)

func (b *Bridge) changeBugLinks(ctx context.Context, kind bugLinkKind, bugID string, change func() error) (store.BugCardWithLinks, error) {
	card, err := b.db.GetBugCard(ctx, bugID)
	if err != nil {
		return store.BugCardWithLinks{}, fmt.Errorf("get bug %q: %w", bugID, err)
	}
	if card.AssistOnly && kind != threadLink {
		return store.BugCardWithLinks{}, fmt.Errorf("%w: assistance card is read-only", errInvalidLink)
	}
	if err := change(); err != nil {
		return store.BugCardWithLinks{}, err
	}
	b.notify()
	return b.CardWithLinks(ctx, card)
}
