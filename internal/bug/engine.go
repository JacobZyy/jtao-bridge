package bug

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/jtaocli"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

var (
	ErrInvalidTransition   = errors.New("invalid bug column transition")
	ErrUnsafeDispatch      = errors.New("fix dispatch requires a verified frontend cause in the mapped workspace")
	ErrInvalidDeliveryMode = errors.New("invalid fix delivery mode")
)

type BoundaryClassifier interface {
	Classify(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result
}

type WorkItems interface {
	Create(context.Context, jtaocli.CreateRequest) (jtaocli.WorkItem, error)
	RunSolo(context.Context, string, string, jtaocli.SoloOptions) (jtaocli.SoloResult, error)
	Status(context.Context, string, string) (jtaocli.WorkStatus, error)
}

// Engine handles inbound cards, triage and local Solo jobs. External writes
// are capabilities of Resolver, which is wired to the human entry points.
type Engine struct {
	lifetime      context.Context
	db            *store.Store
	currentConfig func() config.Config
	classifier    BoundaryClassifier
	work          WorkItems
	lockSeed      maphash.Seed
	cardLocks     [64]sync.Mutex
	activeRuns    sync.Map
	runs          sync.WaitGroup
}

// WaitForRuns joins dispatched workers after the entry points have stopped accepting requests.
func (e *Engine) WaitForRuns() {
	e.runs.Wait()
}

// lifetime is the bridge service context. A dispatched Solo job can outlive
// the HTTP request or listener callback that created it.
func New(lifetime context.Context, db *store.Store, currentConfig func() config.Config, classifier BoundaryClassifier, work WorkItems) *Engine {
	if classifier == nil {
		classifier = boundary.New(nil)
	}
	if work == nil {
		work = jtaocli.New("", nil)
	}
	return &Engine{
		lifetime: lifetime, db: db, currentConfig: currentConfig, classifier: classifier, work: work,
		lockSeed: maphash.MakeSeed(),
	}
}

func (e *Engine) lockCard(id string) func() {
	lock := &e.cardLocks[maphash.String(e.lockSeed, id)%uint64(len(e.cardLocks))]
	lock.Lock()
	return lock.Unlock
}

// HandleInbound is the specialist callback for gateway.New. The gateway owns
// allowlisting and deduplication before invoking this method.
func (e *Engine) HandleInbound(ctx context.Context, event gateway.InboundEvent) (bool, error) {
	report, isBug := inboundReport(event)
	if !isBug {
		return false, nil
	}

	cfg := e.currentConfig()
	project := inboundProject(cfg.Projects, event)
	id := sha256.Sum256([]byte(event.Channel + ":" + event.MessageID))
	card := store.BugCard{
		ID: fmt.Sprintf("bug_%x", id[:12]), SourceType: store.SourceLarkIM, SourceChatID: event.ChatID,
		SourceMessageID: event.MessageID, Reporter: event.SenderOpenID, Title: report.Title, Description: report.Description,
		MeegleProjectKey: project.MeegleProjectKey, WorkspaceRoot: project.WorkspaceRoot,
		ColumnStatus: store.ColumnTriaging, BoundaryVerdict: store.BoundaryUnknown, ExternalSyncStatus: store.SyncNotSynced,
		EvidenceRefs: []string{}, DecisionQuestions: []string{},
	}
	unlock := e.lockCard(card.ID)
	defer unlock()
	if err := e.db.CreateBugCard(ctx, card); err != nil {
		return true, fmt.Errorf("create bug card: %w", err)
	}
	_, err := e.triage(ctx, card, project, report, cfg.AutoDispatchFix)
	return true, err
}

type TriageRequest struct {
	BugID        string `json:"bugId"`
	ExtraContext string `json:"extraContext,omitempty"`
}

func (e *Engine) Triage(ctx context.Context, req TriageRequest) (store.BugCard, error) {
	unlock := e.lockCard(req.BugID)
	defer unlock()
	card, err := e.db.GetBugCard(ctx, req.BugID)
	if err != nil {
		return card, err
	}
	if err := mutableCard(card); err != nil {
		return card, err
	}
	if _, running := e.activeRuns.Load(card.ID); running {
		return card, fmt.Errorf("%w: a Solo fix is running", ErrInvalidTransition)
	}
	cfg := e.currentConfig()
	project, _ := mappedProject(cfg.Projects, card, card.WorkspaceRoot)
	report := boundary.Report{Title: card.Title, Description: card.Description, ExtraContext: req.ExtraContext}
	return e.triage(ctx, card, project, report, cfg.AutoDispatchFix)
}

func (e *Engine) triage(ctx context.Context, card store.BugCard, project config.BugProjectConfig, report boundary.Report, autoDispatch bool) (store.BugCard, error) {
	result := e.classifier.Classify(ctx, project, report)
	updated := applyTriage(card, project, result)
	if project.WorkspaceRoot == card.WorkspaceRoot && card.BoundaryVerdict == store.BoundaryFrontendLocal &&
		updated.BoundaryVerdict == store.BoundaryFrontendLocal {
		switch card.ColumnStatus {
		case store.ColumnFixing, store.ColumnPendingVerify:
			updated.ColumnStatus = card.ColumnStatus
			updated.VerifyGuide = card.VerifyGuide
			updated.ResolutionReasonDraft = card.ResolutionReasonDraft
		}
	}
	if err := e.updateMutableCard(ctx, updated); err != nil {
		return card, err
	}
	if !autoDispatch || updated.BoundaryVerdict != store.BoundaryFrontendLocal || updated.ColumnStatus != store.ColumnTriaging {
		return e.db.GetBugCard(ctx, card.ID)
	}
	links, err := e.db.ListBugWorkItemLinks(ctx, card.ID)
	if err != nil {
		return updated, err
	}
	if len(links) > 0 {
		return e.db.GetBugCard(ctx, card.ID)
	}
	updated, err = e.dispatch(ctx, updated, project, DispatchRequest{BugID: card.ID})
	// Dispatch failures recorded on the card are visible without interrupting
	// an IM listener on a recoverable jtao CLI failure.
	if err != nil && updated.ColumnStatus == store.ColumnNeedsHuman && errors.Is(err, errWorkCreate) {
		return updated, nil
	}
	return updated, err
}

func applyTriage(card store.BugCard, project config.BugProjectConfig, result boundary.Result) store.BugCard {
	card.BoundaryVerdict = result.Verdict
	card.BoundaryReason = result.Reason
	card.TriageSummary = result.Summary
	card.EvidenceRefs = result.EvidenceRefs
	card.HandoffDraft = result.HandoffDraft
	card.DecisionQuestions = result.DecisionQuestions
	card.VerifyGuide = ""
	card.ResolutionReasonDraft = ""
	if project.WorkspaceRoot != "" {
		card.WorkspaceRoot = project.WorkspaceRoot
		card.MeegleProjectKey = project.MeegleProjectKey
	}
	switch result.Verdict {
	case store.BoundaryFrontendLocal:
		card.ColumnStatus = store.ColumnTriaging
	case store.BoundaryOutOfScopeBackend:
		card.ColumnStatus = store.ColumnOutOfScope
	default:
		card.ColumnStatus = store.ColumnNeedsHuman
	}
	return card
}

type MoveRequest struct {
	BugID        string             `json:"bugId"`
	TargetColumn store.ColumnStatus `json:"targetColumn"`
	Note         string             `json:"note"`
}

func (e *Engine) MoveBug(ctx context.Context, req MoveRequest) (store.BugCard, error) {
	unlock := e.lockCard(req.BugID)
	defer unlock()
	card, err := e.db.GetBugCard(ctx, req.BugID)
	if err != nil {
		return card, err
	}
	if err := mutableCard(card); err != nil {
		return card, err
	}
	switch req.TargetColumn {
	case store.ColumnTriaging, store.ColumnFixing, store.ColumnNeedsHuman, store.ColumnOutOfScope, store.ColumnPendingVerify:
	default:
		return card, fmt.Errorf("%w: cannot move to %q", ErrInvalidTransition, req.TargetColumn)
	}
	card.ColumnStatus = req.TargetColumn
	if err := e.updateMutableCard(ctx, card); err != nil {
		return card, err
	}
	if strings.TrimSpace(req.Note) != "" {
		_, err = e.db.CreateAuditLog(ctx, store.AuditLog{
			Action: "move_bug", Actor: e.currentConfig().OwnerOpenID, BugID: card.ID,
			Details: string(req.TargetColumn) + "\n" + req.Note,
		})
		if err != nil {
			return card, fmt.Errorf("record move note: %w", err)
		}
	}
	return e.db.GetBugCard(ctx, card.ID)
}

func (e *Engine) updateMutableCard(ctx context.Context, card store.BugCard) error {
	err := e.db.UpdateMutableBugCard(ctx, card)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: card %q is no longer mutable", ErrInvalidTransition, card.ID)
	}
	return err
}

