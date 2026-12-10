package bug

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

var ErrInvalidResolution = errors.New("invalid bug resolution")
var ErrResolutionSyncFailed = errors.New("bug resolved locally with an external sync failure")

type MeegleResolution interface {
	ListStateTransitions(context.Context, meegle.StateTransitionsRequest) (json.RawMessage, error)
	TransitionState(context.Context, *gateway.HumanApprovalToken, meegle.WorkItemRef, string) error
	Transition(context.Context, *gateway.HumanApprovalToken, meegle.NodeTransitionRequest) error
	Update(context.Context, *gateway.HumanApprovalToken, meegle.WorkItemRef, []meegle.FieldUpdate) error
}

type ChatReply interface {
	Reply(context.Context, *gateway.HumanApprovalToken, string, string) error
}

type Resolver struct {
	engine *Engine
	meegle MeegleResolution
	chat   ChatReply
}

func NewResolver(engine *Engine, meegle MeegleResolution, chat ChatReply) *Resolver {
	return &Resolver{engine: engine, meegle: meegle, chat: chat}
}

type ResolveRequest struct {
	BugID            string `json:"bugId"`
	ResolutionReason string `json:"resolutionReason"`
	// A node-flow work item uses "node:<node ID>". State-flow IDs are passed as-is.
	TransitionID string `json:"transitionId"`
	ReplyInChat  bool   `json:"replyInChat"`
}

// ResolutionTarget lets the HTTP and CLI entry points mint a scoped approval
// for this card. ResolveBug checks the target again under the card lock.
func (r *Resolver) ResolutionTarget(ctx context.Context, req ResolveRequest) (gateway.ResolutionTarget, error) {
	card, err := r.engine.db.GetBugCard(ctx, req.BugID)
	if err != nil {
		return gateway.ResolutionTarget{}, err
	}
	return resolutionTarget(card, req)
}

func resolutionTarget(card store.BugCard, req ResolveRequest) (gateway.ResolutionTarget, error) {
	if err := mutableCard(card); err != nil {
		return gateway.ResolutionTarget{}, err
	}
	if strings.TrimSpace(req.ResolutionReason) == "" {
		return gateway.ResolutionTarget{}, fmt.Errorf("%w: a confirmed resolution reason is required", ErrInvalidResolution)
	}
	target := gateway.ResolutionTarget{BugID: card.ID, MeegleWorkItemID: card.MeegleWorkItemID}
	if target.MeegleWorkItemID != "" {
		if card.MeegleProjectKey == "" {
			return target, fmt.Errorf("%w: the linked Meegle work item has no project key", ErrInvalidResolution)
		}
		target.MeegleProjectKey = card.MeegleProjectKey
	}
	if req.ReplyInChat {
		if card.SourceType != store.SourceLarkIM || card.SourceMessageID == "" {
			return target, fmt.Errorf("%w: the card has no Feishu message to reply to", ErrInvalidResolution)
		}
		target.ReplyMessageID = card.SourceMessageID
	}
	return target, nil
}

// ResolveBug returns the finalized local card even when an external write fails.
// Each attempt requires approval from the HTTP or CLI human entry point.
func (r *Resolver) ResolveBug(ctx context.Context, req ResolveRequest, approval *gateway.HumanApprovalToken) (store.BugCard, error) {
	e := r.engine
	unlock := e.lockCard(req.BugID)
	defer unlock()
	card, err := e.db.GetBugCard(ctx, req.BugID)
	if err != nil {
		return card, err
	}
	target, err := resolutionTarget(card, req)
	if err != nil {
		return card, err
	}
	if _, running := e.activeRuns.Load(card.ID); running {
		return card, fmt.Errorf("%w: the linked Solo fix is still running", ErrInvalidResolution)
	}
	if err := approval.AuthorizeResolution(target); err != nil {
		return card, err
	}

	var project config.BugProjectConfig
	transitionID := strings.TrimSpace(req.TransitionID)
	if target.MeegleWorkItemID != "" {
		var ok bool
		project, ok = mappedProject(e.currentConfig().Projects, card, card.WorkspaceRoot)
		if !ok || strings.TrimSpace(project.MeegleResolveFieldKey) == "" || r.meegle == nil {
			return card, fmt.Errorf("%w: configure the Meegle project and its resolution field", ErrInvalidResolution)
		}
		if transitionID == "node:" {
			return card, fmt.Errorf("%w: specify the Meegle node ID", ErrInvalidResolution)
		}
		if transitionID == "" {
			transitionID, err = r.findStateTransition(ctx, target, project.MeegleBugType)
			if err != nil {
				return card, err
			}
		}
	}
	if target.ReplyMessageID != "" && r.chat == nil {
		return card, fmt.Errorf("%w: a Feishu reply adapter is required", ErrInvalidResolution)
	}

	if err := e.db.StartBugResolution(ctx, card.ID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return card, fmt.Errorf("%w: card %q is already resolved or syncing resolution", ErrInvalidTransition, card.ID)
		}
		return card, err
	}
	reason := strings.TrimSpace(req.ResolutionReason)
	syncErr := r.writeResolution(ctx, approval, target, project.MeegleResolveFieldKey, transitionID, reason)
	card.ColumnStatus = store.ColumnResolved
	card.ResolutionReasonFinal = reason
	card.ExternalSyncStatus = store.SyncSynced
	card.ExternalSyncError = ""
	if syncErr != nil {
		card.ExternalSyncStatus = store.SyncFailed
		card.ExternalSyncError = syncErr.Error()
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := e.db.FinishBugResolution(finishCtx, card); err != nil {
		return card, errors.Join(syncErr, fmt.Errorf("record resolution result: %w", err))
	}
	updated, err := e.db.GetBugCard(finishCtx, card.ID)
	if err == nil && syncErr != nil {
		return updated, fmt.Errorf("%w: %w", ErrResolutionSyncFailed, syncErr)
	}
	return updated, errors.Join(syncErr, err)
}

