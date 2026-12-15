package resolver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

func TestSwitchRepoBranchesCreatesTrackingBranch(t *testing.T) {
	origin, repo := newCheckout(t)
	runGit(t, "-C", origin, "switch", "-c", "release/42")
	tip := advanceCheckout(t, origin, "release")
	writeCheckoutFile(t, repo, ".jtao/state", "keep")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	runGit(t, "-C", repo, "config", "remote.origin.uploadpack", `test "$GIT_TERMINAL_PROMPT" = 0 && git upload-pack`)
	results := SwitchRepoBranches(t.Context(), config.BugProjectConfig{
		WorkspaceRoot: repo, TargetBranch: "release/42",
		BoundRepos: []config.BoundRepo{
			{Name: "remote only", Branch: "release/42"},
			{Name: "web", WorkspaceRoot: alias},
			{WorkspaceRoot: repo, Branch: "release/42"},
		},
	})
	if len(results) != 1 || results[0].Status != BranchSwitched || results[0].Warning != "" ||
		results[0].WorkspaceRoot != repo || results[0].Name != "web" ||
		results[0].PreviousBranch != "main" || results[0].Branch != "release/42" {
		t.Fatalf("switch results = %+v", results)
	}
	checkCheckout(t, repo, "release/42", tip)
	if upstream := checkoutOutput(t, repo, "rev-parse", "--symbolic-full-name", "@{upstream}"); upstream != "refs/remotes/origin/release/42" {
		t.Fatalf("upstream = %q", upstream)
	}
	checkCheckoutFile(t, repo, ".jtao/state", "keep")
	checkCheckoutFile(t, repo, "tracked", "release")
}

func TestSwitchRepoBranchesFastForward(t *testing.T) {
	origin, repo := newCheckout(t)
	runGit(t, "-C", repo, "branch", "release")
	runGit(t, "-C", origin, "switch", "-c", "release")
	first := advanceCheckout(t, origin, "first")
	switchCheckout(t, repo, "release", BranchSwitched, "")
	checkCheckout(t, repo, "release", first)
	switchCheckout(t, repo, "release", BranchUpToDate, "")
	checkCheckout(t, repo, "release", first)

	second := advanceCheckout(t, origin, "second")
	switchCheckout(t, repo, "release", BranchUpdated, "")
	checkCheckout(t, repo, "release", second)
	checkCheckoutFile(t, repo, "tracked", "second")

	local := advanceCheckout(t, repo, "local only")
	switchCheckout(t, repo, "release", BranchAhead, "")
	checkCheckout(t, repo, "release", local)
}

func TestSwitchRepoBranchesDiverged(t *testing.T) {
	origin, repo := newCheckout(t)
	main := checkoutOutput(t, repo, "rev-parse", "HEAD")
	runGit(t, "-C", repo, "switch", "-c", "release")
	local := advanceCheckout(t, repo, "local")
	runGit(t, "-C", origin, "switch", "-c", "release")
	advanceCheckout(t, origin, "remote")

	switchCheckout(t, repo, "release", BranchSkipped, "diverged")
	checkCheckout(t, repo, "release", local)
	checkCheckoutFile(t, repo, "tracked", "local")
	runGit(t, "-C", repo, "switch", "main")
	switchCheckout(t, repo, "release", BranchSkipped, "diverged")
	checkCheckout(t, repo, "main", main)
	if got := checkoutOutput(t, repo, "rev-parse", "refs/heads/release"); got != local {
		t.Fatalf("diverged branch moved from %s to %s", local, got)
	}
}

func TestSwitchRepoBranchesDetachedHead(t *testing.T) {
	origin, repo := newCheckout(t)
	runGit(t, "-C", origin, "branch", "release")
	runGit(t, "-C", repo, "switch", "--detach")
	switchCheckout(t, repo, "release", BranchSwitched, "")
	runGit(t, "-C", repo, "switch", "--detach")
	local := advanceCheckout(t, repo, "detached work")
	switchCheckout(t, repo, "main", BranchSkipped, "detached")
	checkCheckout(t, repo, "", local)
}

func TestSwitchRepoBranchesProtectsLocalRef(t *testing.T) {
	origin, repo := newCheckout(t)
	runGit(t, "-C", origin, "switch", "-c", "release")
	advanceCheckout(t, origin, "remote")
	runGit(t, "-C", repo, "switch", "-c", "release")
	tip := advanceCheckout(t, repo, "local")
	runGit(t, "-C", repo, "switch", "main")
	runGit(t, "-C", repo, "symbolic-ref", "refs/remotes/origin/release", "refs/heads/release")
	results := SwitchRepoBranches(t.Context(), config.BugProjectConfig{WorkspaceRoot: repo, TargetBranch: "release"})
	if got := checkoutOutput(t, repo, "rev-parse", "refs/heads/release"); got != tip {
		t.Fatalf("fetch moved local branch from %s to %s", tip, got)
	}
	if len(results) != 1 || results[0].Status != BranchSkipped || results[0].Warning == "" {
		t.Fatalf("switch results = %+v", results)
	}
}

