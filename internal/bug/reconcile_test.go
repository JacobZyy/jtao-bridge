package bug

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/jtaocli"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func TestReconcileRequiresSuccessfulChecksForEveryLink(t *testing.T) {
	failure := errors.New("jtao is temporarily unavailable")
	for _, tc := range []struct {
		name   string
		status jtaocli.WorkStatus
		err    error
		column store.ColumnStatus
	}{
		{"queued", itemStatus("fix-b", "active", false), nil, store.ColumnFixing},
		{"merge pending", itemStatus("fix-b", jtaocli.WorkMergePending, true), nil, store.ColumnNeedsHuman},
		{"done without checks", itemStatus("fix-b", jtaocli.WorkDone, false), nil, store.ColumnNeedsHuman},
		{"blocked", itemStatus("fix-b", jtaocli.WorkBlocked, false), nil, store.ColumnNeedsHuman},
		{"cancelled", itemStatus("fix-b", jtaocli.WorkCancelled, false), nil, store.ColumnNeedsHuman},
		{"poll failed", jtaocli.WorkStatus{}, failure, store.ColumnFixing},
		{"all verified", itemStatus("fix-b", jtaocli.WorkDone, true), nil, store.ColumnPendingVerify},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := workStub{status: func(_ context.Context, _, id string) (jtaocli.WorkStatus, error) {
				if id == "fix-b" {
					return tc.status, tc.err
				}
				return itemStatus(id, jtaocli.WorkDone, true), nil
			}}
			engine, cfg := engineFixture(t, false, nil, worker)
			card := addCard(t, engine, cfg, store.ColumnFixing)
			for _, id := range []string{"fix-a", "fix-b"} {
				link := store.BugWorkItemLink{BugID: card.ID, WorkspacePath: card.WorkspaceRoot, WorkItemID: id, State: "running"}
				if err := engine.db.CreateBugWorkItemLink(t.Context(), link); err != nil {
					t.Fatal(err)
				}
			}
			if changed, err := engine.ReconcileOnce(t.Context()); !changed || !errors.Is(err, tc.err) {
				t.Fatalf("reconcile result = %t, %v", changed, err)
			}
			got := onlyCard(t, engine)
			if got.ColumnStatus != tc.column {
				t.Fatalf("reconciled = %+v, expected %s", got, tc.column)
			}
			if got.ExternalSyncStatus != store.SyncNotSynced || got.ResolutionReasonFinal != "" {
				t.Fatalf("reconciliation resolved the card: %+v", got)
			}
		})
	}
}

func TestBackgroundReconcilerPublishesAndStops(t *testing.T) {
	engine, cfg := engineFixture(t, false, nil, workStub{status: func(_ context.Context, _, id string) (jtaocli.WorkStatus, error) {
		return itemStatus(id, jtaocli.WorkDone, true), nil
	}})
	card := addCard(t, engine, cfg, store.ColumnFixing)
	if err := engine.db.CreateBugWorkItemLink(t.Context(), store.BugWorkItemLink{
		BugID: card.ID, WorkspacePath: card.WorkspaceRoot, WorkItemID: "fix-1", State: "running",
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	notified := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		engine.RunReconciler(ctx, time.Hour, func(changed bool, err error) {
			notified <- err
			if !changed {
				t.Error("reconciler did not report the changed card")
			}
			cancel()
		})
	}()
	select {
	case err := <-notified:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reconciler did not perform the initial poll")
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("reconciler did not stop on cancellation")
	}
	if got := onlyCard(t, engine); got.ColumnStatus != store.ColumnPendingVerify {
		t.Fatalf("background reconciliation = %+v", got)
	}
}

func TestReconcileMergePendingSummary(t *testing.T) {
	for _, tc := range []struct {
		name             string
		conflicts, dirty []string
		message, want    string
	}{
		{"conflicts", []string{"a.go", "b.go", "c.go", "d.go"}, nil, "merge failed", " Conflicting files: a.go, b.go, c.go (+1 more)"},
		{"dirty", nil, []string{"local.go"}, "", " Uncommitted changes: local.go"},
		{"error", nil, nil, "cannot merge\nbranch", " cannot merge branch"},
		{"no details", nil, nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, cfg := engineFixture(t, false, nil, workStub{status: func(_ context.Context, _, id string) (jtaocli.WorkStatus, error) {
				status := itemStatus(id, jtaocli.WorkMergePending, true)
				status.WorkItem.ConflictFiles = tc.conflicts
				status.WorkItem.DirtyFiles = tc.dirty
				status.WorkItem.IntegrationError = tc.message
				return status, nil
			}})
			card := addCard(t, engine, cfg, store.ColumnFixing)
			link := store.BugWorkItemLink{BugID: card.ID, WorkspacePath: card.WorkspaceRoot, WorkItemID: "fix-1", State: "running"}
			if err := engine.db.CreateBugWorkItemLink(t.Context(), link); err != nil {
				t.Fatal(err)
			}
			if changed, err := engine.ReconcileOnce(t.Context()); err != nil || !changed {
				t.Fatalf("reconcile = %t, %v", changed, err)
			}
			got := onlyCard(t, engine)
			if got.ColumnStatus != store.ColumnNeedsHuman || got.TriageSummary != `Work item "fix-1" is awaiting merge.`+tc.want || len(got.DecisionQuestions) != 1 || got.ExternalSyncStatus != store.SyncNotSynced {
				t.Fatalf("card = %+v", got)
			}
			if changed, err := engine.ReconcileOnce(t.Context()); err != nil || changed {
				t.Fatalf("repeat = %t, %v", changed, err)
			}
		})
	}
}
