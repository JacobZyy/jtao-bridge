package bug

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	canonical, err := filepath.EvalSymlinks(override.WorkspaceRoot)
	if err != nil {
		t.Fatal(err)
	}
	got, err := engine.DispatchFix(t.Context(), DispatchRequest{
		BugID: card.ID, WorkspaceRoot: override.WorkspaceRoot, DeliveryMode: config.DeliveryModeBranchRelease,
		ObjectiveOverride: "Check the keyboard flow",
	})
	if err != nil || got.ColumnStatus != store.ColumnFixing || got.WorkspaceRoot != canonical {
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

func TestDispatchUsesMatchedRepoForCreationLinkAndSolo(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		auto, override, alias bool
		projectRole, repoRole config.RepoRole
		branch                string
	}{
		{name: "stored target", projectRole: config.RepoRoleFrontend, branch: "release/mobile"},
		{name: "equivalent override", alias: true, projectRole: config.RepoRoleFullstack},
		{name: "explicit frontend on backend project", projectRole: config.RepoRoleBackend, repoRole: config.RepoRoleFrontend, branch: "web"},
		{name: "switch to bound repo", override: true, projectRole: config.RepoRoleFrontend, repoRole: config.RepoRoleFullstack, branch: "mobile"},
		{name: "auto without primary", auto: true, projectRole: config.RepoRoleFrontend, branch: "release/mobile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(t.TempDir(), "mobile")
			if err := os.Symlink(root, alias); err != nil {
				t.Fatal(err)
			}
			var created jtaocli.CreateRequest
			var soloWorkspace, soloID, baseRef string
			worker := workStub{
				create: func(_ context.Context, req jtaocli.CreateRequest) (jtaocli.WorkItem, error) {
					created = req
					return jtaocli.WorkItem{ID: req.ID, Title: req.Title}, nil
				},
				run: func(_ context.Context, workspace, id string, opts jtaocli.SoloOptions) (jtaocli.SoloResult, error) {
					soloWorkspace, soloID, baseRef = workspace, id, opts.BaseRef
					var result jtaocli.SoloResult
					result.Run.Status = jtaocli.WorkDone
					return result, nil
				},
			}
			classified := 0
			engine, cfg := engineFixture(t, tc.auto, classifyFunc(func(_ context.Context, p config.BugProjectConfig, report boundary.Report) boundary.Result {
				classified++
				if tc.override && (p.WorkspaceRoot != root || p.TargetBranch != tc.branch || p.RepoRole != tc.repoRole ||
					len(p.BoundRepos) != 0 || len(report.ImagePaths) != 1) {
					t.Fatalf("override was not verified in isolation with attachments: %+v, %+v", p, report)
				}
				finding := frontendFinding()
				finding.TargetWorkspaceRoot = root
				finding.EvidenceRefs = []string{"file:src/Mobile.tsx:8"}
				return finding
			}), worker)
			project := &cfg.Projects[0]
			project.RepoRole, project.TargetBranch = tc.projectRole, "desktop"
			project.BoundRepos = []config.BoundRepo{{Name: "mobile", WorkspaceRoot: alias, Branch: tc.branch, RepoRole: tc.repoRole}}
			if tc.auto {
				project.WorkspaceRoot = ""
				if handled, err := engine.HandleInbound(t.Context(), groupMessage("om_mobile", "Bug: mobile selector is broken")); !handled || err != nil {
					t.Fatalf("automatic dispatch = %t, %v", handled, err)
				}
			} else {
				card := addCard(t, engine, cfg, store.ColumnTriaging)
				req := DispatchRequest{BugID: card.ID}
				if tc.override || tc.alias {
					req.WorkspaceRoot = alias
				}
				if tc.override {
					card.MeegleWorkItemID, card.Description = "42", "![shot](https://img.test/a.jpg)"
					engine.CacheDir = t.TempDir()
					engine.Downloader = downloadFunc(func(_, _, _, path string) error {
						return os.WriteFile(path, []byte("screenshot"), 0o600)
					})
				} else {
					card.WorkspaceRoot = root
				}
				if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
					t.Fatal(err)
				}
				if _, err := engine.DispatchFix(t.Context(), req); err != nil {
					t.Fatal(err)
				}
			}
			engine.WaitForRuns()
			card := onlyCard(t, engine)
			links, err := engine.db.ListBugWorkItemLinks(t.Context(), card.ID)
			if err != nil || card.ColumnStatus != store.ColumnFixing || card.WorkspaceRoot != root ||
				len(links) != 1 || links[0].WorkspacePath != root || links[0].WorkItemID != created.ID ||
				created.Workspace != root || soloWorkspace != root || soloID != created.ID || baseRef != tc.branch {
				t.Fatalf("card = %+v, links = %+v (%v), create = %+v, Solo = %q %q %q", card, links, err, created, soloWorkspace, soloID, baseRef)
			}
			if tc.auto || tc.override {
				if classified != 1 || !strings.Contains(created.Objective, "file:src/Mobile.tsx:8") {
					t.Fatalf("expected fresh evidence from the target: %d calls, %s", classified, created.Objective)
				}
			} else if classified != 0 {
				t.Fatalf("reclassified an unchanged target %d times", classified)
			}
		})
	}
}

