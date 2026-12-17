package bug

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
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

type MeegleProgress interface {
	TransitionInProgress(context.Context, *gateway.HumanApprovalToken, meegle.WorkItemRef) (bool, error)
	CommentAdd(context.Context, *gateway.HumanApprovalToken, meegle.WorkItemRef, string) error
}

// Engine can announce a fix. Only Resolver handles human-approved resolutions.
type Engine struct {
	lifetime      context.Context
	db            *store.Store
	currentConfig func() config.Config
	BindStory     StoryAutoBinder
	Meegle        MeegleProgress
	Downloader    AttachmentDownloader
	CacheDir      string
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
	cfg := e.currentConfig()
	if cfg.IsGroupChatMuted() && event.ChatType == gateway.ChatGroup {
		return false, nil
	}
	report, isBug := inboundReport(event)
	if !isBug {
		return false, nil
	}

	project := inboundProject(cfg.Projects, event.ChatID)
	id := sha256.Sum256([]byte(event.Channel + ":" + event.MessageID))
	card := store.BugCard{
		ID: fmt.Sprintf("bug_%x", id[:12]), SourceType: store.SourceLarkIM, SourceChatID: event.ChatID,
		SourceMessageID: event.MessageID, Reporter: event.SenderOpenID, Title: report.Title, Description: report.Description,
		MeegleProjectKey: project.MeegleProjectKey, WorkspaceRoot: project.WorkspaceRoot,
		ColumnStatus: store.ColumnTriaging, BoundaryVerdict: store.BoundaryUnknown, ExternalSyncStatus: store.SyncNotSynced,
		EvidenceRefs: []string{}, DecisionQuestions: []string{},
	}
	setCardStory(&card, project)
	unlock := e.lockCard(card.ID)
	defer unlock()
	if err := e.db.CreateBugCard(ctx, card); err != nil {
		return true, fmt.Errorf("create bug card: %w", err)
	}
	if cfg.EffectiveTriageMode() == config.TriageModeT3Thread {
		return true, nil
	}
	_, err := e.triage(ctx, card, project, report, cfg.AutoDispatchFix)
	return true, err
}

type TriageRequest struct {
	ForceHeadless bool   `json:"forceHeadless,omitempty"`
	BugID         string `json:"bugId"`
	ExtraContext  string `json:"extraContext,omitempty"`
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
	if cfg.EffectiveTriageMode() == config.TriageModeT3Thread && !req.ForceHeadless {
		card.ColumnStatus = store.ColumnTriaging
		card.BoundaryVerdict = store.BoundaryUnknown
		if err := e.updateMutableCard(ctx, card); err != nil {
			return card, err
		}
		return e.db.GetBugCard(ctx, card.ID)
	}
	project, _ := mappedProject(cfg.Projects, card, card.WorkspaceRoot)
	report := boundary.Report{Title: card.Title, Description: card.Description, ExtraContext: req.ExtraContext}
	return e.triage(ctx, card, project, report, cfg.AutoDispatchFix)
}

func (e *Engine) classify(ctx context.Context, card store.BugCard, project config.BugProjectConfig, report boundary.Report) boundary.Result {
	if card.MeegleWorkItemID != "" {
		description := meegle.ParseDescription(card.Description)
		if len(description.ImageURLs) > 0 {
			// Keep signed image URLs out of the prompt and bound the total wait for attachments.
			report.Description = description.Text
			downloadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			report.ImagePaths = DownloadTriageImages(downloadCtx, e.Downloader, e.CacheDir, card, description.ImageURLs)
			cancel()
		}
	}
	return e.classifier.Classify(ctx, project, report)
}

