package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/server"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func newBugCommand() *cobra.Command {
	group := &cobra.Command{Use: "bug", Short: "Inspect and manage the bug board"}
	var syncRequest bug.SyncRequest
	sync := &cobra.Command{
		Use: "sync", Short: "Import bugs from enabled Meegle projects", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			result, err := bridge.Sync(cmd.Context(), syncRequest)
			if err != nil {
				return err
			}
			if err := printJSON(cmd, result); err != nil {
				return err
			}
			if len(result.Summary.Errors) != 0 {
				return errors.New("Meegle sync failed for one or more projects")
			}
			return nil
		}),
	}
	sync.Flags().StringVar(&syncRequest.ProjectID, "project-id", "", "Sync one enabled project")
	triage := &cobra.Command{
		Use: "triage BUG_ID", Short: "Queue the bug for T3 thread triage", Args: cobra.ExactArgs(1),
		RunE: withBridge(func(cmd *cobra.Command, args []string, bridge *server.Bridge) error {
			card, err := bridge.Triage(cmd.Context(), bug.TriageRequest{BugID: args[0]})
			if err != nil {
				return err
			}
			return printJSON(cmd, card)
		}),
	}
	group.AddCommand(sync, triage, newRecordTriageCommand(), newResolveCommand(), newShowCommand(), newLinkWorkItemCommand(), &cobra.Command{
		Use: "list", Short: "List local bug cards", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			cards, err := bridge.ListBugs(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(cmd, cards)
		}),
	})
	return group
}

func newLinkWorkItemCommand() *cobra.Command {
	var req server.LinkWorkItemRequest
	cmd := &cobra.Command{
		Use: "link-workitem", Short: "Link an existing jtao work item to a local bug card", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			card, err := bridge.LinkWorkItem(cmd.Context(), req)
			if err != nil {
				return err
			}
			return printJSON(cmd, card)
		}),
	}
	cmd.Flags().StringVar(&req.BugID, "bug-id", "", "Local bug card ID")
	cmd.Flags().StringVar(&req.WorkspacePath, "workspace", "", "Path to the jtao workspace")
	cmd.Flags().StringVar(&req.WorkItemID, "work-item-id", "", "jtao work item ID")
	cmd.Flags().StringVar(&req.Title, "title", "", "Work item title")
	for _, name := range []string{"bug-id", "workspace", "work-item-id"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func newShowCommand() *cobra.Command {
	var req server.ShowBugRequest
	var text bool
	cmd := &cobra.Command{
		Use: "show BUG_ID_OR_MEEGLE_ID", Short: "Show a local bug card, linked threads and work items, project, and images", Args: cobra.ExactArgs(1),
		RunE: withBridge(func(cmd *cobra.Command, args []string, bridge *server.Bridge) error {
			req.ID = args[0]
			result, err := bridge.ShowBug(cmd.Context(), req)
			if err != nil {
				return err
			}
			if text {
				_, err := fmt.Fprint(cmd.OutOrStdout(), result.Text())
				return err
			}
			return printJSON(cmd, result)
		}),
	}
	cmd.Flags().BoolVar(&text, "text", false, "Print a plain-text summary instead of JSON")
	cmd.Flags().BoolVar(&req.Live, "live", false, "Fetch the current Meegle work item and comments")
	cmd.Flags().BoolVar(&req.WithComments, "with-comments", false, "Fetch Meegle comments without requiring --live")
	return cmd
}

func newResolveCommand() *cobra.Command {
	var req bug.ResolveRequest
	var yes bool
	var fields []string
	cmd := &cobra.Command{
		Use: "resolve BUG_ID", Short: "Resolve a bug and sync its confirmed resolution", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return fmt.Errorf("%w: bug resolve requires --yes", gateway.ErrHumanApprovalRequired)
			}
			return withBridge(func(cmd *cobra.Command, args []string, bridge *server.Bridge) error {
				req.BugID = args[0]
				for _, field := range fields {
					key, value, ok := strings.Cut(field, "=")
					if !ok {
						return errors.New("--field requires KEY=VALUE")
					}
					req.Fields = append(req.Fields, meegle.FieldUpdate{FieldKey: key, FieldValue: value})
				}
				return resolve(cmd, bridge, req, yes)
			})(cmd, args)
		},
	}
	cmd.Flags().StringVar(&req.RootCause, "root-cause", "", "Confirmed root cause")
	cmd.Flags().StringVar(&req.Solution, "solution", "", "Confirmed solution")
	cmd.Flags().StringArrayVar(&fields, "field", nil, "Additional required KEY=VALUE (repeatable)")
	cmd.Flags().StringVar(&req.TransitionID, "transition-id", "", "Meegle transition ID or node:<ID>")
	cmd.Flags().BoolVar(&req.ReplyInChat, "reply-in-chat", false, "Reply to the original Feishu message")
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the resolution and its external writes")
	return cmd
}

