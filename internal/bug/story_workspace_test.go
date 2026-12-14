package bug

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

func TestEnsureStoryWorkspaceManifest(t *testing.T) {
	base := t.TempDir()
	project := config.ProjectMapping{
		ID: "checkout", Name: "Store", MeegleProjectKey: "shop",
		MeegleStoryID: "A-42_b", MeegleStoryName: "Checkout changes", MeegleStoryURL: "https://example.org/stories/42",
		BoundRepos: []config.BoundRepo{
			{Name: "web", RepoRole: config.RepoRoleFrontend, Branch: "feature/cart", WorkspaceRoot: "/src/web", State: "ready"},
			{Name: "store|api", RepoRole: config.RepoRoleBackend, Branch: "main", State: "remote"},
		},
	}
	root, err := EnsureStoryWorkspace(base, project)
	if err != nil || root != filepath.Join(base, "stories", "story-A-42_b") {
		t.Fatalf("workspace = %q, %v", root, err)
	}
	if _, err := os.Lstat(filepath.Join(root, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected .git entry, stat error = %v", err)
	}
	path := filepath.Join(root, "STORY_REPOS.md")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"# Checkout changes", project.MeegleStoryID, project.MeegleStoryURL, project.MeegleProjectKey,
		"| name | repoRole | branch | workspaceRoot | state |",
		"| web | frontend | feature/cart | /src/web | ready |",
		`| store\|api | backend | main | (not cloned locally) | remote |`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("manifest missing %q:\n%s", want, data)
		}
	}

	// Backdate the file to detect a rewrite without depending on clock resolution.
	stamp := time.Unix(1_600_000_000, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if again, err := EnsureStoryWorkspace(base, project); err != nil || again != root {
		t.Fatalf("repeat workspace = %q, %v", again, err)
	}
	if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(stamp) {
		t.Fatalf("unchanged manifest rewritten: %v, %v", info, err)
	}
	project.BoundRepos[0].Branch = "release/cart"
	if again, err := EnsureStoryWorkspace(base, project); err != nil || again != root {
		t.Fatalf("updated workspace = %q, %v", again, err)
	}
	data, err = os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "release/cart") || strings.Contains(string(data), "feature/cart") {
		t.Fatalf("updated manifest = %q, %v", data, err)
	}
}

func TestEnsureStoryWorkspaceEligibility(t *testing.T) {
	base := t.TempDir()
	project := config.ProjectMapping{
		ID: "store_1", Name: "Store", WorkspaceRoot: "/src/web",
		BoundRepos: []config.BoundRepo{{Name: "web", WorkspaceRoot: "/src/web"}, {Name: "api"}},
	}
	if root, err := EnsureStoryWorkspace(base, project); err != nil || root != "" {
		t.Fatalf("single local repo workspace = %q, %v", root, err)
	}
	if _, err := os.Stat(filepath.Join(base, "stories")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected stories directory, stat error = %v", err)
	}
	project.BoundRepos[1].WorkspaceRoot = "/src/api"
	root, err := EnsureStoryWorkspace(base, project)
	if err != nil || root != filepath.Join(base, "stories", "project-store_1") {
		t.Fatalf("multi-repo workspace = %q, %v", root, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "STORY_REPOS.md")); err != nil || !strings.HasPrefix(string(data), "# Store\n") {
		t.Fatalf("project title fallback: %q, %v", data, err)
	}
	project.MeegleStoryID = "12"
	project.BoundRepos = nil
	if root, err := EnsureStoryWorkspace(base, project); err != nil || root != filepath.Join(base, "stories", "story-12") {
		t.Fatalf("story without repos = %q, %v", root, err)
	}
}

func TestEnsureStoryWorkspaceSanitizesIDs(t *testing.T) {
	base := t.TempDir()
	const unsafeID = `../../store\folder /?#`
	for _, tc := range []struct{ storyID, prefix string }{{unsafeID, "story-"}, {"", "project-"}} {
		project := config.ProjectMapping{
			ID: unsafeID, MeegleStoryID: tc.storyID, StoryWorkspaceRoot: t.TempDir(),
			BoundRepos: []config.BoundRepo{{WorkspaceRoot: "/web"}, {WorkspaceRoot: "/api"}},
		}
		root, err := EnsureStoryWorkspace(base, project)
		if err != nil || filepath.Dir(root) != filepath.Join(base, "stories") ||
			!regexp.MustCompile("^"+tc.prefix+"[a-zA-Z0-9_-]+$").MatchString(filepath.Base(root)) {
			t.Fatalf("unsafe workspace = %q, %v", root, err)
		}
	}
}

func TestEnsureStoryWorkspaceRejectsGitDirectory(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "stories", "story-42")
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := EnsureStoryWorkspace(base, config.ProjectMapping{MeegleStoryID: "42"}); err == nil || got != "" {
		t.Fatalf("Git workspace = %q, %v", got, err)
	}
}

func TestEnsureStoryWorkspaceRejectsSymlinks(t *testing.T) {
	for _, name := range []string{"stories", "stories/story-42", "stories/story-42/STORY_REPOS.md"} {
		t.Run(name, func(t *testing.T) {
			base, target := t.TempDir(), t.TempDir()
			link := filepath.Join(base, name)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if filepath.Base(link) == "STORY_REPOS.md" {
				target = filepath.Join(target, "external.md")
				if err := os.WriteFile(target, []byte("external"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if got, err := EnsureStoryWorkspace(base, config.ProjectMapping{MeegleStoryID: "42"}); err == nil || got != "" {
				t.Fatalf("symlinked workspace = %q, %v", got, err)
			}
		})
	}
}
