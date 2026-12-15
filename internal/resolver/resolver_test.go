package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

func TestInvoke(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := []string{executable, "-test.run=^TestResolverProcess$", "--"}
	input := ResolveInput{
		ChatID: "oc_checkout", ChatName: "Checkout group", MeegleProjectKey: "project", MeegleSimpleName: "product",
		MeegleStoryID: "42", MeegleStoryName: "Checkout", MeegleStoryURL: "https://project.feishu.cn/product/story/detail/42", Hint: "/repo with spaces",
	}
	got, err := Invoke(t.Context(), append(command, "resolve", "extra arg"), input)
	want := []ResolvedRepo{{Name: "web", Branch: "release/42", RepoRole: config.RepoRoleFrontend,
		GitURL: "git@example.invalid:team/web.git", LocalPath: input.Hint, State: "ready"}}
	if err != nil || !slices.Equal(got.Repos, want) {
		t.Fatalf("Invoke = %+v, %v, want %+v", got, err, want)
	}
	if got, err := Invoke(t.Context(), nil, input); err != nil || len(got.Repos) != 0 {
		t.Fatalf("Invoke without command = %+v, %v", got, err)
	}
	for _, tc := range []struct{ mode, failure string }{
		{"failure", "resolver diagnostic"},
		{"bad-json", "decode repo resolver output"},
	} {
		if _, err := Invoke(t.Context(), append(command, tc.mode), input); err == nil || !strings.Contains(err.Error(), tc.failure) {
			t.Errorf("%s = %v, want %q", tc.mode, err, tc.failure)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := Invoke(ctx, append(command, "wait"), input); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Invoke with deadline = %v", err)
	}
}

func TestResolverProcess(t *testing.T) {
	args := slices.Index(os.Args, "--")
	if args < 0 {
		return
	}
	switch os.Args[args+1] {
	case "resolve":
		var input map[string]string
		want := map[string]string{
			"chatId": "oc_checkout", "chatName": "Checkout group", "meegleProjectKey": "project", "meegleSimpleName": "product",
			"meegleStoryId": "42", "meegleStoryName": "Checkout", "meegleStoryUrl": "https://project.feishu.cn/product/story/detail/42", "hint": "/repo with spaces",
		}
		if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil || !reflect.DeepEqual(input, want) || os.Args[args+2] != "extra arg" {
			fmt.Fprintln(os.Stderr, "unexpected resolver input or argument", input, err)
			os.Exit(1)
		}
		fmt.Fprintln(os.Stdout, `{"repos":[{"name":"web","branch":"release/42","repoRole":"frontend","gitUrl":"git@example.invalid:team/web.git","localPath":"/repo with spaces","state":"ready"}]}`)
	case "failure":
		fmt.Fprintln(os.Stderr, "resolver diagnostic")
		os.Exit(12)
	case "bad-json":
		fmt.Fprintln(os.Stdout, "unstructured output")
	case "wait":
		time.Sleep(time.Second)
	}
	os.Exit(0)
}

func TestMatchLocalWorkspaces(t *testing.T) {
	root := t.TempDir()
	dir := t.TempDir()
	registered := filepath.Join(dir, "Registered")
	initGit(t, registered, "")
	explicit := t.TempDir()
	nameMatch := filepath.Join(root, "WEB")
	initGit(t, nameMatch, "https://example.invalid/fork/web.git")
	urlMatch := filepath.Join(root, "team", "custom-checkout")
	initGit(t, urlMatch, "git@example.invalid:team/web.git")
	remoteMatch := filepath.Join(root, "renamed")
	initGit(t, remoteMatch, "https://example.invalid/team/Payments.git")
	urlNameMatch := filepath.Join(root, "reporting")
	initGit(t, urlNameMatch, "")
	initGit(t, filepath.Join(root, "team", "group", "too-deep"), "")
	if err := os.Mkdir(filepath.Join(root, "not-a-repo"), 0o700); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(root, "worktree")
	addWorktree(t, registered, worktree)
	file := writeWorkspaces(t, registered)
	repos := []ResolvedRepo{
		{Name: "web", LocalPath: explicit, GitURL: "git@example.invalid:team/web.git", Branch: "release", RepoRole: config.RepoRoleFullstack, State: "ready"},
		{Name: "registered"},
		{Name: "web", LocalPath: filepath.Join(dir, "absent")},
		{Name: "web", GitURL: "git@example.invalid:team/web"},
		{Name: "payments"},
		{Name: "Reporting UI", GitURL: "https://example.invalid/team/Reporting.git"},
		{Name: "worktree"},
		{Name: "too-deep", Branch: "main", RepoRole: config.RepoRoleBackend, State: "remote"},
		{Name: "not-a-repo"},
	}
	want := []config.BoundRepo{
		{Name: "web", WorkspaceRoot: explicit, GitURL: repos[0].GitURL, Branch: "release", RepoRole: config.RepoRoleFullstack, State: "ready"},
		{Name: "registered", WorkspaceRoot: registered},
		{Name: "web", WorkspaceRoot: nameMatch},
		{Name: "web", WorkspaceRoot: urlMatch, GitURL: repos[3].GitURL},
		{Name: "payments", WorkspaceRoot: remoteMatch},
		{Name: "Reporting UI", WorkspaceRoot: urlNameMatch, GitURL: repos[5].GitURL},
		{Name: "worktree", WorkspaceRoot: worktree},
		{Name: "too-deep", Branch: "main", RepoRole: config.RepoRoleBackend, State: "remote"},
		{Name: "not-a-repo"},
	}
	if got := MatchLocalWorkspaces(repos, []string{root}, file); !slices.Equal(got, want) {
		t.Fatalf("matched repos\n got %+v\nwant %+v", got, want)
	}
}

func TestMatchLocalWorkspacesPrefersMainRepo(t *testing.T) {
	dir := t.TempDir()
	mainRepo := filepath.Join(dir, "web")
	stale := filepath.Join(dir, "stale", "web")
	const origin = "git@example.invalid:team/storefront.git"
	initGit(t, mainRepo, origin)
	addWorktree(t, mainRepo, stale)

	repos := []ResolvedRepo{
		{GitURL: origin},
		{Name: "storefront"},
		{Name: "web"},
		{GitURL: "https://example.invalid/team/web.git"},
	}
	for _, tc := range []struct{ file, want string }{
		{writeWorkspaces(t, stale, mainRepo), mainRepo},
		{writeWorkspaces(t, stale), stale},
	} {
		got := MatchLocalWorkspaces(repos, nil, tc.file)
		if len(got) != len(repos) {
			t.Fatalf("got %d matches, want %d", len(got), len(repos))
		}
		for i, match := range got {
			if match.WorkspaceRoot != tc.want {
				t.Errorf("matched %+v to %q, want %q", repos[i], match.WorkspaceRoot, tc.want)
			}
		}
	}
}

func writeWorkspaces(t *testing.T, paths ...string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "workspaces.json")
	data, err := json.Marshal(map[string][]string{"workspaces": paths})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func addWorktree(t *testing.T, mainRepo, path string) {
	t.Helper()
	runGit(t, "-C", mainRepo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "--no-gpg-sign", "-qm", "Fixture")
	runGit(t, "-C", mainRepo, "worktree", "add", "--detach", path)
}

func initGit(t *testing.T, path, origin string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit(t, "-C", path, "init", "-q")
	if origin != "" {
		runGit(t, "-C", path, "remote", "add", "origin", origin)
	}
}

func runGit(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
