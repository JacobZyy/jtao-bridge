package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/resolver"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

const (
	checkoutStoryURL  = "https://project.feishu.cn/product/story/detail/42"
	checkoutStoryJSON = `{"data":{"work_item_attribute":{"work_item_id":42,"work_item_name":"Checkout story",
		"work_item_type":{"key":"story"},"owned_project":{"key":"frontend","name":"Product","simple_name":"product"}},
		"work_item_fields":[{"key":"group_type","value":{"group_id":"oc_team","value":"auto"}}]}}`
)

func bindMeegle(t *testing.T) *meegle.Client {
	t.Helper()
	return bindMeegleWithBugQuery(t, nil)
}

func bindMeegleWithBugQuery(t *testing.T, onBugQuery func()) *meegle.Client {
	t.Helper()
	return meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		params := args[len(args)-1]
		var response string
		switch strings.Join(args[:2], " ") {
		case "user me":
			response = `{"data":{"user_key":"me"}}`
		case "url decode":
			if !slices.Equal(args[2:], []string{"--url", checkoutStoryURL, "--format", "json"}) {
				return nil, nil, fmt.Errorf("decode args %q", args)
			}
			response = `{"simple_name":"product","work_item_type":"story","work_item_id":"42"}`
		case "project search":
			response = `{"data":{"projects":[{"name":"Other","simple_name":"other","project_key":"other"},
				{"name":"Product","simple_name":"product","project_key":"frontend"}]}}`
		case "workitem get":
			if !strings.Contains(params, `"project_key":"frontend"`) || !strings.Contains(params, `"work_item_id":"42"`) {
				return nil, nil, fmt.Errorf("unexpected story lookup %s", params)
			}
			response = checkoutStoryJSON
		case "mywork todo", "workitem meta-fields":
			response = `{"data":{"list":[]}}`
		case "workitem query":
			var req meegle.QueryRequest
			if err := json.Unmarshal([]byte(params), &req); err != nil {
				return nil, nil, err
			}
			switch {
			case strings.Contains(req.MQL, "`other`.`story`"):
				response = `{"data":{"list":[]}}`
			case strings.Contains(req.MQL, "`frontend`.`story` WHERE `name` LIKE '%Checkout story%'"):
				response = `{"data":{"list":[{"count":1,"group_infos":[{"rows":[{"work_item_id":42,"name":"Checkout story"}]}]}]}}`
			case req.ProjectKey == "frontend" && strings.Contains(req.MQL, "`frontend`.`issue` WHERE `_field_linked_story` = 'Checkout story'"):
				if onBugQuery != nil {
					onBugQuery()
				}
				response = `{"data":{"list":[{"count":1,"group_infos":[{"rows":[{"work_item_id":99,"name":"Broken checkout","current_status_operator":["me"],"_field_linked_story":42}]}]}]}}`
			default:
				return nil, nil, fmt.Errorf("unexpected Meegle query %s", req.MQL)
			}
		default:
			return nil, nil, fmt.Errorf("unexpected Meegle command %q", args)
		}
		return []byte(response), nil, nil
	}))
}

func repoResolverFixture(t *testing.T, b *Bridge, repos ...resolver.ResolvedRepo) string {
	t.Helper()
	dir := t.TempDir()
	// Only run the absolute fixture executable. Do not read the user's workspace
	// registry during sync.
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	input, output := filepath.Join(dir, "input.json"), filepath.Join(dir, "output.json")
	data, err := json.Marshal(resolver.ResolveOutput{Repos: repos})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output, data, 0o600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := b.currentConfig()
	cfg.RepoResolverCommand = []string{executable, "-test.run=^TestRepoResolverFixtureProcess$", "--", input, output}
	b.configMu.Lock()
	_, saveErr := b.saveConfig(cfg)
	b.configMu.Unlock()
	if saveErr != nil {
		t.Fatal(saveErr)
	}
	return input
}

func TestSyncAutoBindsLinkedStoryAndReusesWorkspace(t *testing.T) {
	b := bridgeFixture(t)
	root := t.TempDir()
	workspace := filepath.Join(root, "web")
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	post(t, b, "/api/bugs/config", fmt.Sprintf(`{"projects":[{"id":"space","name":"Product","enabled":true,"meegleProjectKey":"frontend","meegleSimpleName":"product","repoRole":"frontend","deliveryMode":"local_only"}],"workspaceRoots":[%q]}`, root), http.StatusOK)
	input := repoResolverFixture(t, b, resolver.ResolvedRepo{Name: "web", Branch: "release/42", RepoRole: config.RepoRoleFrontend})
	var calls []string
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		cmd := strings.Join(args[:2], " ")
		calls = append(calls, cmd)
		switch cmd {
		case "user me":
			return []byte(`{"data":{"user_key":"me"}}`), nil, nil
		case "project search":
			return []byte(`{"data":{"projects":[{"project_key":"frontend","simple_name":"product","name":"Product"}]}}`), nil, nil
		case "workitem query":
			return []byte(`{"data":{"list":[
				{"work_item_id":11,"name":"Broken page","_field_linked_story":42,"current_status_operator":["me"]},
				{"work_item_id":12,"name":"Broken button","_field_linked_story":42,"current_status_operator":["me"]}
			]}}`), nil, nil
		case "workitem get":
			return []byte(checkoutStoryJSON), nil, nil
		}
		return nil, nil, fmt.Errorf("unexpected command %q", args)
	}))
	summary, err := b.syncMeegle(t.Context(), bug.SyncRequest{})
	if err != nil || len(summary.Errors) != 0 || summary.Projects != 1 || summary.Created != 2 ||
		!slices.Equal(calls, []string{"workitem query", "user me", "workitem get"}) {
		t.Fatalf("sync = %+v, %v, calls = %v", summary, err, calls)
	}
	data, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	var request resolver.ResolveInput
	if err := json.Unmarshal(data, &request); err != nil || request.MeegleStoryID != "42" ||
		request.MeegleStoryName != "Checkout story" || request.MeegleStoryURL != checkoutStoryURL {
		t.Fatalf("resolver request = %+v, %v", request, err)
	}
	saved, err := config.Load()
	if err != nil || len(saved.Projects) != 2 || len(saved.EffectiveAllowedChatIDs()) != 0 {
		t.Fatalf("saved config = %+v, %v", saved, err)
	}
	project := saved.Projects[1]
	if !project.Enabled || project.MeegleProjectKey != "frontend" || project.MeegleStoryID != "42" ||
		project.DeliveryMode != config.DeliveryModeMergeAndPush ||
		project.StoryWorkspaceRoot != filepath.Join(filepath.Dir(os.Getenv("JTAO_BRIDGE_CONFIG")), "stories", "story-42") ||
		project.WorkspaceRoot != workspace || project.TargetBranch != "release/42" || len(project.BoundRepos) != 1 {
		t.Fatalf("saved project = %+v", project)
	}
	cards, err := b.ListBugs(t.Context())
	if err != nil || len(cards) != 2 {
		t.Fatalf("cards = %+v, %v", cards, err)
	}
	for _, card := range cards {
		if card.WorkspaceRoot != workspace || card.BoundaryVerdict != store.BoundaryUnknown ||
			card.ProjectID != project.ID || card.MeegleStoryID != "42" || card.MeegleStoryName != "Checkout story" {
			t.Errorf("unmapped or unqueued card = %+v", card)
		}
	}
}

