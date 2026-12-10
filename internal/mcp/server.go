package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JacobZyy/jtao-bridge/internal/server"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type bugList struct {
	Cards []store.BugCardWithLinks `json:"cards"`
}

func newServer(bridge *server.Bridge) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "jtao-bridge", Version: server.Version}, nil)
	addTool(s, &sdk.Tool{
		Name: "bug_list", Description: "List local bug cards and their linked jtao work items.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ struct{}) (bugList, error) {
		cards, err := bridge.ListBugs(ctx)
		return bugList{Cards: cards}, err
	})
	addTool(s, &sdk.Tool{
		Name: "bug_sync", Description: "Import bugs from enabled Meegle projects into the local board. Pass projectId to sync one project.",
	}, bridge.Sync)
	addTool(s, &sdk.Tool{
		Name: "bug_triage", Description: "Re-run boundary classification for a bug card, optionally adding context.",
	}, bridge.Triage)
	addTool(s, &sdk.Tool{
		Name: "bug_dispatch_fix", Description: "Launch a jtao Solo fix for a bug with a verified frontend root cause.",
	}, bridge.DispatchFix)
	return s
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
