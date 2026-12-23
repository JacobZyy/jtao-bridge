package bug

import (
	"context"
	"fmt"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type RecordTriageResultRequest struct {
	BugID             string                 `json:"bugId"`
	BoundaryVerdict   store.BoundaryVerdict  `json:"boundaryVerdict"`
	TriageSummary     string                 `json:"triageSummary,omitempty"`
	BoundaryReason    string                 `json:"boundaryReason,omitempty"`
	EvidenceRefs      []string               `json:"evidenceRefs,omitempty"`
	DecisionQuestions []string               `json:"decisionQuestions,omitempty"`
	MatchedRepos      []store.BugMatchedRepo `json:"matchedRepos,omitempty"`
	HandoffDraft      string                 `json:"handoffDraft,omitempty"`
	RootCauseDraft    *string                `json:"rootCauseDraft,omitempty"`
	SolutionDraft     *string                `json:"solutionDraft,omitempty"`
	ColumnStatus      store.ColumnStatus     `json:"columnStatus,omitempty"`
}

func (e *Engine) RecordTriageResult(ctx context.Context, req RecordTriageResultRequest) (store.BugCard, error) {
	id := strings.TrimSpace(req.BugID)
	if id == "" {
		return store.BugCard{}, fmt.Errorf("%w: missing bugId", ErrInvalidTransition)
	}
	unlock := e.lockCard(id)
	defer unlock()
	card, err := e.db.GetBugCard(ctx, id)
	if err != nil {
		return card, err
	}
	if _, running := e.activeRuns.Load(id); running || card.ExternalSyncStatus == store.SyncInProgress {
		return card, fmt.Errorf("%w: fix or resolution in progress", ErrInvalidTransition)
	}
	column := store.ColumnNeedsHuman
	switch req.BoundaryVerdict {
	case "in_scope_frontend":
		// Existing databases constrain frontend verdicts to frontend_local.
		req.BoundaryVerdict = store.BoundaryFrontendLocal
	case store.BoundaryOutOfScopeBackend:
		column = store.ColumnOutOfScope
	case store.BoundaryFrontendLocal, store.BoundaryNeedsHuman, store.BoundaryUnknown:
	default:
		return card, fmt.Errorf("%w: invalid boundaryVerdict %q", ErrInvalidTransition, req.BoundaryVerdict)
	}
	switch req.ColumnStatus {
	case "":
	case store.ColumnTriaging, store.ColumnFixing, store.ColumnNeedsHuman, store.ColumnPendingVerify, store.ColumnOutOfScope:
		column = req.ColumnStatus
	default:
		return card, fmt.Errorf("%w: invalid columnStatus %q", ErrInvalidTransition, req.ColumnStatus)
	}
	return e.db.RecordBugTriage(ctx, store.BugCard{
		ID: id, BoundaryVerdict: req.BoundaryVerdict, ColumnStatus: column, TriageSummary: req.TriageSummary, BoundaryReason: req.BoundaryReason,
		EvidenceRefs: req.EvidenceRefs, DecisionQuestions: req.DecisionQuestions, MatchedRepos: req.MatchedRepos, HandoffDraft: req.HandoffDraft,
	}, req.ColumnStatus != "", trimmedDraft(req.RootCauseDraft), trimmedDraft(req.SolutionDraft))
}

func trimmedDraft(value *string) *string {
	if value == nil {
		return nil
	}
	draft := strings.TrimSpace(*value)
	return &draft
}