func TestSharedChatBindingsAndBugContext(t *testing.T) {
	b := bridgeFixture(t)
	ctx := t.Context()
	post(t, b, "/api/bugs/config", `{"projects":[]}`, http.StatusOK)
	space := meegle.ProjectInfo{ProjectKey: "web", Name: "Web"}
	root := t.TempDir()
	bind := func(storyID, name, chat string) config.BugProjectConfig {
		t.Helper()
		project, err := b.saveBinding(ctx, space.Story(storyID, name), bindingOptions{chatID: chat, workspaceRoot: root})
		if err != nil {
			t.Fatal(err)
		}
		return project
	}
	first := bind("10", "Cart", "shared")
	second := bind("20", "Checkout", "shared")
	again := bind("10", "Cart", "cart-only")
	if first.ID == second.ID || first.ID != again.ID || len(b.ListProjects()) != 2 ||
		!slices.Equal(again.FeishuChatIDs, []string{"shared", "cart-only"}) {
		t.Fatalf("shared bindings = %+v", b.ListProjects())
	}
	for _, tc := range []struct{ id, chat, story, stored, want string }{
		{"linked", "cart-only", "20", first.ID, second.ID},
		{"unknown-link", "cart-only", "30", "", ""},
		{"chat", "cart-only", "", "", first.ID},
		{"ambiguous", "shared", "", "", ""},
		{"unbound", "other", "", "", ""},
		{"shared-repo", "", "", "", ""},
	} {
		addCard(t, b, store.BugCard{
			ID: tc.id, SourceChatID: tc.chat, WorkspaceRoot: root, MeegleProjectKey: space.ProjectKey,
			MeegleStoryID: tc.story, ProjectID: tc.stored,
		})
		got, err := b.ShowBug(ctx, ShowBugRequest{ID: tc.id})
		if err != nil || (tc.want == "" && got.Project != nil) ||
			(tc.want != "" && (got.Project == nil || got.Project.ID != tc.want)) {
			t.Errorf("show %s = %+v, %v", tc.id, got.Project, err)
		}
	}
}

