package mcp

import (
	"context"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/server"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type bugList struct {
	Cards []store.BugCardWithLinks `json:"cards"`
}

type projectList struct {
	Projects []config.BugProjectConfig `json:"projects"`
}

func newServer(bridge *server.Bridge) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "jtao-bridge", Version: server.Version}, nil)
	addTool(s, &sdk.Tool{
		Name: "bug_list", Description: "List local bug cards and their linked T3 threads and jtao work items.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ struct{}) (bugList, error) {
		cards, err := bridge.ListBugs(ctx)
		return bugList{Cards: cards}, err
	})
	addTool(s, &sdk.Tool{
		Name: "bug_get", Description: "Show a bug by local ID or Meegle work item ID with links, project, and image URLs. Set live for the current Meegle work item and comments, or withComments for comments alone.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req server.ShowBugRequest) (any, error) {
		// The SDK infers a byte array for json.RawMessage. Preserve Meegle's arbitrary JSON.
		return bridge.ShowBug(ctx, req)
	})
	addTool(s, &sdk.Tool{
		Name: "bug_sync", Description: "Import bugs from enabled Meegle projects into the local board. Pass projectId to sync one project.",
		OutputSchema: mustSyncOutputSchema(),
	}, bridge.Sync)
	addTool(s, &sdk.Tool{
		Name: "bug_triage", Description: "Requeue a bug for triage by bugId and reset its boundary verdict to unknown.",
	}, bridge.Triage)
	addTool(s, &sdk.Tool{
		Name: "bug_record_triage", Description: "Save local findings including rootCauseDraft and solutionDraft without dispatch or external writes. Only humans can resolve bugs. Use in_scope_frontend, out_of_scope_backend, needs_human or unknown.",
		InputSchema: mustRecordTriageInputSchema(),
	}, bridge.RecordTriageResult)
	addTool(s, &sdk.Tool{
		Name: "bug_dispatch_fix", Description: "Launch a jtao Solo fix for a bug with a verified frontend root cause.",
	}, bridge.DispatchFix)
	addTool(s, &sdk.Tool{
		Name: "bug_link_workitem", Description: "Link an existing jtao work item to a local bug card by bugId, workspacePath and workItemId. Repeat for each work item. Returns the updated card.",
	}, bridge.LinkWorkItem)
	addTool(s, &sdk.Tool{
		Name: "bug_project_bind", Description: "Bind a Meegle story by URL, project key and story ID, or Feishu chat ID. Sync bugs unless syncAfterBind is false.",
	}, bridge.BindProject)
	addTool(s, &sdk.Tool{
		Name: "bug_project_unbind", Description: "Unbind a Feishu chat and archive stories losing their last chat. Pass only projectId to archive and disable the project and remove its chat bindings.",
	}, bridge.UnbindProject)
	addTool(s, &sdk.Tool{
		Name: "bug_project_archive", Description: "Set archived to true to archive a project or false to restore it.",
	}, func(ctx context.Context, req struct {
		ProjectID string `json:"projectId"`
		Archived  bool   `json:"archived"`
	}) (config.BugProjectConfig, error) {
		return bridge.ArchiveProject(ctx, req.ProjectID, req.Archived)
	})
	addTool(s, &sdk.Tool{
		Name: "bug_project_list", Description: "List configured bug projects, Feishu chats, stories, and repositories.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ struct{}) (projectList, error) {
		return projectList{Projects: bridge.ListProjects()}, nil
	})
	return s
}

// The SDK cannot infer recursive Go types. Use a JSON Schema reference for
// option trees so bug_sync still advertises and validates the full snapshot.
func mustSyncOutputSchema() *jsonschema.Schema {
	opts := &jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[[]meegle.FieldOption](): {
			Types: []string{"null", "array"}, Items: &jsonschema.Schema{Ref: "#/$defs/fieldOption"},
		},
	}}
	option, err := jsonschema.For[meegle.FieldOption](opts)
	if err != nil {
		panic(err)
	}
	output, err := jsonschema.For[server.SyncResult](opts)
	if err != nil {
		panic(err)
	}
	output.Defs = map[string]*jsonschema.Schema{"fieldOption": option}
	return output
}

func addTool[In, Out any](s *sdk.Server, tool *sdk.Tool, call func(context.Context, In) (Out, error)) {
	sdk.AddTool(s, tool, func(ctx context.Context, _ *sdk.CallToolRequest, input In) (*sdk.CallToolResult, Out, error) {
		output, err := call(ctx, input)
		return nil, output, err
	})
}

func Run(ctx context.Context, bridge *server.Bridge) error {
	bridge.StartReconciler()
	return newServer(bridge).Run(ctx, &sdk.StdioTransport{})
}

// A thread can identify a repo before its checkout or branch is known.
func mustRecordTriageInputSchema() *jsonschema.Schema {
	input, err := jsonschema.For[bug.RecordTriageResultRequest](nil)
	if err != nil {
		panic(err)
	}
	input.Properties["matchedRepos"].Items.Required = []string{"name"}
	return input
}
