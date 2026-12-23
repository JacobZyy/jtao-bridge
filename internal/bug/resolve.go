package bug

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

var ErrInvalidResolution = errors.New("invalid bug resolution")
var ErrResolutionSyncFailed = errors.New("bug resolved locally with an external sync failure")

const (
	ResolvedStateKey  = "RESOLVED"
	ResolvedStateName = "已解决"
)

type MeegleResolution interface {
	ListUnfinishedResolveFields(context.Context, string, string, string) ([]meegle.ResolveFieldSpec, error)
	ProjectResolveTextFields(context.Context, string) (meegle.ResolveTextFields, error)
	FindStateTransitionID(context.Context, meegle.WorkItemRef, []string, []string) (string, string, bool, error)
	TransitionState(context.Context, *gateway.HumanApprovalToken, meegle.WorkItemRef, string) error
	Transition(context.Context, *gateway.HumanApprovalToken, meegle.NodeTransitionRequest) error
	Update(context.Context, *gateway.HumanApprovalToken, meegle.WorkItemRef, []meegle.FieldUpdate) error
	CommentAdd(context.Context, *gateway.HumanApprovalToken, meegle.WorkItemRef, string) error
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
	BugID     string `json:"bugId"`
	RootCause string `json:"rootCause"`
	Solution  string `json:"solution"`
	// A node-flow work item uses "node:<node ID>". State-flow IDs are passed as-is.
	TransitionID string               `json:"transitionId"`
	Fields       []meegle.FieldUpdate `json:"fields"`
	ReplyInChat  bool                 `json:"replyInChat"`
}

func (req ResolveRequest) Validate() error {
	if strings.TrimSpace(req.RootCause) == "" || strings.TrimSpace(req.Solution) == "" {
		return fmt.Errorf("%w: rootCause and solution are required", ErrInvalidResolution)
	}
	if err := meegle.ValidateFieldUpdates(req.Fields); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidResolution, err)
	}
	return nil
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
	// Only resolution can reclaim a failed sync. Other card edits stay locked.
	retry := !card.AssistOnly && card.ColumnStatus == store.ColumnResolved && card.ExternalSyncStatus == store.SyncFailed
	if err := mutableCard(card); err != nil && !retry {
		return gateway.ResolutionTarget{}, err
	}
	if err := req.Validate(); err != nil {
		return gateway.ResolutionTarget{}, err
	}
	if card.MeegleWorkItemID == "" && len(req.Fields) > 0 {
		return gateway.ResolutionTarget{}, fmt.Errorf("%w: additional fields require a linked Meegle issue", ErrInvalidResolution)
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
	if err := approval.AuthorizeResolution(target); err != nil {
		return card, err
	}

	if target.ReplyMessageID != "" && r.chat == nil {
		return card, fmt.Errorf("%w: a Feishu reply adapter is required", ErrInvalidResolution)
	}
	plan, err := r.prepareMeegleResolution(ctx, card, req.TransitionID)
	if err != nil {
		return card, err
	}

	req.RootCause, req.Solution = strings.TrimSpace(req.RootCause), strings.TrimSpace(req.Solution)
	var fields []meegle.FieldUpdate
	if plan.item.WorkItemID != "" {
		fields, err = r.resolutionFields(ctx, plan.item, req)
		if err != nil {
			return card, err
		}
	}
	if err := e.db.StartBugResolution(ctx, card.ID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return card, fmt.Errorf("%w: card %q is already resolved or syncing resolution", ErrInvalidTransition, card.ID)
		}
		return card, err
	}
	message := "已解决\n缺陷产生原因：" + req.RootCause + "\n解决方案：" + req.Solution
	var syncErr, commentErr error
	if plan.item.WorkItemID != "" {
		syncErr = r.writeMeegleResolution(ctx, approval, plan, fields)
		if syncErr == nil {
			if err := r.meegle.CommentAdd(ctx, approval, plan.item, message); err != nil {
				commentErr = fmt.Errorf("post Meegle resolution comment: %w", err)
			}
		}
	}
	// A comment failure does not prevent an independently approved chat reply.
	if syncErr == nil && target.ReplyMessageID != "" {
		if err := r.chat.Reply(ctx, approval, target.ReplyMessageID, message); err != nil {
			syncErr = fmt.Errorf("reply to Feishu message: %w", err)
		}
	}
	card.ColumnStatus = store.ColumnResolved
	card.RootCauseFinal, card.SolutionFinal = req.RootCause, req.Solution
	card.ExternalSyncStatus = store.SyncSynced
	card.ExternalSyncError = ""
	if externalErr := errors.Join(syncErr, commentErr); externalErr != nil {
		card.ExternalSyncStatus = store.SyncFailed
		card.ExternalSyncError = externalErr.Error()
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if commentErr != nil {
		e.auditMeegle(finishCtx, card.ID, "comment_meegle_resolved", e.currentConfig().OwnerOpenID, commentErr.Error())
	}
	if err := e.db.FinishBugResolution(finishCtx, card); err != nil {
		return card, errors.Join(syncErr, fmt.Errorf("record resolution result: %w", err))
	}
	updated, err := e.db.GetBugCard(finishCtx, card.ID)
	if err == nil && syncErr != nil {
		return updated, fmt.Errorf("%w: %w", ErrResolutionSyncFailed, syncErr)
	}
	return updated, errors.Join(syncErr, err)
}