func (r *Resolver) writeResolution(ctx context.Context, approval *gateway.HumanApprovalToken, target gateway.ResolutionTarget, fieldKey, transitionID, reason string) error {
	if target.MeegleWorkItemID != "" {
		item := meegle.WorkItemRef{ProjectKey: target.MeegleProjectKey, WorkItemID: target.MeegleWorkItemID}
		fields := []meegle.FieldUpdate{{FieldKey: fieldKey, FieldValue: reason}}
		// Populate the resolution reason before a transition that may require it.
		if err := r.meegle.Update(ctx, approval, item, fields); err != nil {
			return fmt.Errorf("backfill Meegle resolution reason: %w", err)
		}
		var err error
		if node, ok := strings.CutPrefix(transitionID, "node:"); ok {
			err = r.meegle.Transition(ctx, approval, meegle.NodeTransitionRequest{WorkItemRef: item, NodeID: node, Action: "confirm"})
		} else {
			err = r.meegle.TransitionState(ctx, approval, item, transitionID)
		}
		if err != nil {
			return fmt.Errorf("transition Meegle work item: %w", err)
		}
	}
	if target.ReplyMessageID != "" {
		if err := r.chat.Reply(ctx, approval, target.ReplyMessageID, "Resolved\n"+reason); err != nil {
			return fmt.Errorf("reply to Feishu message: %w", err)
		}
	}
	return nil
}

type stateTransition struct {
	ID           json.RawMessage `json:"transition_id"`
	ToStatusName string          `json:"to_status_name"`
	StatusName   string          `json:"status_name"`
	ToStatus     struct {
		Name  string `json:"name"`
		Label string `json:"label"`
		Key   string `json:"key"`
	} `json:"to_status"`
}

func (r *Resolver) findStateTransition(ctx context.Context, target gateway.ResolutionTarget, workItemType string) (string, error) {
	data, err := r.meegle.ListStateTransitions(ctx, meegle.StateTransitionsRequest{
		WorkItemRef:  meegle.WorkItemRef{ProjectKey: target.MeegleProjectKey, WorkItemID: target.MeegleWorkItemID},
		WorkItemType: workItemType, UserKey: "current_login_user()",
	})
	if err != nil {
		return "", fmt.Errorf("discover Meegle resolution transition: %w", err)
	}
	var candidates []stateTransition
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		err = json.Unmarshal(data, &candidates)
	} else {
		var response struct {
			List        []stateTransition `json:"list"`
			Transitions []stateTransition `json:"transitions"`
		}
		err = json.Unmarshal(data, &response)
		candidates = append(response.List, response.Transitions...)
	}
	if err != nil {
		return "", fmt.Errorf("decode Meegle state transitions: %w", err)
	}
	matches := map[string]bool{}
	for _, transition := range candidates {
		if id := transitionIDValue(transition.ID); id != "" && transition.isResolution() {
			matches[id] = true
		}
	}
	if len(matches) == 1 {
		for id := range matches {
			return id, nil
		}
	}
	return "", fmt.Errorf("%w: Meegle returned %d resolution transitions, supply transitionId or node:<ID>", ErrInvalidResolution, len(matches))
}

func transitionIDValue(raw json.RawMessage) string {
	var id string
	if err := json.Unmarshal(raw, &id); err == nil {
		return strings.TrimSpace(id)
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err == nil {
		return number.String()
	}
	return ""
}

func (candidate stateTransition) isResolution() bool {
	for _, label := range []string{candidate.ToStatusName, candidate.ToStatus.Name, candidate.ToStatus.Label, candidate.StatusName, candidate.ToStatus.Key} {
		switch strings.ToLower(strings.TrimSpace(label)) {
		case "":
			continue
		case "resolved", "closed", "已解决", "已关闭":
			return true
		default:
			return false
		}
	}
	return false
}