func TestArchiveProjectHTTPAndEvents(t *testing.T) {
	b := bridgeFixture(t)
	const route = "/api/bugs/projects/archive"
	const projects = `{"projects":[{"id":"cart","name":"Cart","meegleProjectKey":"web","meegleStoryId":"10","meegleStoryName":"Cart","meegleStoryFieldKey":"story",
		"feishuChatIds":["team"],"repoRole":"frontend","deliveryMode":"local_only","enabled":true%v}]}`
	initial := post(t, b, "/api/bugs/config", fmt.Sprintf(projects, ""), http.StatusOK)
	if strings.Contains(initial.Body.String(), `"archived"`) {
		t.Fatalf("old configuration gained an explicit archive flag: %s", initial.Body)
	}
	addCard(t, b, store.BugCard{
		ID: "history", SourceType: store.SourceMeegle, MeegleProjectKey: "web", MeegleWorkItemID: "1",
		ProjectID: "cart", MeegleStoryID: "10", MeegleStoryName: "Cart", ColumnStatus: store.ColumnResolved,
	})
	for _, body := range []string{`{}`, `{"archived":true}`, `{"projectId":" ","archived":false}`,
		`{"projectId":"cart"}`, `{"projectId":"cart","archived":null}`, `{"projectId":"cart","archived":"true"}`} {
		post(t, b, route, body, http.StatusBadRequest)
	}
	post(t, b, route, `{"projectId":"missing","archived":true}`, http.StatusNotFound)
	listener := httptest.NewServer(b.Handler())
	defer listener.Close()
	client := http.Client{Timeout: 5 * time.Second}
	stream, err := client.Get(listener.URL + "/api/bugs/events")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)
	before := readSnapshot(t, reader)
	for _, archived := range []bool{true, false} {
		body := fmt.Sprintf(`{"projectId":"cart","archived":%t}`, archived)
		changed := b.changes()
		got := responseAs[config.BugProjectConfig](t, post(t, b, route, body, http.StatusOK))
		select {
		case <-changed:
		default:
			t.Fatal("archive change did not notify overview listeners")
		}
		if got.ID != "cart" || got.Archived != archived || !got.Enabled || !slices.Equal(got.FeishuChatIDs, []string{"team"}) {
			t.Fatalf("updated project = %+v", got)
		}
		saved, err := config.Load()
		if err != nil || len(saved.Projects) != 1 || saved.Projects[0].Archived != archived {
			t.Fatalf("saved config = %+v, %v", saved, err)
		}
		after := readSnapshot(t, reader)
		if len(after.Projects) != 1 || !reflect.DeepEqual(after.Projects[0], got) ||
			after.Counts.Resolved != 1 || !reflect.DeepEqual(before.Cards, after.Cards) {
			t.Fatalf("overview after archive=%t: %+v", archived, after)
		}
		shown, err := b.ShowBug(t.Context(), ShowBugRequest{ID: "history"})
		if err != nil || shown.Project == nil || shown.Project.Archived != archived {
			t.Fatalf("historical project missing = %+v, %v", shown.Project, err)
		}
		changed = b.changes()
		post(t, b, route, body, http.StatusOK)
		select {
		case <-changed:
			t.Fatal("identical archive request published another change")
		default:
		}
	}
	patched := responseAs[config.Config](t, post(t, b, "/api/bugs/config", fmt.Sprintf(projects, `,"archived":true`), http.StatusOK))
	if !patched.Projects[0].Archived || !readSnapshot(t, reader).Projects[0].Archived {
		t.Fatalf("archive via config = %+v", patched)
	}
	queries := 0
	b.meegle = pollClient(func(context.Context) { queries++ })
	b.ownerCommandMessage(t.Context(), nil, "team", "sync", "")
	full := responseAs[SyncResult](t, post(t, b, "/api/bugs/sync", "", http.StatusOK))
	if queries != 0 || full.Summary.Projects != 0 || len(full.Summary.Errors) != 0 {
		t.Fatalf("archived project was polled: %+v, queries = %d", full.Summary, queries)
	}
	targeted := responseAs[SyncResult](t, post(t, b, "/api/bugs/sync", `{"projectId":"cart"}`, http.StatusOK))
	if queries != 1 || targeted.Summary.Projects != 1 || len(targeted.Summary.Errors) != 0 || !targeted.Snapshot.Projects[0].Archived {
		t.Fatalf("explicit sync = %+v, queries = %d", targeted, queries)
	}
}

