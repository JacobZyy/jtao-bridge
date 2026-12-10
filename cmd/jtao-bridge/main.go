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

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/mcp"
	"github.com/JacobZyy/jtao-bridge/internal/server"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newRootCommand().ExecuteContext(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use: "jtao-bridge", Short: "Feishu and Meegle bug bridge for jtao", Version: server.Version,
		SilenceUsage: true, SilenceErrors: true,
	}
	var addr string
	serve := &cobra.Command{
		Use: "serve", Short: "Serve the loopback HTTP and SSE API", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			return bridge.Serve(addr, cmd.OutOrStdout())
		}),
	}
	serve.Flags().StringVar(&addr, "addr", "127.0.0.1:0", "Loopback address to bind")
	root.AddCommand(serve, newAuthCommand(), newDoctorCommand(), newBugCommand(), &cobra.Command{
		Use: "init", Short: "Initialize bridge configuration and database", Args: cobra.NoArgs,
		RunE: initBridge,
	}, &cobra.Command{
		Use: "mcp", Short: "Serve bug tools over MCP stdio", Args: cobra.NoArgs,
		RunE: withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
			return mcp.Run(cmd.Context(), bridge)
		}),
	})
	return root
}

func initBridge(cmd *cobra.Command, args []string) error {
	if err := config.Initialize(); err != nil {
		return err
	}
	return withBridge(func(cmd *cobra.Command, _ []string, _ *server.Bridge) error {
		configPath, configErr := config.ConfigPath()
		dbPath, dbErr := config.DBPath()
		if err := errors.Join(configErr, dbErr); err != nil {
			return err
		}
		return printJSON(cmd, map[string]string{"configPath": configPath, "databasePath": dbPath})
	})(cmd, args)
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
