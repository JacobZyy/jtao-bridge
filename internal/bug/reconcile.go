package bug

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/jtaocli"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

// RunReconciler polls immediately and continues until ctx is canceled.
// onResult can publish card and link changes or report transient poll errors.
func (e *Engine) RunReconciler(ctx context.Context, interval time.Duration, onResult func(changed bool, err error)) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		changed, err := e.ReconcileOnce(ctx)
		if onResult != nil && (changed || err != nil) {
			onResult(changed, err)
		} else if err != nil && ctx.Err() == nil {
			slog.Warn("reconcile bug work items", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (e *Engine) ReconcileOnce(ctx context.Context) (bool, error) {
	cards, err := e.db.ListBugCards(ctx)
	if err != nil {
		return false, err
	}
	changed := false
	var failures []error
	for _, card := range cards {
		if ctx.Err() != nil {
			failures = append(failures, ctx.Err())
			break
		}
		if mutableCard(card) != nil {
			continue
		}
		updated, err := e.reconcileCard(ctx, card.ID)
		changed = changed || updated
		if err != nil {
			failures = append(failures, fmt.Errorf("reconcile bug %q: %w", card.ID, err))
		}
	}
	return changed, errors.Join(failures...)
}

func (e *Engine) reconcileCard(ctx context.Context, id string) (bool, error) {
	unlock := e.lockCard(id)
	defer unlock()
	card, err := e.db.GetBugCard(ctx, id)
	if err != nil || mutableCard(card) != nil {
		return false, err
	}
	links, err := e.db.ListBugWorkItemLinks(ctx, id)
	if err != nil || len(links) == 0 {
		return false, err
	}

	var (
		changed    bool
		failedItem string
		pending    *jtaocli.WorkItem
		unfinished bool
		statuses   = make([]jtaocli.WorkStatus, len(links))
		failures   []error
	)
	for i, link := range links {
		queryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		status, err := e.work.Status(queryCtx, link.WorkspacePath, link.WorkItemID)
		cancel()
		if err != nil {
			failures = append(failures, fmt.Errorf("read work item %q: %w", link.WorkItemID, err))
			continue
		}
		statuses[i] = status
		updated := link
		updated.Title = status.WorkItem.Title
		updated.State = status.WorkItem.Status
		if updated != link {
			if err := e.db.UpdateBugWorkItemLink(ctx, updated); err != nil {
				failures = append(failures, fmt.Errorf("update link %q: %w", link.WorkItemID, err))
			} else {
				changed = true
			}
		}
		switch {
		case status.Verified():
		case status.WorkItem.Status == jtaocli.WorkMergePending:
			pending = &statuses[i].WorkItem
		case status.WorkItem.Status == jtaocli.WorkBlocked || status.WorkItem.Status == jtaocli.WorkCancelled:
			failedItem = fmt.Sprintf("Work item %q is %s.", link.WorkItemID, status.WorkItem.Status)
		case status.WorkItem.Status == jtaocli.WorkDone && status.DoneGate != nil:
			failedItem = fmt.Sprintf("Work item %q did not pass its completion checks.", link.WorkItemID)
		default:
			unfinished = true
		}
	}
	if _, running := e.activeRuns.Load(card.ID); running || len(failures) > 0 || (unfinished && pending == nil) || card.ColumnStatus != store.ColumnFixing {
		return changed, errors.Join(failures...)
	}
	if pending != nil {
		markMergePending(&card, *pending)
	} else if failedItem == "" {
		card.ColumnStatus = store.ColumnPendingVerify
		card.VerifyGuide, card.ResolutionReasonDraft = verificationDrafts(card, links, statuses)
	} else {
		markWorkNeedsHuman(&card, failedItem, "Can you review the linked jtao work item and confirm what remains?")
	}
	if err := e.updateMutableCard(ctx, card); err != nil {
		return changed, err
	}
	return true, nil
}

func verificationDrafts(card store.BugCard, links []store.BugWorkItemLink, statuses []jtaocli.WorkStatus) (string, string) {
	var guide, reason strings.Builder
	fmt.Fprintf(&guide, "Repeat the original reproduction steps for %q and confirm the reported symptom is gone.", card.Title)
	reason.WriteString("The linked jtao work passed its completion checks.")
	for i, link := range links {
		fmt.Fprintf(&guide, "\nReview the verification evidence for %s in %s.", link.WorkItemID, link.WorkspacePath)
		if link.CommitHash != "" && link.Branch != "" {
			fmt.Fprintf(&guide, " Verify commit %s on %s.", link.CommitHash, link.Branch)
		} else if link.CommitHash != "" {
			fmt.Fprintf(&guide, " Verify commit %s.", link.CommitHash)
		}
		fmt.Fprintf(&reason, "\n%s", link.WorkItemID)
		for _, node := range statuses[i].WorkItem.Nodes {
			if node.Status != "done" || node.Handoff == nil {
				continue
			}
			if summary := strings.TrimSpace(node.Handoff.Summary); summary != "" {
				fmt.Fprintf(&reason, "\n- %s", summary)
			}
			for _, step := range node.Handoff.NextSteps {
				if step = strings.TrimSpace(step); step != "" {
					fmt.Fprintf(&guide, "\n- %s", step)
				}
			}
		}
	}
	return guide.String(), reason.String()
}