func TestAutomaticBindingRespectsManualChangesDuringResolution(t *testing.T) {
	b := bridgeFixture(t)
	story := (meegle.ProjectInfo{ProjectKey: "frontend"}).Story("42", "Checkout")
	pending := bindingOptions{automatic: true, repos: []config.BoundRepo{{
		Name: "auto", WorkspaceRoot: t.TempDir(), Branch: "auto", RepoRole: config.RepoRoleFrontend,
	}}}
	manual, err := b.saveBinding(t.Context(), story, bindingOptions{workspaceRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.saveBinding(t.Context(), story, pending)
	if err != nil || got.WorkspaceRoot != manual.WorkspaceRoot || got.TargetBranch != manual.TargetBranch {
		t.Fatalf("manual workspace replaced = %+v, %v", got, err)
	}
	if _, err := b.UnbindProject(t.Context(), UnbindRequest{ProjectID: manual.ID}); err != nil {
		t.Fatal(err)
	}
	got, err = b.saveBinding(t.Context(), story, pending)
	if err != nil || got.WorkspaceRoot != "" {
		t.Fatalf("disabled workspace selected = %+v, %v", got, err)
	}
	saved, err := config.Load()
	if err != nil || len(saved.Projects) != 2 || saved.Projects[1].Enabled || saved.Projects[1].WorkspaceRoot != manual.WorkspaceRoot {
		t.Fatalf("disabled mapping changed = %+v, %v", saved.Projects, err)
	}
}

func TestRepoResolverFixtureProcess(t *testing.T) {
	args := slices.Index(os.Args, "--")
	if args < 0 {
		return
	}
	data, err := io.ReadAll(os.Stdin)
	if err == nil {
		err = os.WriteFile(os.Args[args+1], data, 0o600)
	}
	if err == nil {
		data, err = os.ReadFile(os.Args[args+2])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_, _ = os.Stdout.Write(data)
	os.Exit(0)
}

func bindGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	// Keep inherited Git directory and index overrides out of the fixture.
	for _, key := range []string{"PATH", "HOME", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL"} {
		cmd.Env = append(cmd.Env, key+"="+os.Getenv(key))
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func bindRepoFixture(t *testing.T, b *Bridge) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	origin, repo := filepath.Join(dir, "origin.git"), filepath.Join(dir, "web")
	input := repoResolverFixture(t, b, resolver.ResolvedRepo{
		Name: "web", Branch: "release/42", RepoRole: config.RepoRoleFrontend, LocalPath: repo,
	})
	// Expose only Git on the resolver fixture's isolated PATH.
	if err := os.Symlink(git, filepath.Join(filepath.Dir(input), "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	bindGit(t, dir, "init", "--bare", "-b", "main", origin)
	tree := bindGit(t, origin, "mktree")
	base := bindGit(t, origin, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit-tree", tree, "-m", "base")
	bindGit(t, origin, "update-ref", "refs/heads/main", base)
	bindGit(t, dir, "clone", origin, repo)
	// A successful bind must fetch this branch, which did not exist at clone time.
	bindGit(t, origin, "branch", "release/42", "main")
	return repo
}

func TestBindProjectSwitchesBeforeSync(t *testing.T) {
	b := bridgeFixture(t)
	repo := bindRepoFixture(t, b)
	var branchAtSync string
	b.meegle = bindMeegleWithBugQuery(t, func() {
		branchAtSync = bindGit(t, repo, "branch", "--show-current")
	})
	w := post(t, b, "/api/bugs/projects/bind", `{"projectKey":"frontend","storyId":"42"}`, http.StatusOK)
	result := responseAs[BindResult](t, w)
	if branchAtSync != "release/42" || result.SyncSummary == nil || result.SyncSummary.Created != 1 || len(result.SyncSummary.Errors) != 0 {
		t.Fatalf("branch at sync = %q, summary = %+v", branchAtSync, result.SyncSummary)
	}
	if upstream := bindGit(t, repo, "rev-parse", "--abbrev-ref", "@{upstream}"); upstream != "origin/release/42" {
		t.Fatalf("upstream = %q", upstream)
	}
	if len(result.BranchSwitches) != 1 || result.BranchSwitches[0].Status != resolver.BranchSwitched ||
		result.BranchSwitches[0].PreviousBranch != "main" || result.BranchSwitches[0].Branch != "release/42" ||
		result.BranchSwitches[0].Warning != "" || !strings.Contains(result.Message, "\nweb · switched to release/42\nSync processed") {
		t.Fatalf("HTTP bind = %s", w.Body)
	}
}

func TestBindProjectPreservesDirtyTreeAndWarns(t *testing.T) {
	b := bridgeFixture(t)
	repo := bindRepoFixture(t, b)
	b.meegle = bindMeegle(t)
	path := filepath.Join(repo, "draft")
	if err := os.WriteFile(path, []byte("local work"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := b.BindProject(t.Context(), BindRequest{ProjectKey: "frontend", StoryID: "42"})
	if err != nil || result.SyncSummary == nil || result.SyncSummary.Created != 1 || len(result.SyncSummary.Errors) != 0 {
		t.Fatalf("bind with dirty tree = %+v, %v", result, err)
	}
	if len(result.BranchSwitches) != 1 || result.BranchSwitches[0].Status != resolver.BranchSkipped ||
		!strings.Contains(result.BranchSwitches[0].Warning, "dirty") ||
		!strings.Contains(result.Message, "Warning · web · skipped release/42") ||
		!strings.Contains(result.Message, result.BranchSwitches[0].Warning) {
		t.Fatalf("missing branch warning = %+v", result)
	}
	if branch := bindGit(t, repo, "branch", "--show-current"); branch != "main" {
		t.Fatalf("dirty repository switched to %q", branch)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "local work" {
		t.Fatalf("draft = %q, %v", data, err)
	}
}

func TestOnlyManualBindSwitchesEvenWithoutSync(t *testing.T) {
	b := bridgeFixture(t)
	repo := bindRepoFixture(t, b)
	b.meegle = bindMeegle(t)
	project, err := b.autoBindStory(t.Context(), config.BugProjectConfig{MeegleProjectKey: "frontend"},
		meegle.Bug{LinkedStoryID: "42", LinkedStoryName: "Checkout story"})
	if err != nil || project.WorkspaceRoot != repo || project.TargetBranch != "release/42" {
		t.Fatalf("auto bind = %+v, %v", project, err)
	}
	if branch := bindGit(t, repo, "branch", "--show-current"); branch != "main" {
		t.Fatalf("auto bind switched to %q", branch)
	}
	syncAfterBind := false
	result, err := b.BindProject(t.Context(), BindRequest{ProjectKey: "frontend", StoryID: "42", SyncAfterBind: &syncAfterBind})
	if err != nil || result.SyncSummary != nil || len(result.BranchSwitches) != 1 || result.BranchSwitches[0].Status != resolver.BranchSwitched ||
		bindGit(t, repo, "branch", "--show-current") != "release/42" {
		t.Fatalf("manual bind without sync = %+v, %v", result, err)
	}
}

func TestBindProjectUpsertsStoryAndChat(t *testing.T) {
	b := bridgeFixture(t)
	b.meegle = bindMeegle(t)
	post(t, b, "/api/bugs/config", `{"projects":[{"id":"web","name":"Previous name","meegleProjectKey":"frontend",
		"feishuChatIds":["oc_team"],"repoRole":"frontend","deliveryMode":"local_only",
		"ownedPaths":["src"],"apiClientPaths":["src/client"],"enabled":true}]}`, http.StatusOK)
	frontend := t.TempDir()
	inputFile := repoResolverFixture(t, b,
		resolver.ResolvedRepo{Name: "server", RepoRole: config.RepoRoleBackend, LocalPath: t.TempDir()},
		resolver.ResolvedRepo{Name: "other-web", RepoRole: config.RepoRoleFrontend, State: "remote"},
		resolver.ResolvedRepo{Name: "web", Branch: "release/42", RepoRole: config.RepoRoleFullstack, LocalPath: frontend},
	)
	first, err := b.BindProject(t.Context(), BindRequest{ChatID: "oc_team", ChatName: "Checkout group", StoryURL: checkoutStoryURL})
	if err != nil {
		t.Fatal(err)
	}
	p := first.Project
	if p.ID != "web" || p.Name != "Product" || p.MeegleStoryName != "Checkout story" || p.MeegleStoryURL != checkoutStoryURL ||
		p.WorkspaceRoot != frontend || p.TargetBranch != "release/42" || p.RepoRole != config.RepoRoleFullstack ||
		p.MeegleBugType != "issue" || p.DeliveryMode != config.DeliveryModeLocalOnly ||
		!slices.Equal(p.OwnedPaths, []string{"src"}) || !slices.Equal(p.APIClientPaths, []string{"src/client"}) ||
		len(p.BoundRepos) != 3 || p.BoundRepos[1].WorkspaceRoot != "" || p.BoundRepos[1].State != "remote" {
		t.Fatalf("bound project = %+v", p)
	}
	if first.SyncSummary == nil || first.SyncSummary.Created != 1 || len(first.SyncSummary.Errors) != 0 {
		t.Fatalf("bind sync = %+v", first.SyncSummary)
	}
	manifest, err := os.ReadFile(filepath.Join(p.StoryWorkspaceRoot, "STORY_REPOS.md"))
	if err != nil || !strings.Contains(string(manifest), frontend) || !strings.Contains(string(manifest), "release/42") ||
		!strings.Contains(string(manifest), "other-web") || !strings.Contains(string(manifest), "(not cloned locally)") {
		t.Fatalf("bound manifest = %q, %v", manifest, err)
	}
	data, err := os.ReadFile(inputFile)
	if err != nil {
		t.Fatal(err)
	}
	var input resolver.ResolveInput
	if err := json.Unmarshal(data, &input); err != nil || input != (resolver.ResolveInput{
		ChatID: "oc_team", ChatName: "Checkout group", MeegleProjectKey: "frontend", MeegleSimpleName: "product",
		MeegleStoryID: "42", MeegleStoryName: "Checkout story", MeegleStoryURL: checkoutStoryURL,
	}) {
		t.Fatalf("repo resolver input = %+v, %v", input, err)
	}
	skipSync := false
	request := BindRequest{ChatID: "oc_other", ProjectKey: "frontend", StoryID: "42", SyncAfterBind: &skipSync}
	for range 2 {
		second, err := b.BindProject(t.Context(), request)
		if err != nil || second.Project.ID != p.ID || !slices.Equal(second.Project.FeishuChatIDs, []string{"oc_team", "oc_other"}) || second.SyncSummary != nil {
			t.Fatalf("rebind = %+v, %v", second, err)
		}
	}
	saved, err := config.Load()
	if err != nil || len(saved.Projects) != 1 || !slices.Equal(saved.EffectiveAllowedChatIDs(), []string{"oc_team", "oc_other"}) {
		t.Fatalf("saved config = %+v, %v", saved, err)
	}
}

func TestUnbindProjectRemovesChatFromAllBindings(t *testing.T) {
	b := bridgeFixture(t)
	post(t, b, "/api/bugs/config", `{"allowedChatIds":["oc_shared","oc_keep"],"projects":[
		{"id":"first","name":"First","meegleProjectKey":"frontend","feishuChatIds":["oc_shared","oc_keep"],"repoRole":"frontend","deliveryMode":"local_only","enabled":true},
		{"id":"second","name":"Second","meegleProjectKey":"backend","feishuChatIds":["oc_shared","oc_second"],"repoRole":"backend","deliveryMode":"local_only","enabled":true}]}`, http.StatusOK)
	req := UnbindRequest{ChatID: "oc_shared"}
	result, err := b.UnbindProject(t.Context(), req)
	if err != nil || !slices.Equal(result.RemovedChatIDs, []string{"oc_shared"}) {
		t.Fatalf("unbind = %+v, %v", result, err)
	}
	result, err = b.UnbindProject(t.Context(), req)
	if err != nil || len(result.RemovedChatIDs) != 0 {
		t.Fatalf("repeat unbind = %+v, %v", result, err)
	}
	result, err = b.UnbindProject(t.Context(), UnbindRequest{ProjectID: "second"})
	if err != nil || result.ProjectID != "second" || !slices.Equal(result.RemovedChatIDs, []string{"oc_second"}) {
		t.Fatalf("project unbind = %+v, %v", result, err)
	}
	cfg, err := config.Load()
	if err != nil || !slices.Equal(cfg.EffectiveAllowedChatIDs(), []string{"oc_keep"}) ||
		!slices.Equal(cfg.AllowedChatIDs, []string{"oc_keep"}) || !slices.Equal(cfg.Projects[0].FeishuChatIDs, []string{"oc_keep"}) ||
		!cfg.Projects[0].Enabled || cfg.Projects[1].Enabled || len(cfg.Projects[1].FeishuChatIDs) != 0 {
		t.Fatalf("unbound config = %+v, %v", cfg, err)
	}
}

func TestAutomaticBindingPreservesLocalOnly(t *testing.T) {
	b := bridgeFixture(t)
	post(t, b, "/api/bugs/config", `{"projects":[{"id":"web","name":"Frontend","meegleProjectKey":"frontend",
		"meegleStoryId":"42","repoRole":"frontend","deliveryMode":"local_only","enabled":true}]}`, http.StatusOK)
	story := (meegle.ProjectInfo{ProjectKey: "frontend"}).Story("42", "Checkout")
	project, err := b.saveBinding(t.Context(), story, bindingOptions{automatic: true, repos: []config.BoundRepo{{
		Name: "web", WorkspaceRoot: t.TempDir(), RepoRole: config.RepoRoleFrontend,
	}}})
	if err != nil || project.DeliveryMode != config.DeliveryModeLocalOnly {
		t.Fatalf("automatic rebind = %+v, %v", project, err)
	}
}

func TestBindProjectKeepsBindingWhenSyncFails(t *testing.T) {
	b := bridgeFixture(t)
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if args[1] == "get" {
			return []byte(checkoutStoryJSON), nil, nil
		}
		return nil, nil, errors.New("Meegle query unavailable")
	}))
	result, err := b.BindProject(t.Context(), BindRequest{ProjectKey: "frontend", StoryID: "42"})
	if err != nil || result.Project.DeliveryMode != config.DeliveryModeMergeAndPush || result.SyncSummary == nil ||
		len(result.SyncSummary.Errors) != 1 || !strings.Contains(result.Message, "Meegle query unavailable") {
		t.Fatalf("bind with failing sync = %+v, %v", result, err)
	}
	cfg, err := config.Load()
	if err != nil || !slices.Contains(cfg.EffectiveAllowedChatIDs(), "oc_team") {
		t.Fatalf("binding was lost after sync failure: %+v, %v", cfg, err)
	}
}

func TestHTTPProjectBindingAndResolverConfig(t *testing.T) {
	b := bridgeFixture(t)
	b.meegle = bindMeegle(t)
	const configRoute = "/api/bugs/config"
	const bindRoute = "/api/bugs/projects/bind"
	const unbindRoute = "/api/bugs/projects/unbind"
	initial := responseAs[config.Config](t, request(t, b, http.MethodGet, configRoute, "", http.StatusOK))
	if initial.RepoResolverCommand == nil || initial.WorkspaceRoots == nil {
		t.Fatalf("empty resolver config = %+v", initial)
	}
	workspace := t.TempDir()
	post(t, b, configRoute, fmt.Sprintf(`{"repoResolverCommand":["fixture resolver","--json"],"workspaceRoots":[%q]}`, workspace), http.StatusOK)
	updated := responseAs[config.Config](t, request(t, b, http.MethodGet, configRoute, "", http.StatusOK))
	if !slices.Equal(updated.RepoResolverCommand, []string{"fixture resolver", "--json"}) || !slices.Equal(updated.WorkspaceRoots, []string{workspace}) {
		t.Fatalf("updated resolver config = %+v", updated)
	}
	post(t, b, configRoute, `{"workspaceRoots":["relative"]}`, http.StatusBadRequest)
	cleared := responseAs[config.Config](t, post(t, b, configRoute, `{"repoResolverCommand":[],"workspaceRoots":[]}`, http.StatusOK))
	if cleared.RepoResolverCommand == nil || len(cleared.RepoResolverCommand) != 0 || cleared.WorkspaceRoots == nil || len(cleared.WorkspaceRoots) != 0 {
		t.Fatalf("cleared resolver config = %+v", cleared)
	}
	post(t, b, bindRoute, `{}`, http.StatusBadRequest)
	body := fmt.Sprintf(`{"projectKey":"frontend","storyId":"42","chatId":"oc_http","workspaceRoot":%q,"syncAfterBind":false}`, workspace)
	bound := responseAs[BindResult](t, post(t, b, bindRoute, body, http.StatusOK))
	wantRoot := filepath.Join(filepath.Dir(os.Getenv("JTAO_BRIDGE_CONFIG")), "stories", "story-42")
	if bound.Project.WorkspaceRoot != workspace || bound.Project.MeegleStoryName != "Checkout story" ||
		bound.Project.StoryWorkspaceRoot != wantRoot ||
		!slices.Equal(bound.Project.FeishuChatIDs, []string{"oc_http"}) || bound.SyncSummary != nil {
		t.Fatalf("HTTP bind = %+v", bound)
	}
	saved, err := config.Load()
	if err != nil || !slices.ContainsFunc(saved.Projects, func(p config.BugProjectConfig) bool {
		return p.ID == bound.Project.ID && p.StoryWorkspaceRoot == wantRoot
	}) {
		t.Fatalf("saved binding = %+v, %v", saved.Projects, err)
	}
	post(t, b, unbindRoute, `{}`, http.StatusBadRequest)
	post(t, b, unbindRoute, `{"projectId":"absent"}`, http.StatusNotFound)
	unbound := responseAs[UnbindResult](t, post(t, b, unbindRoute, `{"chatId":"oc_http"}`, http.StatusOK))
	if !slices.Equal(unbound.RemovedChatIDs, []string{"oc_http"}) || slices.Contains(b.currentConfig().EffectiveAllowedChatIDs(), "oc_http") {
		t.Fatalf("HTTP unbind = %+v", unbound)
	}
}

func TestHTTPStoryWorkspacesForExistingBindings(t *testing.T) {
	for _, route := range []string{"/api/bugs/overview", "/api/bugs/config"} {
		t.Run(route, func(t *testing.T) {
			b := bridgeFixture(t)
			cfg := b.currentConfig()
			story, multi, single := cfg.Projects[0], cfg.Projects[0], cfg.Projects[0]
			story.MeegleStoryID = "42"
			multi.ID = "store"
			multi.BoundRepos = []config.BoundRepo{{WorkspaceRoot: "/web"}, {WorkspaceRoot: "/api"}}
			single.ID = "single"
			cfg.Projects = []config.BugProjectConfig{story, multi, single}
			b.config.Store(&cfg)
			base := filepath.Join(filepath.Dir(os.Getenv("JTAO_BRIDGE_CONFIG")), "stories")
			// Both endpoints expose the same projects array.
			read := func() []config.BugProjectConfig {
				t.Helper()
				got := responseAs[config.Config](t, request(t, b, http.MethodGet, route, "", http.StatusOK))
				if len(got.Projects) != 3 {
					t.Fatalf("projects = %+v", got.Projects)
				}
				return got.Projects
			}
			projects := read()
			if projects[0].StoryWorkspaceRoot != filepath.Join(base, "story-42") ||
				projects[1].StoryWorkspaceRoot != filepath.Join(base, "project-store") || projects[2].StoryWorkspaceRoot != "" {
				t.Fatalf("story workspaces = %+v", projects)
			}
			if b.currentConfig().Projects[0].StoryWorkspaceRoot != "" {
				t.Fatal("snapshot mutated the existing binding")
			}
			// Block one manifest regardless of the permissions of the test user.
			path := filepath.Join(projects[0].StoryWorkspaceRoot, "STORY_REPOS.md")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if got := read(); got[0].StoryWorkspaceRoot != "" || got[0].WorkspaceRoot != story.WorkspaceRoot ||
				got[1].StoryWorkspaceRoot != projects[1].StoryWorkspaceRoot {
				t.Fatalf("snapshot with unavailable manifest = %+v", got)
			}
		})
	}
}

type ownerCommandAdapter struct {
	testListener
	replies []string
}

func (a *ownerCommandAdapter) GetChatInfo(_ context.Context, chatID string) (gateway.ChatInfo, error) {
	if chatID != "oc_flow" {
		return gateway.ChatInfo{}, errors.New("unknown Feishu chat")
	}
	return gateway.ChatInfo{ChatID: chatID, Name: "Checkout story"}, nil
}

func (a *ownerCommandAdapter) Reply(_ context.Context, token *gateway.HumanApprovalToken, messageID, text string) error {
	if err := token.AuthorizeFeishuReply(messageID); err != nil {
		return err
	}
	a.replies = append(a.replies, messageID+" "+text)
	return nil
}

func TestOwnerProjectCommands(t *testing.T) {
	b := bridgeFixture(t)
	post(t, b, "/api/bugs/config", `{"groupChatMuted":false}`, http.StatusOK)
	b.meegle = bindMeegle(t)
	bindRepoFixture(t, b)
	adapter := &ownerCommandAdapter{testListener: testListener{started: make(chan struct{}), stopped: make(chan struct{}), handler: make(chan gateway.EventHandler, 1)}}
	b.channel = func(config.ChannelMode) (gateway.ChannelAdapter, error) { return adapter, nil }
	b.serving = true
	post(t, b, "/api/bot/toggle", `{"enabled":true}`, http.StatusOK)
	var handle gateway.EventHandler
	select {
	case handle = <-adapter.handler:
	case <-time.After(3 * time.Second):
		t.Fatal("owner command listener did not start")
	}
	send := func(messageID, chatID, sender, content string, wanted ...string) {
		t.Helper()
		before := len(adapter.replies)
		err := handle(t.Context(), gateway.InboundEvent{
			Channel: gateway.ChannelLarkIM, ChatType: gateway.ChatGroup, ChatID: chatID, MessageID: messageID,
			SenderOpenID: sender, MentionOpenIDs: []string{"ou_owner"}, MessageType: "text", Content: content,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(wanted) == 0 {
			if len(adapter.replies) != before {
				t.Fatalf("unexpected replies: %v", adapter.replies[before:])
			}
			return
		}
		if len(adapter.replies) != before+1 || !strings.HasPrefix(adapter.replies[before], messageID+" ") {
			t.Fatalf("replies for %q = %v", messageID, adapter.replies[before:])
		}
		for _, part := range wanted {
			if !strings.Contains(adapter.replies[before], part) {
				t.Errorf("reply %q missing %q", adapter.replies[before], part)
			}
		}
	}
	send("om_unbound", "oc_flow", "ou_owner", "/status", "Use /bind")
	send("om_no_story", "oc_no_story", "ou_owner", "/bind", "Use /bind <Meegle story URL>")
	send("om_bind", "oc_flow", "ou_owner", `{"text":"@_user_1 /bind"}`, "Product", "Checkout story", "web · switched to release/42", "1 created")
	send("om_bind", "oc_flow", "ou_owner", "/bind")
	send("om_status", "oc_flow", "ou_owner", "/status", "Product", "Checkout story", "web", "release/42")
	send("om_sync", "oc_flow", "ou_owner", "/sync", "0 created, 0 updated, 1 unchanged")
	send("om_explicit_id", "oc_flow", "ou_owner", "/bind 42", "Checkout story", "1 unchanged")
	send("om_explicit_url", "oc_flow", "ou_owner", "/bind "+checkoutStoryURL, "Checkout story", "1 unchanged")
	send("om_non_owner", "oc_flow", "ou_reporter", "/unbind")
	send("om_unbind", "oc_flow", "ou_owner", "/unbind", "Unbound chat oc_flow")
	send("om_status_after", "oc_flow", "ou_owner", "/status", "Use /bind")
	send("om_id_new_chat", "oc_other", "ou_owner", "/bind 42", "Checkout story", "1 unchanged")
	if slices.Contains(b.currentConfig().EffectiveAllowedChatIDs(), "oc_flow") {
		t.Fatal("unbound chat is still allowed")
	}
}

func TestMutedOwnerCommandsAreAuditedAndDirectRepliesStillWork(t *testing.T) {
	b := bridgeFixture(t)
	adapter := &ownerCommandAdapter{}
	event := gateway.InboundEvent{
		ChatType: gateway.ChatGroup, ChatID: "oc_flow", MessageID: "group",
		SenderOpenID: "ou_owner", Content: "/status",
	}
	changes := b.changes()
	if handled, err := b.handleOwnerCommand(t.Context(), adapter, event); !handled || err != nil || len(adapter.replies) != 0 {
		t.Fatalf("muted command = %t, %v, replies = %v", handled, err, adapter.replies)
	}
	log, err := b.db.LatestAuditLog(t.Context(), "owner_command_status")
	if err != nil || log.Actor != event.SenderOpenID || !strings.Contains(log.Details, "Use /bind") {
		t.Fatalf("command audit = %+v, %v", log, err)
	}
	select {
	case <-changes:
	default:
		t.Fatal("muted command did not notify the SSE listener")
	}
	event.ChatType, event.MessageID = gateway.ChatDirect, "direct"
	if handled, err := b.handleOwnerCommand(t.Context(), adapter, event); !handled || err != nil ||
		len(adapter.replies) != 1 || !strings.HasPrefix(adapter.replies[0], "direct Use /bind") {
		t.Fatalf("direct command = %t, %v, replies = %v", handled, err, adapter.replies)
	}
}

func TestManualBindRestoresArchivedStory(t *testing.T) {
	b := bridgeFixture(t)
	b.meegle = bindMeegle(t)
	post(t, b, "/api/bugs/config", `{"projects":[{"id":"cart","name":"Cart","meegleProjectKey":"frontend","meegleStoryId":"42","repoRole":"frontend","deliveryMode":"local_only","enabled":true,"archived":true}]}`, http.StatusOK)
	original := b.currentConfig().Projects[0]
	auto, err := b.autoBindStory(t.Context(), original, meegle.Bug{LinkedStoryID: "42"})
	if err != nil || auto.ID != "" || !b.currentConfig().Projects[0].Archived {
		t.Fatalf("automatic bind = %+v, %v", auto, err)
	}
	result := responseAs[BindResult](t, post(t, b, "/api/bugs/projects/bind", `{"chatId":"oc_team","chatName":"Team","projectKey":"frontend","storyId":"42"}`, http.StatusOK))
	p := result.Project
	if p.ID != original.ID || !p.Enabled || p.Archived || p.UpdatedAt == original.UpdatedAt || result.SyncSummary == nil || result.SyncSummary.Created != 1 {
		t.Fatalf("manual bind = %+v", result)
	}
	if stamp, err := time.Parse(time.RFC3339Nano, p.UpdatedAt); err != nil || stamp.Location() != time.UTC {
		t.Fatalf("updatedAt = %q, %v", p.UpdatedAt, err)
	}
}

func TestUnbindArchivesOnlyLastChatStories(t *testing.T) {
	b := bridgeFixture(t)
	post(t, b, "/api/bugs/config", `{"projects":[
 {"id":"single","name":"Single","meegleProjectKey":"web","meegleStoryId":"1","feishuChatIds":["team"],"repoRole":"frontend","deliveryMode":"local_only","enabled":true},
 {"id":"shared","name":"Shared","meegleProjectKey":"web","meegleStoryId":"2","feishuChatIds":["team","other"],"repoRole":"frontend","deliveryMode":"local_only","enabled":true},
 {"id":"space","name":"Space","meegleProjectKey":"web","feishuChatIds":["team"],"repoRole":"frontend","deliveryMode":"local_only","enabled":true}]}`, http.StatusOK)
	before := b.currentConfig().Projects
	result, err := b.UnbindProject(t.Context(), UnbindRequest{ChatID: "team"})
	if err != nil || !slices.Equal(result.ArchivedProjectIDs, []string{"single"}) || !strings.HasPrefix(result.Message, "Unbound chat team") || !strings.Contains(result.Message, "single") {
		t.Fatalf("unbind = %+v, %v", result, err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range cfg.Projects {
		if p.Archived != (p.ID == "single") || !p.Enabled || p.UpdatedAt == before[i].UpdatedAt || slices.Contains(p.FeishuChatIDs, "team") {
			t.Errorf("unbound project = %+v", p)
		}
	}
	if !slices.Equal(cfg.EffectiveAllowedChatIDs(), []string{"other"}) {
		t.Fatal(cfg.EffectiveAllowedChatIDs())
	}
}

func TestRestorePreservesArchiveFromAnotherBridge(t *testing.T) {
	cli := bridgeFixture(t)
	post(t, cli, "/api/bugs/config", `{"projects":[
		{"id":"a","name":"A","meegleProjectKey":"web","repoRole":"frontend","deliveryMode":"local_only","enabled":true},
		{"id":"b","name":"B","meegleProjectKey":"api","repoRole":"frontend","deliveryMode":"local_only","archived":true}
	]}`, http.StatusOK)
	mcp, err := Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer mcp.Close()

	if _, err := cli.ArchiveProject(t.Context(), "a", true); err != nil {
		t.Fatal(err)
	}
	if _, err := mcp.ArchiveProject(t.Context(), "b", false); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Projects) != 2 || !cfg.Projects[0].Archived || cfg.Projects[1].Archived || !cfg.Projects[1].Enabled {
		t.Fatalf("expected A archived and B restored, got %+v", cfg.Projects)
	}
}

func TestProjectUnbindAndIdempotentRestore(t *testing.T) {
	b := bridgeFixture(t)
	result, err := b.UnbindProject(t.Context(), UnbindRequest{ProjectID: "web"})
	p := b.currentConfig().Projects[0]
	if err != nil || !slices.Equal(result.ArchivedProjectIDs, []string{"web"}) || !p.Archived || p.Enabled || p.UpdatedAt == "" {
		t.Fatalf("unbind = %+v, %+v, %v", result, p, err)
	}
	restored, err := b.ArchiveProject(t.Context(), "web", false)
	if err != nil || restored.Archived || !restored.Enabled || restored.UpdatedAt == p.UpdatedAt {
		t.Fatalf("restore = %+v, %v", restored, err)
	}
	changed := b.changes()
	repeated, err := b.ArchiveProject(t.Context(), "web", false)
	if err != nil || repeated.UpdatedAt != restored.UpdatedAt || changed != b.changes() {
		t.Fatalf("repeat restore = %+v, %v", repeated, err)
	}
}

func TestConfigProjectTimestamps(t *testing.T) {
	b := bridgeFixture(t)
	submit := func(projects ...config.BugProjectConfig) []config.BugProjectConfig {
		t.Helper()
		body, err := json.Marshal(map[string]any{"projects": projects})
		if err != nil {
			t.Fatal(err)
		}
		return responseAs[config.Config](t, post(t, b, "/api/bugs/config", string(body), http.StatusOK)).Projects
	}
	first := b.currentConfig().Projects[0]
	first.ID = "one"
	second := first
	second.ID = "two"
	initial := submit(first, second)
	stamp := initial[0].UpdatedAt
	if stamp == "" || initial[1].UpdatedAt == "" {
		t.Fatal("missing timestamps")
	}
	first = initial[0]
	first.UpdatedAt = ""
	first.StoryWorkspaceRoot = "/derived"
	second.Name = "Changed"
	updated := submit(second, first)
	if updated[1].UpdatedAt != stamp || updated[0].UpdatedAt == "" || updated[0].UpdatedAt == initial[1].UpdatedAt {
		t.Fatalf("updated projects = %+v", updated)
	}
}
