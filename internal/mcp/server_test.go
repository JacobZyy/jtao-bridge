package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JacobZyy/jtao-bridge/internal/server"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

// Run the test binary as the Meegle CLI so the MCP test exercises real JSON envelopes.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "meegle" {
		switch os.Args[1] {
		case "project":
			fmt.Print(`{"data":{"projects":[]}}`)
		case "workitem":
			fmt.Print(`{"data":{"name":"Live"}}`)
		case "comment":
			fmt.Print(`{"data":[{"text":"Comment"}]}`)
		default:
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func testSession(t *testing.T) (*store.Store, *sdk.ClientSession) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	t.Setenv("JTAO_BRIDGE_CONFIG", filepath.Join(dir, "config.json"))
	t.Setenv("JTAO_BRIDGE_DB", filepath.Join(dir, "bridge.db"))
	t.Setenv("PATH", dir)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(executable, filepath.Join(dir, "meegle")); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	bridge, err := server.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bridge.Close() })
	ct, st := sdk.NewInMemoryTransports()
	ss, err := newServer(bridge).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return db, session
}

func bugToolSession(t *testing.T) (*sdk.ClientSession, store.BugCard) {
	t.Helper()
	ctx := t.Context()
	db, session := testSession(t)
	card := store.BugCard{ID: "bug_mcp", SourceType: store.SourceMeegle, MeegleProjectKey: "web", MeegleWorkItemID: "42"}
	if err := db.CreateBugCard(ctx, card); err != nil {
		t.Fatal(err)
	}
	return session, card
}

func TestBugSyncReturnsProjectResolveFields(t *testing.T) {
	ctx := t.Context()
	db, session := testSession(t)
	const fields = `[{"fieldKey":"solution","fieldType":"multi-text","options":[]},{"fieldKey":"root_cause","fieldType":"multi-text","options":[]}]`
	if err := db.UpsertResolveFieldsCache(ctx, "web", "RESOLVED", []byte(fields)); err != nil {
		t.Fatal(err)
	}
	result, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "bug_sync", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || result.StructuredContent == nil {
		t.Fatalf("bug_sync = %+v", result)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var got server.SyncResult
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	specs := got.Snapshot.ResolveFieldsByProject["web"]
	if len(specs) != 2 || specs[0].FieldKey != "root_cause" || specs[1].FieldKey != "solution" {
		t.Fatalf("bug_sync snapshot = %s", data)
	}
}

func callBugTool[T any](t *testing.T, session *sdk.ClientSession, name string, args map[string]any) T {
	t.Helper()
	result, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || result.StructuredContent == nil {
		t.Fatalf("%s(%v) = %+v", name, args, result)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var got T
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestBugGet(t *testing.T) {
	ctx := t.Context()
	session, card := bugToolSession(t)
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(tools.Tools, func(tool *sdk.Tool) bool {
		return tool.Name == "bug_get" && tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	}) {
		t.Fatal("missing read-only bug_get tool")
	}
	for _, tc := range []struct {
		args               map[string]any
		workItem, comments string
	}{
		{map[string]any{"id": "bug_mcp"}, "", ""},
		{map[string]any{"id": "#42", "withComments": true}, "", `[{"text":"Comment"}]`},
		{map[string]any{"id": "42", "live": true}, `{"name":"Live"}`, `[{"text":"Comment"}]`},
	} {
		got := callBugTool[server.BugContext](t, session, "bug_get", tc.args)
		if got.Card.ID != card.ID || (got.Live != nil) != (tc.comments != "") ||
			got.Live != nil && (string(got.Live.WorkItem) != tc.workItem || string(got.Live.Comments) != tc.comments) {
			t.Fatalf("bug_get(%v) = %+v", tc.args, got)
		}
	}
}

func TestBugLinkWorkItem(t *testing.T) {
	session, card := bugToolSession(t)
	const tool = "bug_link_workitem"
	for _, args := range []map[string]any{
		{"bugId": "missing", "workspacePath": "/repo", "workItemId": "wi"},
		{"bugId": card.ID, "workspacePath": "/repo", "workItemId": "  "},
	} {
		result, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: tool, Arguments: args})
		if err != nil || !result.IsError {
			t.Fatalf("%s(%v) = %+v, %v, want tool error", tool, args, result, err)
		}
	}
	for _, args := range []map[string]any{
		{"bugId": card.ID, "workspacePath": "/repo", "workItemId": "wi1", "title": "Fix layout"},
		{"bugId": card.ID, "workspacePath": "/repo", "workItemId": "wi1"},
		{"bugId": card.ID, "workspacePath": "/repo", "workItemId": "wi2"},
	} {
		got := callBugTool[store.BugCardWithLinks](t, session, tool, args)
		if got.ID != card.ID || got.LinkedThreads == nil || len(got.LinkedWorkItems) == 0 || got.LinkedWorkItems[0].Title != "Fix layout" {
			t.Fatalf("%s(%v) = %+v", tool, args, got)
		}
	}
	got := callBugTool[server.BugContext](t, session, "bug_get", map[string]any{"id": card.ID})
	want := []store.BugWorkItemLink{
		{WorkspacePath: "/repo", WorkItemID: "wi1", Title: "Fix layout"},
		{WorkspacePath: "/repo", WorkItemID: "wi2"},
	}
	if !slices.Equal(got.Card.LinkedWorkItems, want) {
		t.Fatalf("bug_get links = %+v", got.Card.LinkedWorkItems)
	}
}

func TestBugRecordTriage(t *testing.T) {
	session, card := bugToolSession(t)
	invalid, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "bug_record_triage", Arguments: map[string]any{"bugId": card.ID, "boundaryVerdict": "needs_human", "columnStatus": "resolved"}})
	if err == nil && !invalid.IsError {
		t.Fatal("MCP accepted resolved column")
	}
	got := callBugTool[store.BugCardWithLinks](t, session, "bug_record_triage", map[string]any{"bugId": card.ID, "boundaryVerdict": "out_of_scope_backend", "rootCauseDraft": "cause", "solutionDraft": "fix", "triageSummary": "API", "matchedRepos": []map[string]string{{"name": "service"}}})
	if got.ColumnStatus != store.ColumnOutOfScope || got.RootCauseDraft != "cause" || got.SolutionDraft != "fix" || got.TriageSummary != "API" || len(got.MatchedRepos) != 1 || got.MatchedRepos[0].Name != "service" {
		t.Fatalf("%+v", got)
	}
	args := map[string]any{"bugId": card.ID, "boundaryVerdict": "needs_human"}
	got = callBugTool[store.BugCardWithLinks](t, session, "bug_record_triage", args)
	if got.RootCauseDraft != "cause" || got.SolutionDraft != "fix" {
		t.Fatalf("omitted drafts changed: %+v", got)
	}
	args["solutionDraft"] = ""
	got = callBugTool[store.BugCardWithLinks](t, session, "bug_record_triage", args)
	if got.RootCauseDraft != "cause" || got.SolutionDraft != "" {
		t.Fatalf("clear solution: %+v", got)
	}
}
