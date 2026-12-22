package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao-bridge/internal/channel/larkreg"
	"github.com/JacobZyy/jtao-bridge/internal/mcp"
	"github.com/JacobZyy/jtao-bridge/internal/server"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newRootCommand(runCLIRegistration).ExecuteContext(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCommand(runner larkreg.Runner) *cobra.Command {
	root := &cobra.Command{
		Use: "jtao-bridge", Short: "Feishu and Meegle bug bridge for jtao", Version: server.Version,
		SilenceUsage: true, SilenceErrors: true,
	}
	root.AddCommand(&cobra.Command{
		Use: "version", Short: "Print the Git commit SHA", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), server.Commit)
			return err
		},
	})
	var addr string
	serve := &cobra.Command{
		Use: "serve", Short: "Serve the loopback HTTP and SSE API", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			return bridge.Serve(addr, cmd.OutOrStdout())
		}),
	}
	serve.Flags().StringVar(&addr, "addr", "127.0.0.1:0", "Loopback address to bind")
	root.AddCommand(serve, newInitCommand(runner), newBotCommand(runner), newAuthCommand(runner), newDoctorCommand(), newBugCommand(), newProjectCommand(), &cobra.Command{
		Use: "mcp", Short: "Serve bug tools over MCP stdio", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			return mcp.Run(cmd.Context(), bridge)
		}),
	})
	return root
}

func withBridge(run func(*cobra.Command, []string, *server.Bridge) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) (err error) {
		bridge, err := server.Open(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, bridge.Close()) }()
		return run(cmd, args, bridge)
	}
}

func printJSON(cmd *cobra.Command, value any) error {
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}