func (e *Engine) triage(ctx context.Context, card store.BugCard, project config.BugProjectConfig, report boundary.Report, autoDispatch bool) (store.BugCard, error) {
	result := e.classify(ctx, card, project, report)
	updated := applyTriage(card, project, result)
	if sameWorkspace(updated.WorkspaceRoot, card.WorkspaceRoot) && card.BoundaryVerdict == store.BoundaryFrontendLocal &&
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
	if !autoDispatch || e.currentConfig().EffectiveTriageMode() == config.TriageModeT3Thread || updated.BoundaryVerdict != store.BoundaryFrontendLocal || updated.ColumnStatus != store.ColumnTriaging {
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
	card.MatchedRepos = result.ValidatedMatches(project)
	card.HandoffDraft = result.HandoffDraft
	card.DecisionQuestions = result.DecisionQuestions
	card.VerifyGuide = ""
	card.ResolutionReasonDraft = ""
	if result.TargetWorkspaceRoot != "" {
		card.WorkspaceRoot = result.TargetWorkspaceRoot
	} else if project.WorkspaceRoot != "" {
		card.WorkspaceRoot = project.WorkspaceRoot
	}
	if project.MeegleProjectKey != "" {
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
	enteringFixing := req.TargetColumn == store.ColumnFixing && card.ColumnStatus != store.ColumnFixing
	card.ColumnStatus = req.TargetColumn
	if err := e.updateMutableCard(ctx, card); err != nil {
		return card, err
	}
	if enteringFixing {
		e.syncInProgress(ctx, card)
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

// syncInProgress runs under the card lock after local fixing has been committed.
// A space may require extra form fields, so a refused transition is advisory.
func (e *Engine) syncInProgress(ctx context.Context, card store.BugCard) {
	if card.AssistOnly || e.Meegle == nil || card.MeegleProjectKey == "" || card.MeegleWorkItemID == "" {
		return
	}
	project, _ := mappedProject(e.currentConfig().Projects, card, card.WorkspaceRoot)
	item := meegle.WorkItemRef{ProjectKey: card.MeegleProjectKey, WorkItemID: card.MeegleWorkItemID, WorkflowType: project.MeegleBugType}
	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	detail := "already IN PROGRESS"
	err := gateway.WithSystemInProgressTransition(item.ProjectKey, item.WorkItemID, func(token *gateway.HumanApprovalToken) error {
		changed, err := e.Meegle.TransitionInProgress(writeCtx, token, item)
		if err != nil || !changed {
			return err
		}
		if err := e.Meegle.CommentAdd(writeCtx, token, item, meegle.StartComment); err != nil {
			return fmt.Errorf("post Meegle start comment: %w", err)
		}
		detail = "transitioned to IN PROGRESS and posted start comment"
		return nil
	})
	recordCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	var syncError string
	if err != nil {
		syncError = err.Error()
		detail = syncError
	}
	if syncError != card.ExternalSyncError {
		if err := e.db.SetBugFixSyncError(recordCtx, card.ID, syncError); err != nil {
			slog.Warn("record Meegle start result", "bugId", card.ID, "error", err)
		}
	}
	e.auditMeegle(recordCtx, card.ID, "transition_meegle_in_progress", "system", detail)
}

func (e *Engine) auditMeegle(ctx context.Context, id, action, actor, detail string) {
	if _, err := e.db.CreateAuditLog(ctx, store.AuditLog{
		Action: action, Actor: actor, BugID: id, Details: detail,
	}); err != nil {
		slog.Warn("record Meegle audit", "bugId", id, "action", action, "error", err)
	}
}

func (e *Engine) updateMutableCard(ctx context.Context, card store.BugCard) error {
	err := e.db.UpdateMutableBugCard(ctx, card)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: card %q is no longer mutable", ErrInvalidTransition, card.ID)
	}
	return err
}

func mutableCard(card store.BugCard) error {
	if card.AssistOnly {
		return fmt.Errorf("%w: assistance card %q is read-only", ErrInvalidTransition, card.ID)
	}
	if card.ColumnStatus == store.ColumnResolved || card.ExternalSyncStatus == store.SyncInProgress {
		return fmt.Errorf("%w: card %q is resolved or syncing resolution", ErrInvalidTransition, card.ID)
	}
	return nil
}

func sameWorkspace(a, b string) bool {
	if a == b {
		return true
	}
	root := boundary.CanonicalWorkspace(a)
	return root != "" && root == boundary.CanonicalWorkspace(b)
}

func mappedProject(projects []config.BugProjectConfig, card store.BugCard, workspace string) (config.BugProjectConfig, bool) {
	project, ok := ProjectForCard(projects, card)
	if card.ProjectID != "" || (ok && project.MeegleStoryID != "") {
		return project, ok
	}
	// Space-wide workspaces can provide triage context without assigning a story.
	var matched config.BugProjectConfig
	for _, project := range projects {
		if !project.Enabled || project.MeegleStoryID != "" || (card.MeegleProjectKey != "" && project.MeegleProjectKey != card.MeegleProjectKey) {
			continue
		}
		if workspace != "" && workspace != project.WorkspaceRoot {
			if _, ok := boundary.MappedRepo(project, workspace); !ok {
				continue
			}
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