func TestDispatchRejectsUnsafeRepoBeforeVerification(t *testing.T) {
	engine, cfg := engineFixture(t, false, classifyFunc(func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result {
		t.Fatal("classified an ineligible target")
		return boundary.Result{}
	}), nil)
	card := addCard(t, engine, cfg, store.ColumnTriaging)
	project := &cfg.Projects[0]
	project.StoryWorkspaceRoot = t.TempDir()
	backend, unknown, missing := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "missing")
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "unmapped")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	project.BoundRepos = []config.BoundRepo{
		{WorkspaceRoot: backend, RepoRole: config.RepoRoleBackend}, {WorkspaceRoot: unknown, RepoRole: "other"},
		{WorkspaceRoot: missing}, {WorkspaceRoot: file}, {WorkspaceRoot: "."},
	}
	for _, path := range []string{backend, unknown, missing, file, ".", link, project.StoryWorkspaceRoot, t.TempDir()} {
		if _, err := engine.DispatchFix(t.Context(), DispatchRequest{BugID: card.ID, WorkspaceRoot: path}); !errors.Is(err, ErrUnsafeDispatch) {
			t.Fatalf("override %q = %v", path, err)
		}
		card.WorkspaceRoot = path
		if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.DispatchFix(t.Context(), DispatchRequest{BugID: card.ID}); !errors.Is(err, ErrUnsafeDispatch) {
			t.Fatalf("stored target %q = %v", path, err)
		}
	}
}

func TestDispatchOverrideCannotRedirectVerifiedFix(t *testing.T) {
	engine, cfg := engineFixture(t, false, nil, nil)
	card := addCard(t, engine, cfg, store.ColumnTriaging)
	target := t.TempDir()
	cfg.Projects[0].BoundRepos = []config.BoundRepo{{WorkspaceRoot: target}}
	engine.classifier = classifyFunc(func(context.Context, config.BugProjectConfig, boundary.Report) boundary.Result {
		result := frontendFinding()
		result.TargetWorkspaceRoot = card.WorkspaceRoot
		return result
	})
	if _, err := engine.DispatchFix(t.Context(), DispatchRequest{BugID: card.ID, WorkspaceRoot: target}); !errors.Is(err, ErrUnsafeDispatch) {
		t.Fatalf("mismatched verification = %v", err)
	}
	if got := onlyCard(t, engine); got.WorkspaceRoot != card.WorkspaceRoot || got.ColumnStatus != card.ColumnStatus {
		t.Fatalf("redirect changed the card: %+v", got)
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

func TestSoloFailureWithPendingMerge(t *testing.T) {
	worker := workStub{
		run: func(context.Context, string, string, jtaocli.SoloOptions) (jtaocli.SoloResult, error) {
			return jtaocli.SoloResult{}, errors.New("exit status 1")
		},
		status: func(_ context.Context, _, id string) (jtaocli.WorkStatus, error) {
			status := itemStatus(id, jtaocli.WorkMergePending, true)
			status.WorkItem.ConflictFiles = []string{"checkout.go"}
			return status, nil
		},
	}
	engine, cfg := engineFixture(t, false, nil, worker)
	card := addCard(t, engine, cfg, store.ColumnFixing)
	link := store.BugWorkItemLink{BugID: card.ID, WorkspacePath: card.WorkspaceRoot, WorkItemID: "fix-1", State: "running"}
	if err := engine.db.CreateBugWorkItemLink(t.Context(), link); err != nil {
		t.Fatal(err)
	}
	engine.runSolo(link, jtaocli.SoloOptions{})
	got := onlyCard(t, engine)
	saved, err := engine.db.GetBugWorkItemLink(t.Context(), card.ID, card.WorkspaceRoot, link.WorkItemID)
	if err != nil || saved.State != jtaocli.WorkMergePending || got.ColumnStatus != store.ColumnNeedsHuman || !strings.Contains(got.TriageSummary, "checkout.go") || got.ExternalSyncStatus != store.SyncNotSynced {
		t.Fatalf("card = %+v, link = %+v, error = %v", got, saved, err)
	}
}