func TestSwitchRepoBranchesDirty(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		staged     bool
	}{
		{"modified", "tracked", false},
		{"staged", "tracked", true},
		{"untracked", "other\nfile", false},
		{"similar directory", ".jtao-extra/state", false},
		{"tracked jtao change", ".jtao/state", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, repo := newCheckout(t)
			runGit(t, "-C", origin, "branch", "release")
			runGit(t, "-C", repo, "config", "status.showUntrackedFiles", "no")
			writeCheckoutFile(t, repo, tc.path, "precious")
			if tc.staged {
				runGit(t, "-C", repo, "add", "--", tc.path)
			}
			head := checkoutOutput(t, repo, "rev-parse", "HEAD")
			before := checkoutOutput(t, repo, "status", "--porcelain", "-uall")
			switchCheckout(t, repo, "release", BranchSkipped, "dirty")
			checkCheckout(t, repo, "main", head)
			checkCheckoutFile(t, repo, tc.path, "precious")
			if got := checkoutOutput(t, repo, "status", "--porcelain", "-uall"); got != before {
				t.Fatalf("working tree changed from %q to %q", before, got)
			}
			if got := checkoutOutput(t, repo, "branch", "-r", "--list", "origin/release"); got != "" {
				t.Fatalf("fetched into a dirty repository: %q", got)
			}
		})
	}
}

func TestSwitchRepoBranchesProtectsLocalFiles(t *testing.T) {
	for _, tc := range []struct {
		name, branch, warning string
	}{
		{"switch", "release", "create tracking branch"},
		{"fast-forward", "main", "fast-forward"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, repo := newCheckout(t)
			if tc.branch != "main" {
				runGit(t, "-C", origin, "switch", "-c", tc.branch)
			}
			writeCheckoutFile(t, origin, ".jtao/state", "incoming")
			runGit(t, "-C", origin, "add", ".jtao/state")
			advanceCheckout(t, origin, "remote")
			writeCheckoutFile(t, repo, ".git/info/exclude", ".jtao/\n")
			writeCheckoutFile(t, repo, ".jtao/state", "local")
			head := checkoutOutput(t, repo, "rev-parse", "HEAD")
			switchCheckout(t, repo, tc.branch, BranchSkipped, tc.warning)
			checkCheckout(t, repo, "main", head)
			checkCheckoutFile(t, repo, ".jtao/state", "local")
		})
	}
}

func TestSwitchRepoBranchesUsesWorkspaceIndex(t *testing.T) {
	origin, repo := newCheckout(t)
	runGit(t, "-C", origin, "branch", "release")
	writeCheckoutFile(t, repo, "tracked", "staged")
	runGit(t, "-C", repo, "add", "tracked")
	writeCheckoutFile(t, repo, "tracked", "base")
	t.Run("inherited index", func(t *testing.T) {
		t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "unrelated-index"))
		runGit(t, "-C", repo, "read-tree", "HEAD")
		switchCheckout(t, repo, "release", BranchSkipped, "dirty")
	})
	checkCheckoutFile(t, repo, "tracked", "base")
	if got := checkoutOutput(t, repo, "show", ":tracked"); got != "staged" {
		t.Fatalf("index = %q, want staged", got)
	}
}

