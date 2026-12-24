package main

import (
	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao-bridge/internal/server"
)

func newProjectCommand() *cobra.Command {
	group := &cobra.Command{Use: "project", Short: "Manage Meegle story and Feishu chat bindings"}
	var syncAfterBind bool
	bindRequest := server.BindRequest{SyncAfterBind: &syncAfterBind}
	bind := &cobra.Command{
		Use: "bind", Short: "Bind a Meegle story and discover its repositories", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			result, err := bridge.BindProject(cmd.Context(), bindRequest)
			if err != nil {
				return err
			}
			return printJSON(cmd, result)
		}),
	}
	bind.Flags().StringVar(&bindRequest.ChatID, "chat-id", "", "Feishu chat ID")
	bind.Flags().StringVar(&bindRequest.StoryURL, "story-url", "", "Meegle story URL")
	bind.Flags().StringVar(&bindRequest.ProjectKey, "project-key", "", "Meegle project key")
	bind.Flags().StringVar(&bindRequest.StoryID, "story-id", "", "Meegle story ID")
	bind.Flags().StringVar(&bindRequest.WorkspaceRoot, "workspace", "", "Absolute path to the primary workspace")
	bind.Flags().BoolVar(&syncAfterBind, "sync", true, "Sync bugs after binding")
	var unbindRequest server.UnbindRequest
	unbind := &cobra.Command{
		Use: "unbind", Short: "Remove a chat binding or archive and disable a project", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			result, err := bridge.UnbindProject(cmd.Context(), unbindRequest)
			if err != nil {
				return err
			}
			return printJSON(cmd, result)
		}),
	}
	unbind.Flags().StringVar(&unbindRequest.ChatID, "chat-id", "", "Feishu chat ID to unbind")
	unbind.Flags().StringVar(&unbindRequest.ProjectID, "project-id", "", "Project ID to unbind or archive")
	var projectID string
	var restore bool
	archive := &cobra.Command{
		Use: "archive", Short: "Archive or restore a project", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			project, err := bridge.ArchiveProject(cmd.Context(), projectID, !restore)
			if err != nil {
				return err
			}
			return printJSON(cmd, project)
		}),
	}
	archive.Flags().StringVar(&projectID, "project-id", "", "Project ID")
	archive.Flags().BoolVar(&restore, "restore", false, "Restore the project")
	_ = archive.MarkFlagRequired("project-id")
	group.AddCommand(bind, unbind, archive, &cobra.Command{
		Use: "list", Short: "List configured bug projects and their bindings", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			return printJSON(cmd, bridge.ListProjects())
		}),
	})
	return group
}
