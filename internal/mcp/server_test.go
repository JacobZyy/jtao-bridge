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

func TestBugSyncReturnsNestedResolveFields(t *testing.T) {
	ctx := t.Context()
	db, session := testSession(t)
	const fields = `[{"fieldKey":"category","options":[{"id":"ui","label":"UI","children":[{"id":"layout","label":"Layout","children":[]}]}]}]`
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
	if len(specs) != 1 || len(specs[0].Options) != 1 || len(specs[0].Options[0].Children) != 1 || specs[0].Options[0].Children[0].ID != "layout" {
		t.Fatalf("bug_sync snapshot = %s", data)
	}
}

func TestBugGet(t *testing.T) {
	ctx := t.Context()
	db, session := testSession(t)
	card := store.BugCard{ID: "bug_mcp", SourceType: store.SourceMeegle, MeegleProjectKey: "web", MeegleWorkItemID: "42"}
	if err := db.CreateBugCard(ctx, card); err != nil {
		t.Fatal(err)
	}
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
		result, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "bug_get", Arguments: tc.args})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError || result.StructuredContent == nil {
			t.Fatalf("bug_get(%v) = %+v", tc.args, result)
		}
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var got server.BugContext
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if got.Card.ID != card.ID || (got.Live != nil) != (tc.comments != "") ||
			got.Live != nil && (string(got.Live.WorkItem) != tc.workItem || string(got.Live.Comments) != tc.comments) {
			t.Fatalf("bug_get(%v) = %s", tc.args, data)
		}
	}
}
