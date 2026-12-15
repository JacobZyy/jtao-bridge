package resolver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

type BranchSwitchStatus string

const (
	BranchSwitched BranchSwitchStatus = "switched"
	BranchUpdated  BranchSwitchStatus = "updated"
	BranchUpToDate BranchSwitchStatus = "up_to_date"
	BranchAhead    BranchSwitchStatus = "ahead"
	BranchSkipped  BranchSwitchStatus = "skipped"
)

type BranchSwitchResult struct {
	Name           string             `json:"name"`
	WorkspaceRoot  string             `json:"workspaceRoot"`
	Branch         string             `json:"branch"`
	PreviousBranch string             `json:"previousBranch,omitempty"`
	Status         BranchSwitchStatus `json:"status"`
	Warning        string             `json:"warning,omitempty"`
}

// SwitchRepoBranches returns one result per local checkout in binding order.
// A warning in one repository does not prevent the others from switching.
func SwitchRepoBranches(ctx context.Context, project config.BugProjectConfig) []BranchSwitchResult {
	var results []BranchSwitchResult
	seen := make(map[string]int)
	add := func(name, root, branch string) {
		if root == "" {
			return
		}
		if canonical, err := filepath.EvalSymlinks(root); err == nil {
			root = canonical
		}
		if i, ok := seen[root]; ok {
			r := &results[i]
			if r.Branch == "" {
				r.Branch = branch
			} else if branch != "" && branch != r.Branch {
				r.Warning = fmt.Sprintf("conflicting target branches %q and %q", r.Branch, branch)
			}
			return
		}
		seen[root] = len(results)
		results = append(results, BranchSwitchResult{
			Name: cmp.Or(name, filepath.Base(root)), WorkspaceRoot: root, Branch: branch, Status: BranchSkipped,
		})
	}
	// Resolve every alias before making any changes, including the primary binding.
	for _, repo := range project.BoundRepos {
		add(repo.Name, repo.WorkspaceRoot, repo.Branch)
	}
	add(project.Name, project.WorkspaceRoot, project.TargetBranch)

	for i := range results {
		r := &results[i]
		if r.Warning != "" || r.Branch == "" {
			continue
		}
		repoCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := switchRepoBranch(repoCtx, r); err != nil {
			r.Warning = cmp.Or(repoCtx.Err(), err).Error()
		}
		cancel()
	}
	return results
}

type checkoutGit func(args ...string) (string, error)

func gitForCheckout(ctx context.Context, root string) checkoutGit {
	// An inherited Git directory or index can redirect commands or hide staged changes.
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE":
			return true
		}
		return false
	})
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	return func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
		cmd.Env = env
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		return strings.TrimSuffix(string(out), "\n"), err
	}
}

func switchRepoBranch(ctx context.Context, r *BranchSwitchResult) error {
	if !filepath.IsAbs(r.WorkspaceRoot) {
		return errors.New("workspace must be an absolute path")
	}
	git := gitForCheckout(ctx, r.WorkspaceRoot)
	// Git also discovers repositories in parent directories. Only operate on
	// the bound root, using the worktree-specific Git directory for markers.
	paths, err := git("rev-parse", "--show-toplevel", "--absolute-git-dir")
	root, gitDir, ok := strings.Cut(paths, "\n")
	if err != nil || !ok || root != r.WorkspaceRoot {
		return errors.New("workspace is not a Git worktree root")
	}
	// --branch can expand checkout shorthand such as @{-1}. Require a literal.
	if name, err := git("check-ref-format", "--branch", r.Branch); err != nil || name != r.Branch || name == "@" {
		return fmt.Errorf("invalid target branch %q", r.Branch)
	}
	if err := git.checkWorktree(gitDir); err != nil {
		return err
	}

	local := "refs/heads/" + r.Branch
	remote := "refs/remotes/origin/" + r.Branch
	// Limit the fetch to this branch, even with custom origin fetch refspecs.
	if _, err := git("fetch", "--no-tags", "--no-prune", "--no-recurse-submodules", "--refmap=", "origin", local+":"+remote); err != nil {
		return fmt.Errorf("fetch origin/%s: %w", r.Branch, err)
	}
	// The fetch can take long enough for a user to start editing.
	if err := git.checkWorktree(gitDir); err != nil {
		return err
	}
	r.PreviousBranch, err = git("branch", "--show-current")
	if err != nil {
		return fmt.Errorf("inspect current branch: %w", err)
	}
	if r.PreviousBranch == "" {
		// A detached worktree is safe to leave only if another ref keeps its commits reachable.
		ref, err := git("for-each-ref", "--contains=HEAD", "--count=1", "--format=%(refname)", "refs/heads", "refs/remotes", "refs/tags")
		if err != nil || ref == "" {
			return errors.New("switching would leave detached HEAD without a reference")
		}
	}
	if _, err := git("show-ref", "--verify", "--quiet", local); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return fmt.Errorf("inspect local branch: %w", err)
		}
		if _, err := git("switch", "--no-overwrite-ignore", "--no-recurse-submodules", "--track", "-c", r.Branch, remote); err != nil {
			return fmt.Errorf("create tracking branch: %w", err)
		}
		r.Status = BranchSwitched
		return nil
	}
	return git.switchLocalBranch(r, local, remote)
}

func (git checkoutGit) switchLocalBranch(r *BranchSwitchResult, local, remote string) error {
	// Check divergence before leaving the current branch. A local-only lead
	// is safe to keep, but two independent histories require a user's choice.
	counts, err := git("rev-list", "--left-right", "--count", local+"..."+remote)
	sides := strings.Fields(counts)
	if err != nil || len(sides) != 2 {
		return errors.New("cannot compare local and origin branches")
	}
	ahead, behind := sides[0] != "0", sides[1] != "0"
	if ahead && behind {
		return fmt.Errorf("local branch has diverged from origin/%s", r.Branch)
	}
	if r.PreviousBranch != r.Branch {
		if _, err := git("switch", "--no-overwrite-ignore", "--no-recurse-submodules", "--no-guess", r.Branch); err != nil {
			return fmt.Errorf("switch branch: %w", err)
		}
		r.Status = BranchSwitched
	}
	if behind {
		if current, err := git("symbolic-ref", "--quiet", "HEAD"); err != nil || current != local {
			return errors.New("current branch changed before fast-forward")
		}
		if _, err := git("merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", remote); err != nil {
			return fmt.Errorf("fast-forward to origin/%s: %w", r.Branch, err)
		}
	}
	if r.PreviousBranch == r.Branch {
		switch {
		case behind:
			r.Status = BranchUpdated
		case ahead:
			r.Status = BranchAhead
		default:
			r.Status = BranchUpToDate
		}
	}
	return nil
}

func (git checkoutGit) checkWorktree(gitDir string) error {
	for _, marker := range []string{"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		_, err := os.Lstat(filepath.Join(gitDir, marker))
		if err == nil {
			return fmt.Errorf("Git operation in progress (%s)", marker)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check Git operation: %w", err)
		}
	}
	status, err := git("status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return fmt.Errorf("check working tree: %w", err)
	}
	for entry := range strings.SplitSeq(status, "\x00") {
		if entry != "" && !strings.HasPrefix(entry, "?? .jtao/") {
			return errors.New("dirty working tree has uncommitted changes")
		}
	}
	return nil
}