func TestSwitchRepoBranchesInProgress(t *testing.T) {
	origin, repo := newCheckout(t)
	runGit(t, "-C", origin, "branch", "release")
	linked := filepath.Join(t.TempDir(), "linked")
	runGit(t, "-C", repo, "worktree", "add", "-b", "working", linked)
	gitDir := checkoutOutput(t, linked, "rev-parse", "--absolute-git-dir")
	head := checkoutOutput(t, linked, "rev-parse", "HEAD")
	for _, marker := range []string{"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		t.Run(marker, func(t *testing.T) {
			path := filepath.Join(gitDir, marker)
			if strings.HasPrefix(marker, "rebase-") {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				writeCheckoutFile(t, gitDir, marker, head+"\n")
			}
			switchCheckout(t, linked, "release", BranchSkipped, marker)
			checkCheckout(t, linked, "working", head)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSwitchRepoBranchesSkipsInvalidTargets(t *testing.T) {
	origin, repo := newCheckout(t)
	runGit(t, "-C", origin, "branch", "release")
	runGit(t, "-C", repo, "switch", "-c", "other")
	runGit(t, "-C", repo, "switch", "main")
	head := checkoutOutput(t, repo, "rev-parse", "HEAD")
	switchCheckout(t, repo, "", BranchSkipped, "")
	for _, branch := range []string{"bad..name", "--force", " release", "HEAD", "@{-1}"} {
		switchCheckout(t, repo, branch, BranchSkipped, "invalid")
	}
	switchCheckout(t, t.TempDir(), "release", BranchSkipped, "Git worktree root")
	nested := filepath.Join(repo, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	switchCheckout(t, nested, "release", BranchSkipped, "Git worktree root")
	checkCheckout(t, repo, "main", head)
}

func TestSwitchRepoBranchesConflictingTargets(t *testing.T) {
	origin, repo := newCheckout(t)
	runGit(t, "-C", origin, "branch", "release")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	otherOrigin, other := newCheckout(t)
	runGit(t, "-C", otherOrigin, "branch", "feature")
	results := SwitchRepoBranches(t.Context(), config.BugProjectConfig{
		WorkspaceRoot: alias, TargetBranch: "main",
		BoundRepos: []config.BoundRepo{
			{WorkspaceRoot: repo, Branch: "release"},
			{WorkspaceRoot: other, Branch: "feature", RepoRole: config.RepoRoleBackend},
		},
	})
	if len(results) != 2 || results[0].Status != BranchSkipped || !strings.Contains(results[0].Warning, "conflicting") ||
		results[1].Status != BranchSwitched || results[1].Warning != "" {
		t.Fatalf("switch results = %+v", results)
	}
	if got := checkoutOutput(t, repo, "branch", "-r", "--list", "origin/release"); got != "" {
		t.Fatalf("fetched despite conflicting targets: %q", got)
	}
	checkCheckout(t, repo, "main", checkoutOutput(t, origin, "rev-parse", "main"))
	checkCheckout(t, other, "feature", checkoutOutput(t, otherOrigin, "rev-parse", "feature"))
}

func TestSwitchRepoBranchesFetchFailure(t *testing.T) {
	origin, repo := newCheckout(t)
	head := checkoutOutput(t, repo, "rev-parse", "HEAD")
	runGit(t, "-C", repo, "branch", "release")
	runGit(t, "-C", repo, "update-ref", "refs/remotes/origin/release", head)
	runGit(t, "-C", origin, "tag", "release")
	switchCheckout(t, repo, "release", BranchSkipped, "fetch origin/release")
	checkCheckout(t, repo, "main", head)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got := SwitchRepoBranches(ctx, config.BugProjectConfig{WorkspaceRoot: repo, TargetBranch: "main"})
	if len(got) != 1 || got[0].Status != BranchSkipped || !strings.Contains(got[0].Warning, context.Canceled.Error()) {
		t.Fatalf("canceled switch = %+v", got)
	}
}

// Use a local origin so tests can advance its branches independently of the clone.
func newCheckout(t *testing.T) (string, string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin, repo := filepath.Join(dir, "origin"), filepath.Join(dir, "local repo")
	runGit(t, "init", "-q", "-b", "main", origin)
	advanceCheckout(t, origin, "base")
	runGit(t, "clone", "-q", origin, repo)
	return origin, repo
}

func advanceCheckout(t *testing.T, repo, content string) string {
	t.Helper()
	writeCheckoutFile(t, repo, "tracked", content)
	runGit(t, "-C", repo, "add", "tracked")
	runGit(t, "-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--no-gpg-sign", "-qm", content)
	return checkoutOutput(t, repo, "rev-parse", "HEAD")
}

func checkoutOutput(t *testing.T, repo string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func writeCheckoutFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkCheckoutFile(t *testing.T, repo, name, want string) {
	t.Helper()
	if data, err := os.ReadFile(filepath.Join(repo, name)); err != nil || string(data) != want {
		t.Fatalf("%s = %q, %v, want %q", name, data, err, want)
	}
}

func checkCheckout(t *testing.T, repo, branch, tip string) {
	t.Helper()
	if got := checkoutOutput(t, repo, "branch", "--show-current"); got != branch {
		t.Errorf("branch = %q, want %q", got, branch)
	}
	if got := checkoutOutput(t, repo, "rev-parse", "HEAD"); got != tip {
		t.Errorf("HEAD = %q, want %q", got, tip)
	}
}

func switchCheckout(t *testing.T, repo, branch string, want BranchSwitchStatus, warning string) {
	t.Helper()
	results := SwitchRepoBranches(t.Context(), config.BugProjectConfig{WorkspaceRoot: repo, TargetBranch: branch})
	if len(results) != 1 || results[0].Status != want || !strings.Contains(results[0].Warning, warning) ||
		(warning == "" && results[0].Warning != "") {
		t.Fatalf("switch to %q = %+v, want %s with warning %q", branch, results, want, warning)
	}
}
