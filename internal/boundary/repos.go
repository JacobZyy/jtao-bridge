package boundary

import (
	"cmp"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

const maxMatchedRepos = 3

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

func localRepos(project config.BugProjectConfig) (frontendCandidates, referenceRepos []CandidateRepo) {
	primary := CandidateRepo{
		Name: project.Name, WorkspaceRoot: CanonicalWorkspace(project.WorkspaceRoot),
		Branch: project.TargetBranch, RepoRole: project.RepoRole,
	}
	bound := []CandidateRepo{primary}
	seen := make(map[string]bool)
	for _, binding := range project.BoundRepos {
		root := CanonicalWorkspace(binding.WorkspaceRoot)
		if root == "" || seen[root] {
			continue
		}
		repo := CandidateRepo{
			Name: cmp.Or(binding.Name, filepath.Base(root)), WorkspaceRoot: root,
			Branch: binding.Branch, RepoRole: cmp.Or(binding.RepoRole, project.RepoRole),
		}
		// Reserve explicit backend roots before considering any frontend aliases.
		if binding.RepoRole == config.RepoRoleBackend {
			seen[root] = true
			referenceRepos = append(referenceRepos, repo)
			continue
		}
		if root == primary.WorkspaceRoot && (repo.RepoRole == config.RepoRoleFrontend || repo.RepoRole == config.RepoRoleFullstack) {
			// Prefer the repository's own identity over a story display name.
			// A manual target branch still takes precedence for dispatch.
			if binding.RepoRole != "" {
				bound[0].Name = cmp.Or(binding.Name, primary.Name)
				bound[0].RepoRole = binding.RepoRole
			} else {
				bound[0].Name = cmp.Or(primary.Name, binding.Name)
			}
			bound[0].Branch = cmp.Or(primary.Branch, binding.Branch)
			continue
		}
		bound = append(bound, repo)
	}
	for _, repo := range bound {
		if repo.WorkspaceRoot == "" || seen[repo.WorkspaceRoot] ||
			(repo.RepoRole != config.RepoRoleFrontend && repo.RepoRole != config.RepoRoleFullstack) {
			continue
		}
		seen[repo.WorkspaceRoot] = true
		repo.Name = cmp.Or(repo.Name, filepath.Base(repo.WorkspaceRoot))
		frontendCandidates = append(frontendCandidates, repo)
	}
	return frontendCandidates, referenceRepos
}

var (
	modulePrefix = regexp.MustCompile(`^(?:(?:\[[^\]]+\]|【[^】]+】|\([^)]+\))\s*)+|^[\pL\pN._/-]+\s*[:：]`)
	repoToken    = regexp.MustCompile(`[a-z0-9]+(?:[._-][a-z0-9]+)*|[\pL\pN]+`)
)

// Rank the structured bindings behind STORY_REPOS.md. A match is a search
// hint only: the manifest and report cannot grant access to additional roots.
func rankCandidateRepos(report Report, project config.BugProjectConfig) (frontendCandidates, referenceRepos []CandidateRepo) {
	frontendCandidates, referenceRepos = localRepos(project)
	weights := make(map[string]int)
	index := func(text string, weight int) {
		for _, token := range repoToken.FindAllString(strings.ToLower(text), -1) {
			weights[token] = max(weights[token], weight)
			for _, part := range repoSegments(token) {
				weights[part] = max(weights[part], weight)
			}
		}
	}
	index(report.Description+" "+report.ExtraContext, 1)
	index(report.Title, 4)
	index(modulePrefix.FindString(strings.TrimSpace(report.Title)), 12)

	rank := func(repos []CandidateRepo) {
		scores := make(map[string]int, len(repos))
		for _, repo := range repos {
			name := strings.ToLower(repo.Name)
			base := strings.ToLower(filepath.Base(repo.WorkspaceRoot))
			// Reward an exact name or directory match in addition to shared segments.
			score := max(weights[name], weights[base])
			seen := make(map[string]bool)
			for _, part := range repoSegments(name + " " + base) {
				if !seen[part] {
					score += weights[part]
					seen[part] = true
				}
			}
			scores[repo.WorkspaceRoot] = score
		}
		slices.SortStableFunc(repos, func(a, b CandidateRepo) int {
			return cmp.Compare(scores[b.WorkspaceRoot], scores[a.WorkspaceRoot])
		})
	}
	// Keep the full frontend allowlist: screenshots may outweigh the text.
	rank(frontendCandidates)
	rank(referenceRepos)
	return frontendCandidates, referenceRepos[:min(len(referenceRepos), maxMatchedRepos)]
}

func repoSegments(name string) []string {
	return strings.FieldsFunc(name, func(r rune) bool { return strings.ContainsRune("._- /", r) })
}

// MappedRepo applies the same local frontend allowlist at dispatch as at triage.
func MappedRepo(project config.BugProjectConfig, workspace string) (CandidateRepo, bool) {
	frontendCandidates, _ := localRepos(project)
	return matchCandidate(frontendCandidates, workspace)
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

// ValidatedMatches also covers classifiers that return only a target.
func (r Result) ValidatedMatches(project config.BugProjectConfig) []store.BugMatchedRepo {
	if r.TargetWorkspaceRoot == "" && len(r.MatchedRepos) == 0 {
		return []store.BugMatchedRepo{}
	}
	_, matches := r.resolveRepos(localRepos(project))
	return matches
}

func (r Result) resolveRepos(candidates, references []CandidateRepo) (CandidateRepo, []store.BugMatchedRepo) {
	// Only the explanation comes from the verifier. Resolve identity, role and
	// branch from the actual binding, and keep the target in the first slot.
	matches := make([]store.BugMatchedRepo, 0, maxMatchedRepos)
	seen := make(map[string]bool)
	add := func(repo CandidateRepo, reason string) {
		if seen[repo.WorkspaceRoot] || len(matches) == maxMatchedRepos {
			return
		}
		seen[repo.WorkspaceRoot] = true
		matches = append(matches, store.BugMatchedRepo{
			Name: repo.Name, WorkspaceRoot: repo.WorkspaceRoot, Branch: repo.Branch,
			RepoRole: repo.RepoRole, Reason: reason,
		})
	}
	target, ok := matchCandidate(candidates, r.TargetWorkspaceRoot)
	if ok {
		add(target, r.Reason)
	}
	allowed := slices.Concat(candidates, references)
	for _, match := range r.MatchedRepos {
		repo, ok := matchCandidate(allowed, match.WorkspaceRoot)
		if !ok {
			continue
		}
		reason := strings.TrimSpace(match.Reason)
		if repo.WorkspaceRoot == target.WorkspaceRoot && reason != "" {
			matches[0].Reason = reason
		}
		add(repo, reason)
	}
	return target, matches
}