func resolve(cmd *cobra.Command, bridge *server.Bridge, req bug.ResolveRequest, yes bool) error {
	ctx := cmd.Context()
	resolver := bridge.Resolver()
	target, err := resolver.ResolutionTarget(ctx, req)
	if err != nil {
		return err
	}
	var card store.BugCard
	resolveErr := gateway.WithCLIResolution(ctx, yes, target, func(approval *gateway.HumanApprovalToken) error {
		var err error
		card, err = resolver.ResolveBug(ctx, req, approval)
		return err
	})
	if resolveErr != nil && !errors.Is(resolveErr, bug.ErrResolutionSyncFailed) {
		return resolveErr
	}
	result, err := bridge.CardWithLinks(ctx, card)
	if err != nil {
		return errors.Join(resolveErr, err)
	}
	return errors.Join(resolveErr, printJSON(cmd, result))
}

func newRecordTriageCommand() *cobra.Command {
	var req bug.RecordTriageResultRequest
	var verdict, column, path, rootCauseDraft, solutionDraft string
	var repos []string
	cmd := &cobra.Command{Use: "record-triage BUG_ID", Short: "Save local investigation findings", Args: cobra.ExactArgs(1),
		RunE: withBridge(func(cmd *cobra.Command, args []string, b *server.Bridge) error {
			req.BoundaryVerdict = store.BoundaryVerdict(verdict)
			req.ColumnStatus = store.ColumnStatus(column)
			if cmd.Flags().Changed("root-cause-draft") {
				req.RootCauseDraft = &rootCauseDraft
			}
			if cmd.Flags().Changed("solution-draft") {
				req.SolutionDraft = &solutionDraft
			}
			for _, name := range repos {
				req.MatchedRepos = append(req.MatchedRepos, store.BugMatchedRepo{Name: name})
			}
			if path != "" {
				var data []byte
				var err error
				if path == "-" {
					data, err = io.ReadAll(cmd.InOrStdin())
				} else {
					data, err = os.ReadFile(path)
				}
				if err != nil {
					return err
				}
				if err = json.Unmarshal(data, &req); err != nil {
					return err
				}
				if req.BugID != "" && req.BugID != args[0] {
					return errors.New("JSON bugId differs from BUG_ID")
				}
			}
			req.BugID = args[0]
			card, err := b.RecordTriageResult(cmd.Context(), req)
			if err != nil {
				return err
			}
			return printJSON(cmd, card)
		})}
	f := cmd.Flags()
	f.StringVar(&verdict, "verdict", "", "Boundary verdict")
	f.StringVar(&req.TriageSummary, "summary", "", "Investigation summary")
	f.StringVar(&req.BoundaryReason, "reason", "", "Boundary reason")
	f.StringArrayVar(&req.DecisionQuestions, "question", nil, "Decision question (repeatable)")
	f.StringArrayVar(&req.EvidenceRefs, "evidence", nil, "Evidence reference (repeatable)")
	f.StringArrayVar(&repos, "repo", nil, "Repository name (repeatable)")
	f.StringVar(&rootCauseDraft, "root-cause-draft", "", "Root cause draft")
	f.StringVar(&solutionDraft, "solution-draft", "", "Solution draft")
	f.StringVar(&req.HandoffDraft, "handoff", "", "Handoff draft")
	f.StringVar(&column, "column", "", "Explicit board column")
	f.StringVar(&path, "json", "", "JSON file or - for stdin, supplied fields override flags")
	return cmd
}
