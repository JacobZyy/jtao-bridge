package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao-bridge/internal/channel"
	"github.com/JacobZyy/jtao-bridge/internal/channel/larkreg"
	"github.com/JacobZyy/jtao-bridge/internal/server"
)

type authProvider struct {
	binary     string
	statusArgs []string
	loginArgs  []string
}

var authProviders = map[string]authProvider{
	"lark":   {binary: "lark-cli", statusArgs: []string{"--json"}, loginArgs: []string{"--domain", "im,event"}},
	"meegle": {binary: "meegle", statusArgs: []string{"--format", "json"}},
}

func newAuthCommand(runner larkreg.Runner) *cobra.Command {
	group := &cobra.Command{Use: "auth", Short: "Check or authorize the connector CLIs"}
	providers := []string{"lark", "meegle"}
	var host string
	var createBot bool
	var registration server.BotRegistrationOptions
	login := &cobra.Command{
		Use: "login {lark|meegle}", Short: "Log in with the selected connector CLI", ValidArgs: providers,
		Args: cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if createBot {
				if args[0] != "lark" {
					return errors.New("--new applies to Lark login")
				}
				if host != "" {
					return errors.New("--host applies to Meegle login")
				}
				return runBotCreation(cmd, args, registration, runner)
			}
			for _, flag := range []string{"name", "desc", "brand", "timeout"} {
				if cmd.Flags().Changed(flag) {
					return fmt.Errorf("--%s requires Lark login with --new", flag)
				}
			}
			provider := authProviders[args[0]]
			params := append([]string{"auth", "login"}, provider.loginArgs...)
			if host != "" {
				if args[0] != "meegle" {
					return errors.New("--host applies to Meegle login")
				}
				params = append(params, "--host", host)
			}
			process := exec.CommandContext(cmd.Context(), provider.binary, params...)
			process.Stdin, process.Stdout, process.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
			return process.Run()
		},
	}
	login.Flags().StringVar(&host, "host", "", "Meegle host for OAuth login")
	login.Flags().BoolVar(&createBot, "new", false, "Register and configure a new Feishu or Lark bot")
	bindBotRegistrationFlags(login, &registration)
	group.AddCommand(login, &cobra.Command{
		Use: "status [lark|meegle]", Short: "Show connector authentication status", ValidArgs: providers,
		Args: cobra.MatchAll(cobra.MaximumNArgs(1), cobra.OnlyValidArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				args = providers
			}
			return authStatus(cmd, args)
		},
	})
	return group
}

func authStatus(cmd *cobra.Command, providers []string) error {
	result := make(map[string]any, len(providers))
	var failures []error
	for _, name := range providers {
		provider := authProviders[name]
		ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
		args := append([]string{"auth", "status"}, provider.statusArgs...)
		stdout, stderr, err := (channel.ExecRunner{}).Run(ctx, provider.binary, args...)
		cancel()
		if err == nil && !json.Valid(stdout) {
			err = errors.New("invalid JSON from authentication status")
		}
		if err != nil {
			if detail := strings.TrimSpace(string(stderr)); detail != "" {
				err = fmt.Errorf("%w: %s", err, detail)
			}
			failure := fmt.Errorf("%s auth status: %w", provider.binary, err)
			result[name] = map[string]string{"error": failure.Error()}
			failures = append(failures, failure)
			continue
		}
		result[name] = json.RawMessage(stdout)
	}
	return errors.Join(printJSON(cmd, result), errors.Join(failures...))
}
