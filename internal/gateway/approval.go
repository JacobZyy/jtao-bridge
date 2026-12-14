package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

var ErrHumanApprovalRequired = errors.New("human approval required for outbound write")

type ResolutionTarget struct {
	BugID            string
	MeegleProjectKey string
	MeegleWorkItemID string
	// ReplyMessageID is set only for an explicitly requested Feishu reply.
	ReplyMessageID string
}

// HumanApprovalToken authorizes target-bound writes for one action.
// Each approved write can be attempted once, including when its transport fails.
type HumanApprovalToken struct {
	approval *resolutionApproval
}

type approvalWrite uint8

const (
	writeMeegleTransition approvalWrite = 1 << iota
	writeMeegleUpdate
	writeFeishuReply
	writeResolution
	writeMeegleInProgress
	writeMeegleComment
)

const resolutionWrites = writeResolution | writeMeegleUpdate | writeMeegleTransition | writeMeegleComment | writeFeishuReply

type resolutionApproval struct {
	ctx     context.Context
	target  ResolutionTarget
	allowed approvalWrite
	mu      sync.Mutex
	used    approvalWrite
	closed  bool
}

// WithHTTPResolution is called by POST /api/bugs/resolve after validating the
// resolution request and loading its target card.
func WithHTTPResolution(req *http.Request, target ResolutionTarget, resolve func(*HumanApprovalToken) error) error {
	if req == nil || req.Method != http.MethodPost || req.URL == nil || req.URL.Path != "/api/bugs/resolve" {
		return fmt.Errorf("%w: expected POST /api/bugs/resolve", ErrHumanApprovalRequired)
	}
	return withApproval(req.Context(), target, resolutionWrites, resolve)
}

// WithCLIResolution is called by bug resolve after parsing the --yes flag.
func WithCLIResolution(ctx context.Context, yes bool, target ResolutionTarget, resolve func(*HumanApprovalToken) error) error {
	if !yes {
		return fmt.Errorf("%w: bug resolve requires --yes", ErrHumanApprovalRequired)
	}
	return withApproval(ctx, target, resolutionWrites, resolve)
}

// WithSystemInProgressTransition only permits the adapter's fixed IN PROGRESS
// operation and one start comment. It cannot authorize an arbitrary transition ID.
func WithSystemInProgressTransition(projectKey, workItemID string, fn func(*HumanApprovalToken) error) error {
	if strings.TrimSpace(projectKey) == "" || strings.TrimSpace(workItemID) == "" {
		return ErrHumanApprovalRequired
	}
	target := ResolutionTarget{MeegleProjectKey: projectKey, MeegleWorkItemID: workItemID}
	return withApproval(context.Background(), target, writeMeegleInProgress|writeMeegleComment, fn)
}

// WithOwnerCommandReply authorizes a single reply to the owner's command message.
func WithOwnerCommandReply(senderOpenID, ownerOpenID, messageID string, fn func(*HumanApprovalToken) error) error {
	if senderOpenID == "" || senderOpenID != ownerOpenID || messageID == "" {
		return ErrHumanApprovalRequired
	}
	return withApproval(context.Background(), ResolutionTarget{ReplyMessageID: messageID}, writeFeishuReply, fn)
}

func withApproval(ctx context.Context, target ResolutionTarget, allowed approvalWrite, fn func(*HumanApprovalToken) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	approval := &resolutionApproval{ctx: ctx, target: target, allowed: allowed}
	defer func() {
		approval.mu.Lock()
		approval.closed = true
		approval.mu.Unlock()
	}()
	return fn(&HumanApprovalToken{approval: approval})
}

func (token *HumanApprovalToken) AuthorizeMeegleTransition(projectKey, workItemID string) error {
	return token.consume(writeMeegleTransition, projectKey, workItemID)
}

func (token *HumanApprovalToken) AuthorizeMeegleInProgress(projectKey, workItemID string) error {
	return token.consume(writeMeegleInProgress, projectKey, workItemID)
}

func (token *HumanApprovalToken) IsSystemInProgress() bool {
	return token != nil && token.approval != nil && token.approval.allowed&writeMeegleInProgress != 0
}

func (token *HumanApprovalToken) AuthorizeMeegleComment(projectKey, workItemID string) error {
	return token.consume(writeMeegleComment, projectKey, workItemID)
}

func (token *HumanApprovalToken) AuthorizeMeegleUpdate(projectKey, workItemID string) error {
	return token.consume(writeMeegleUpdate, projectKey, workItemID)
}

func (token *HumanApprovalToken) AuthorizeFeishuReply(messageID string) error {
	return token.consume(writeFeishuReply, "", messageID)
}

// AuthorizeResolution admits the card mutation itself, including resolutions
// of local-only bugs that have no external write to consume.
func (token *HumanApprovalToken) AuthorizeResolution(target ResolutionTarget) error {
	if token == nil || token.approval == nil || target.BugID == "" || token.approval.target != target {
		return ErrHumanApprovalRequired
	}
	return token.approval.consume(writeResolution)
}

func (token *HumanApprovalToken) consume(write approvalWrite, projectKey, id string) error {
	if token == nil || token.approval == nil || id == "" {
		return ErrHumanApprovalRequired
	}
	approval := token.approval
	if write == writeFeishuReply {
		if id != approval.target.ReplyMessageID {
			return ErrHumanApprovalRequired
		}
	} else if projectKey == "" || projectKey != approval.target.MeegleProjectKey || id != approval.target.MeegleWorkItemID {
		return ErrHumanApprovalRequired
	}

	return approval.consume(write)
}

func (approval *resolutionApproval) consume(write approvalWrite) error {
	approval.mu.Lock()
	defer approval.mu.Unlock()
	if approval.allowed&write == 0 || approval.closed || approval.ctx.Err() != nil || approval.used&write != 0 {
		return ErrHumanApprovalRequired
	}
	approval.used |= write
	return nil
}