func mutableCard(card store.BugCard) error {
	if card.ColumnStatus == store.ColumnResolved || card.ExternalSyncStatus == store.SyncInProgress {
		return fmt.Errorf("%w: card %q is resolved or syncing resolution", ErrInvalidTransition, card.ID)
	}
	return nil
}

func inboundProject(projects []config.BugProjectConfig, event gateway.InboundEvent) config.BugProjectConfig {
	matching := []config.BugProjectConfig{}
	enabled := []config.BugProjectConfig{}
	for _, project := range projects {
		if project.Enabled {
			enabled = append(enabled, project)
			if slices.Contains(project.FeishuChatIDs, event.ChatID) {
				matching = append(matching, project)
			}
		}
	}
	if len(matching) == 1 {
		return matching[0]
	}
	if len(matching) == 0 && event.ChatType == gateway.ChatDirect && len(enabled) == 1 {
		return enabled[0]
	}
	return config.BugProjectConfig{}
}

func mappedProject(projects []config.BugProjectConfig, card store.BugCard, workspace string) (config.BugProjectConfig, bool) {
	var matched config.BugProjectConfig
	for _, project := range projects {
		if !project.Enabled || (workspace != "" && filepath.Clean(project.WorkspaceRoot) != filepath.Clean(workspace)) {
			continue
		}
		if card.MeegleProjectKey != "" && project.MeegleProjectKey != card.MeegleProjectKey {
			continue
		}
		if card.MeegleProjectKey == "" && workspace == "" && card.SourceType == store.SourceLarkIM && !slices.Contains(project.FeishuChatIDs, card.SourceChatID) {
			continue
		}
		if matched.ID != "" {
			return config.BugProjectConfig{}, false
		}
		matched = project
	}
	return matched, matched.ID != ""
}
