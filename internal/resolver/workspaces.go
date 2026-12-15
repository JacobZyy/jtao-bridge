package resolver

import (
	"cmp"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

type localWorkspace struct {
	path       string
	origin     string
	isMainRepo bool
}

func MatchLocalWorkspaces(repos []ResolvedRepo, workspaceRoots []string, jtaoWorkspacesFile string) []config.BoundRepo {
	bound := make([]config.BoundRepo, 0, len(repos))
	if len(repos) == 0 {
		return bound
	}
	var workspaces []localWorkspace
	for _, repo := range repos {
		path := existingDirectory(repo.LocalPath)
		if path == "" {
			if workspaces == nil {
				workspaces = localWorkspaces(workspaceRoots, jtaoWorkspacesFile)
			}
			path = matchWorkspace(repo, workspaces)
		}
		bound = append(bound, config.BoundRepo{
			Name: repo.Name, WorkspaceRoot: path, Branch: repo.Branch, RepoRole: repo.RepoRole, GitURL: repo.GitURL, State: repo.State,
		})
	}
	return bound
}

func localWorkspaces(roots []string, workspacesFile string) []localWorkspace {
	if workspacesFile == "" {
		if home, err := os.UserHomeDir(); err == nil {
			workspacesFile = filepath.Join(home, ".jtao", "workspaces.json")
		}
	}
	workspaces := []localWorkspace{}
	seen := make(map[string]bool)
	add := func(path string) {
		path, err := filepath.Abs(path)
		if err != nil || seen[path] {
			return
		}
		gitInfo, err := os.Stat(filepath.Join(path, ".git"))
		if err != nil || (!gitInfo.IsDir() && !gitInfo.Mode().IsRegular()) {
			return
		}
		seen[path] = true
		origin, _ := exec.Command("git", "-C", path, "remote", "get-url", "origin").Output()
		workspaces = append(workspaces, localWorkspace{
			path: path, origin: strings.TrimSpace(string(origin)), isMainRepo: gitInfo.IsDir(),
		})
	}
	var saved struct {
		Workspaces []string `json:"workspaces"`
	}
	if data, err := os.ReadFile(workspacesFile); err == nil && json.Unmarshal(data, &saved) == nil {
		for _, path := range saved.Workspaces {
			if filepath.IsAbs(path) {
				add(path)
			}
		}
	}
	for _, root := range roots {
		add(root)
		for _, child := range workspaceDirectories(root) {
			add(child)
			for _, grandchild := range workspaceDirectories(child) {
				add(grandchild)
			}
		}
	}
	return workspaces
}

func workspaceDirectories(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var paths []string
	for _, entry := range entries {
		if entry.Name() != ".git" && (entry.IsDir() || entry.Type()&os.ModeSymlink != 0) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths
}

func existingDirectory(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	if info, err := os.Stat(abs); err == nil && info.IsDir() {
		return abs
	}
	return ""
}

func matchWorkspace(repo ResolvedRepo, workspaces []localWorkspace) string {
	gitURL := trimGitSuffix(repo.GitURL)
	gitName := remoteRepoName(gitURL)
	var mainNameMatch, worktreeURLMatch, worktreeNameMatch string
	for _, workspace := range workspaces {
		origin := trimGitSuffix(workspace.origin)
		if gitURL != "" && gitURL == origin {
			if workspace.isMainRepo {
				return workspace.path
			}
			worktreeURLMatch = cmp.Or(worktreeURLMatch, workspace.path)
			continue
		}
		dirName := filepath.Base(workspace.path)
		if (repo.Name != "" && (strings.EqualFold(dirName, repo.Name) || strings.EqualFold(remoteRepoName(origin), repo.Name))) ||
			(gitName != "" && strings.EqualFold(dirName, gitName)) {
			if workspace.isMainRepo {
				mainNameMatch = cmp.Or(mainNameMatch, workspace.path)
			} else {
				worktreeNameMatch = cmp.Or(worktreeNameMatch, workspace.path)
			}
		}
	}
	return cmp.Or(mainNameMatch, worktreeURLMatch, worktreeNameMatch)
}

func trimGitSuffix(remote string) string {
	remote = strings.TrimRight(remote, "/")
	if len(remote) >= 4 && strings.EqualFold(remote[len(remote)-4:], ".git") {
		return remote[:len(remote)-4]
	}
	return remote
}

func remoteRepoName(remote string) string {
	return remote[strings.LastIndexAny(remote, "/:")+1:]
}
