package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/resolver"
)

const (
	checkoutStoryURL  = "https://project.feishu.cn/product/story/detail/42"
	checkoutStoryJSON = `{"data":{"work_item_attribute":{"work_item_id":42,"work_item_name":"Checkout story",
		"work_item_type":{"key":"story"},"owned_project":{"key":"frontend","name":"Product","simple_name":"product"}},
		"work_item_fields":[{"key":"group_type","value":{"group_id":"oc_team","value":"auto"}}]}}`
)

func bindMeegle(t *testing.T) *meegle.Client {
	t.Helper()
	return meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		params := args[len(args)-1]
		var response string
		switch strings.Join(args[:2], " ") {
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
				response = `{"data":{"list":[{"count":1,"group_infos":[{"rows":[{"work_item_id":99,"name":"Broken checkout"}]}]}]}}`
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

func TestBindProjectUpsertsStoryAndChat(t *testing.T) {
	b := bridgeFixture(t)
	b.meegle = bindMeegle(t)
	post(t, b, "/api/bugs/config", `{"projects":[{"id":"web","name":"Previous name","meegleProjectKey":"frontend",
		"feishuChatIds":["oc_team"],"repoRole":"frontend","deliveryMode":"local_only","meegleResolveFieldKey":"resolution_reason",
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
		p.MeegleBugType != "issue" || p.DeliveryMode != config.DeliveryModeLocalOnly || p.MeegleResolveFieldKey != "resolution_reason" ||
		!slices.Equal(p.OwnedPaths, []string{"src"}) || !slices.Equal(p.APIClientPaths, []string{"src/client"}) ||
		len(p.BoundRepos) != 3 || p.BoundRepos[1].WorkspaceRoot != "" || p.BoundRepos[1].State != "remote" {
		t.Fatalf("bound project = %+v", p)
	}
	if first.SyncSummary == nil || first.SyncSummary.Created != 1 || len(first.SyncSummary.Errors) != 0 {
		t.Fatalf("bind sync = %+v", first.SyncSummary)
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

func TestBindProjectKeepsBindingWhenSyncFails(t *testing.T) {
	b := bridgeFixture(t)
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if args[1] == "get" {
			return []byte(checkoutStoryJSON), nil, nil
		}
		return nil, nil, errors.New("Meegle query unavailable")
	}))
	result, err := b.BindProject(t.Context(), BindRequest{ProjectKey: "frontend", StoryID: "42"})
	if err != nil || result.Project.DeliveryMode != config.DeliveryModeBranchRelease || result.SyncSummary == nil ||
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
	if bound.Project.WorkspaceRoot != workspace || bound.Project.MeegleStoryName != "Checkout story" ||
		!slices.Equal(bound.Project.FeishuChatIDs, []string{"oc_http"}) || bound.SyncSummary != nil {
		t.Fatalf("HTTP bind = %+v", bound)
	}
	post(t, b, unbindRoute, `{}`, http.StatusBadRequest)
	post(t, b, unbindRoute, `{"projectId":"absent"}`, http.StatusNotFound)
	unbound := responseAs[UnbindResult](t, post(t, b, unbindRoute, `{"chatId":"oc_http"}`, http.StatusOK))
	if !slices.Equal(unbound.RemovedChatIDs, []string{"oc_http"}) || slices.Contains(b.currentConfig().EffectiveAllowedChatIDs(), "oc_http") {
		t.Fatalf("HTTP unbind = %+v", unbound)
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
	b.meegle = bindMeegle(t)
	repoResolverFixture(t, b, resolver.ResolvedRepo{Name: "web", RepoRole: config.RepoRoleFrontend, Branch: "release/42", LocalPath: t.TempDir()})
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
	send("om_bind", "oc_flow", "ou_owner", `{"text":"@_user_1 /bind"}`, "Product", "Checkout story", "release/42", "1 created")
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
