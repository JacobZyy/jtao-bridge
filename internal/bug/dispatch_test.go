package bug

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/jtaocli"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func TestDispatchVerifiesWorkspaceOverrideBeforeCreatingWork(t *testing.T) {
	var requestedWorkspace string
	worker := workStub{
		create: func(_ context.Context, req jtaocli.CreateRequest) (jtaocli.WorkItem, error) {
			if requestedWorkspace != req.Workspace || !strings.Contains(req.Objective, "branch_release") ||
				!strings.Contains(req.Objective, "Check the keyboard flow") {
				t.Fatalf("unexpected work create request: %+v", req)
			}
			return jtaocli.WorkItem{ID: req.ID, Title: req.Title, Status: "active"}, nil
		},
		run: func(_ context.Context, _, id string, opts jtaocli.SoloOptions) (jtaocli.SoloResult, error) {
			if opts.BaseRef != "release/v2" || opts.DeliveryMode != config.DeliveryModeBranchRelease {
				t.Errorf("Solo options = %+v", opts)
			}
			var result jtaocli.SoloResult
			result.Run.WorkItemID, result.Run.Status = id, jtaocli.WorkDone
			return result, nil
		},
	}
	engine, cfg := engineFixture(t, false, classifyFunc(func(_ context.Context, project config.BugProjectConfig, _ boundary.Report) boundary.Result {
		requestedWorkspace = project.WorkspaceRoot
		return frontendFinding()
	}), worker)
	card := addCard(t, engine, cfg, store.ColumnTriaging)
	if _, err := engine.DispatchFix(t.Context(), DispatchRequest{BugID: card.ID, WorkspaceRoot: t.TempDir()}); !errors.Is(err, ErrUnsafeDispatch) {
		t.Fatalf("an unmapped workspace was accepted: %v", err)
	}
	override := cfg.Projects[0]
	override.ID = "web-v2"
	override.WorkspaceRoot = t.TempDir()
	override.TargetBranch = "release/v2"
	cfg.Projects = append(cfg.Projects, override)
	engine.currentConfig = func() config.Config { return cfg }
	got, err := engine.DispatchFix(t.Context(), DispatchRequest{
		BugID: card.ID, WorkspaceRoot: override.WorkspaceRoot, DeliveryMode: config.DeliveryModeBranchRelease,
		ObjectiveOverride: "Check the keyboard flow",
	})
	if err != nil || got.ColumnStatus != store.ColumnFixing || got.WorkspaceRoot != override.WorkspaceRoot {
		t.Fatalf("dispatch override = %+v, %v", got, err)
	}
	waitForSolo(t, engine, card.ID)
}

func TestDispatchRequiresLocalMappingForStory(t *testing.T) {
	engine, cfg := engineFixture(t, false, nil, nil)
	cfg.Projects[0].WorkspaceRoot = ""
	cfg.Projects[0].MeegleStoryID = "42"
	card := addCard(t, engine, cfg, store.ColumnTriaging)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.DispatchFix(t.Context(), DispatchRequest{BugID: card.ID}); !errors.Is(err, ErrUnsafeDispatch) {
		t.Fatalf("dispatch without a local mapping = %v, want %v", err, ErrUnsafeDispatch)
	}
}

func TestDispatchFailureIsRecordedWithoutLosingTheIMReport(t *testing.T) {
	failure := errors.New("jtao executable is unavailable")
	worker := workStub{
		create: func(context.Context, jtaocli.CreateRequest) (jtaocli.WorkItem, error) {
			return jtaocli.WorkItem{}, failure
		},
		status: func(context.Context, string, string) (jtaocli.WorkStatus, error) {
			return jtaocli.WorkStatus{}, failure
		},
	}
	engine, _ := engineFixture(t, true, classifyFunc(func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result {
		return frontendFinding()
	}), worker)
	if handled, err := engine.HandleInbound(t.Context(), groupMessage("om_bug", "The checkout button is broken")); !handled || err != nil {
		t.Fatalf("handle inbound = %t, %v", handled, err)
	}
	card := onlyCard(t, engine)
	if card.ColumnStatus != store.ColumnNeedsHuman || !strings.Contains(card.TriageSummary, failure.Error()) || len(card.DecisionQuestions) != 1 {
		t.Fatalf("dispatch failure was not recorded: %+v", card)
	}
}
