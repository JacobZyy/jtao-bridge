package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/scene/registration"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao-bridge/internal/channel/larkreg"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/server"
)

func newInitCommand(runner larkreg.Runner) *cobra.Command {
	var create, skip bool
	var opts server.BotRegistrationOptions
	cmd := &cobra.Command{
		Use: "init", Short: "Initialize bridge configuration and database", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.Validate(); err != nil {
				return err
			}
			interactive := isTerminal(cmd.InOrStdin()) && isTerminal(cmd.OutOrStdout())
			register, err := shouldRegisterBot(create, skip, interactive)
			if err != nil {
				return err
			}
			if err := config.Initialize(); err != nil {
				return err
			}
			return withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
				if register {
					return registerBot(cmd, bridge, opts, runner)
				}
				configPath, configErr := config.ConfigPath()
				dbPath, dbErr := config.DBPath()
				if err := errors.Join(configErr, dbErr); err != nil {
					return err
				}
				return printJSON(cmd, map[string]string{"configPath": configPath, "databasePath": dbPath})
			})(cmd, args)
		},
	}
	cmd.Flags().BoolVar(&create, "create-bot", false, "Register and configure a new Feishu or Lark bot")
	cmd.Flags().BoolVar(&skip, "skip-bot", false, "Skip bot registration")
	cmd.MarkFlagsMutuallyExclusive("create-bot", "skip-bot")
	bindBotRegistrationFlags(cmd, &opts)
	return cmd
}

func shouldRegisterBot(create, skip, interactive bool) (bool, error) {
	if create {
		return true, nil
	}
	if skip || !interactive {
		return false, nil
	}
	_, err := config.ResolveLarkCredentials()
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	return false, err
}

func newBotCommand(runner larkreg.Runner) *cobra.Command {
	group := &cobra.Command{Use: "bot", Short: "Manage the Feishu or Lark bot"}
	var opts server.BotRegistrationOptions
	create := &cobra.Command{
		Use: "create", Short: "Register and configure a new Feishu or Lark bot", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runBotCreation(cmd, args, opts, runner) },
	}
	bindBotRegistrationFlags(create, &opts)
	group.AddCommand(create)
	return group
}

func bindBotRegistrationFlags(cmd *cobra.Command, opts *server.BotRegistrationOptions) {
	cmd.Flags().StringVar(&opts.Name, "name", "", "Bot name shown on the registration page")
	cmd.Flags().StringVar(&opts.Desc, "desc", "", "Bot description shown on the registration page")
	cmd.Flags().StringVar(&opts.Brand, "brand", "feishu", "Tenant brand (feishu or lark)")
	cmd.Flags().DurationVar(&opts.Timeout, "timeout", server.DefaultBotRegistrationTimeout, "Time to wait for bot registration")
}

func runBotCreation(cmd *cobra.Command, args []string, opts server.BotRegistrationOptions, runner larkreg.Runner) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	return withBridge(func(cmd *cobra.Command, _ []string, bridge *server.Bridge) error {
		return registerBot(cmd, bridge, opts, runner)
	})(cmd, args)
}

func registerBot(cmd *cobra.Command, bridge *server.Bridge, opts server.BotRegistrationOptions, runner larkreg.Runner) error {
	configPath, configErr := config.ConfigPath()
	credentialsPath, credentialsErr := config.CredentialsPath()
	if err := errors.Join(configErr, credentialsErr); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	var qrErr error
	summary, err := bridge.RegisterBot(ctx, opts, func(registrationCtx context.Context, info *registration.QRCodeInfo) {
		qrErr = printRegistrationQR(registrationCtx, cmd.ErrOrStderr(), info.URL)
		if qrErr != nil {
			cancel()
		}
	}, runner)
	if qrErr != nil {
		return qrErr
	}
	if err != nil {
		return err
	}
	return printJSON(cmd, struct {
		server.BotRegistrationSummary
		ConfigPath      string `json:"configPath"`
		CredentialsPath string `json:"credentialsPath"`
	}{summary, configPath, credentialsPath})
}

// The SDK prints tenant diagnostics directly to stdout. During the
// standalone CLI flow, send those diagnostics to stderr before printing JSON.
func runCLIRegistration(ctx context.Context, opts *registration.Options) (*registration.RegisterAppResult, error) {
	stdout := os.Stdout
	os.Stdout = os.Stderr
	defer func() { os.Stdout = stdout }()
	return registration.RegisterApp(ctx, opts)
}

func printRegistrationQR(ctx context.Context, out io.Writer, url string) error {
	if _, err := fmt.Fprintf(out, "Open or scan this URL to register the bot.\n%s\n", url); err != nil {
		return err
	}
	if isTerminal(out) {
		qrCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if qr, err := exec.CommandContext(qrCtx, "lark-cli", "auth", "qrcode", url, "--ascii").Output(); err == nil {
			_, _ = out.Write(qr)
		}
	}
	return nil
}

func isTerminal(stream any) bool {
	file, ok := stream.(*os.File)
	return ok && (isatty.IsTerminal(file.Fd()) || isatty.IsCygwinTerminal(file.Fd()))
}
