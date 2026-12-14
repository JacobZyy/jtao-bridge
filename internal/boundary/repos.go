package boundary

import (
	"cmp"
	"os"
	"path/filepath"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

type CandidateRepo struct {
	Name          string          `json:"name"`
	WorkspaceRoot string          `json:"workspaceRoot"`
	Branch        string          `json:"branch,omitempty"`
	RepoRole      config.RepoRole `json:"repoRole"`
}

// CanonicalWorkspace returns an empty string for unavailable or non-local roots.
func CanonicalWorkspace(path string) string {
	if !filepath.IsAbs(path) {
		return ""
	}
	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return ""
	}
	return root
}

func localCandidates(project config.BugProjectConfig) []CandidateRepo {
	var repos []CandidateRepo
	seen := make(map[string]bool)
	add := func(repo CandidateRepo) {
		if repo.RepoRole != config.RepoRoleFrontend && repo.RepoRole != config.RepoRoleFullstack {
			return
		}
		root := CanonicalWorkspace(repo.WorkspaceRoot)
		if root == "" || seen[root] {
			return
		}
		seen[root] = true
		repo.WorkspaceRoot = root
		repo.Name = cmp.Or(repo.Name, filepath.Base(root))
		repos = append(repos, repo)
	}
	add(CandidateRepo{
		Name: project.Name, WorkspaceRoot: project.WorkspaceRoot,
		Branch: project.TargetBranch, RepoRole: project.RepoRole,
	})
	for _, repo := range project.BoundRepos {
		add(CandidateRepo{
			Name: repo.Name, WorkspaceRoot: repo.WorkspaceRoot,
			Branch: repo.Branch, RepoRole: cmp.Or(repo.RepoRole, project.RepoRole),
		})
	}
	return repos
}

// MappedRepo applies the same local frontend allowlist at dispatch as at triage.
func MappedRepo(project config.BugProjectConfig, workspace string) (CandidateRepo, bool) {
	return matchCandidate(localCandidates(project), workspace)
}

func matchCandidate(candidates []CandidateRepo, workspace string) (CandidateRepo, bool) {
	root := CanonicalWorkspace(workspace)
	for _, repo := range candidates {
		if repo.WorkspaceRoot == root {
			return repo, true
		}
	}
	return CandidateRepo{}, false
}