type meegleResolutionPlan struct {
	item         meegle.WorkItemRef
	transitionID string
	nodeID       string
}

// Discovery is read-only. Keep the card open if the requested transition
// cannot be identified, before claiming resolution or performing any writes.
func (r *Resolver) prepareMeegleResolution(ctx context.Context, card store.BugCard, requestedID string) (meegleResolutionPlan, error) {
	var plan meegleResolutionPlan
	if card.MeegleWorkItemID == "" {
		return plan, nil
	}
	if r.meegle == nil {
		return plan, fmt.Errorf("%w: a Meegle adapter is required", ErrInvalidResolution)
	}
	project, _ := mappedProject(r.engine.currentConfig().Projects, card, card.WorkspaceRoot)
	plan.item = meegle.WorkItemRef{ProjectKey: card.MeegleProjectKey, WorkItemID: card.MeegleWorkItemID, WorkflowType: project.MeegleBugType}
	requestedID = strings.TrimSpace(requestedID)
	if node, ok := strings.CutPrefix(requestedID, "node:"); ok {
		if node == "" {
			return plan, fmt.Errorf("%w: specify the Meegle node ID", ErrInvalidResolution)
		}
		plan.nodeID = node
		return plan, nil
	}
	if requestedID != "" {
		plan.transitionID = requestedID
		return plan, nil
	}
	current, id, found, err := r.meegle.FindStateTransitionID(ctx, plan.item, []string{ResolvedStateKey}, []string{ResolvedStateName})
	if err != nil {
		return plan, fmt.Errorf("discover Meegle RESOLVED transition: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(current), ResolvedStateKey) || strings.TrimSpace(current) == ResolvedStateName {
		return plan, nil
	}
	if !found || id == "" {
		return plan, fmt.Errorf("%w: no unique RESOLVED transition for Meegle work item %s, supply transitionId or node:<ID>", ErrInvalidResolution, card.MeegleWorkItemID)
	}
	plan.transitionID = id
	return plan, nil
}

func (r *Resolver) writeMeegleResolution(ctx context.Context, approval *gateway.HumanApprovalToken, plan meegleResolutionPlan, fields []meegle.FieldUpdate) error {
	if err := r.meegle.Update(ctx, approval, plan.item, fields); err != nil {
		return fmt.Errorf("update Meegle resolution fields: %w", err)
	}
	var err error
	switch {
	case plan.nodeID != "":
		err = r.meegle.Transition(ctx, approval, meegle.NodeTransitionRequest{WorkItemRef: plan.item, NodeID: plan.nodeID, Action: "confirm"})
	case plan.transitionID != "":
		err = r.meegle.TransitionState(ctx, approval, plan.item, plan.transitionID)
		if err != nil && strings.Contains(err.Error(), "ErrFieldRequired") {
			_ = r.engine.db.DeleteResolveFieldsCache(ctx, plan.item.ProjectKey, ResolvedStateKey)
		}
	default:
		return nil // Already RESOLVED.
	}
	if err != nil {
		return fmt.Errorf("transition Meegle work item: %w", err)
	}
	return nil
}

func (r *Resolver) resolutionFields(ctx context.Context, item meegle.WorkItemRef, req ResolveRequest) ([]meegle.FieldUpdate, error) {
	unfinished, err := r.meegle.ListUnfinishedResolveFields(ctx, item.ProjectKey, item.WorkItemID, ResolvedStateKey)
	if err != nil {
		return nil, fmt.Errorf("discover Meegle requirements: %w", err)
	}
	pair, err := meegle.IdentifyResolveTextFields(unfinished)
	if errors.Is(err, meegle.ErrMissingResolveTextFields) {
		pair, err = r.meegle.ProjectResolveTextFields(ctx, item.ProjectKey)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: discover resolution fields: %w", ErrInvalidResolution, err)
	}
	fields := []meegle.FieldUpdate{
		{FieldKey: pair.RootCause.FieldKey, FieldValue: req.RootCause},
		{FieldKey: pair.Solution.FieldKey, FieldValue: req.Solution},
	}
	extra := make(map[string]string)
	for _, f := range req.Fields {
		extra[strings.TrimSpace(f.FieldKey)] = strings.TrimSpace(f.FieldValue)
	}
	for _, spec := range unfinished {
		key := spec.FieldKey
		if key == pair.RootCause.FieldKey || key == pair.Solution.FieldKey {
			continue
		}
		value := extra[key]
		if value == "" || !spec.Accepts(value) {
			return nil, fmt.Errorf("%w: required field %q is missing or invalid", ErrInvalidResolution, key)
		}
		fields = append(fields, meegle.FieldUpdate{FieldKey: key, FieldValue: value})
		delete(extra, key)
	}
	for key := range extra {
		return nil, fmt.Errorf("%w: unexpected or conflicting field %q", ErrInvalidResolution, key)
	}
	return fields, nil
}
