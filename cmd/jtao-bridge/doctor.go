package main

import (
	"errors"
	"os"
	"os/exec"

	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

type diagnostic struct {
	OK    bool   `json:"ok"`
	Path  string `json:"path,omitempty"`
	Error string `json:"error,omitempty"`
}

func check(path string, err error) diagnostic {
	result := diagnostic{OK: err == nil, Path: path}
	if err != nil {
		result.Error = err.Error()
	}
	return result
}

func newDoctorCommand() *cobra.Command {
	return &cobra.Command{
		Use: "doctor", Short: "Check bridge configuration, database path, and dependencies", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, loadErr := config.Load()
			configPath, _ := config.ConfigPath()
			dbPath, dbErr := config.DBPath()
			if dbErr == nil {
				var info os.FileInfo
				info, dbErr = os.Stat(dbPath)
				if dbErr == nil && !info.Mode().IsRegular() {
					dbErr = errors.New("database path is not a regular file")
				}
			}
			checks := map[string]diagnostic{"config": check(configPath, loadErr), "database": check(dbPath, dbErr)}
			for _, binary := range []string{"codex", "jtao", "meegle"} {
				checks[binary] = check(exec.LookPath(binary))
			}
			if cfg.ChannelMode == config.ChannelModeSDKWS {
				var err error
				if os.Getenv("LARK_APP_ID") == "" || os.Getenv("LARK_APP_SECRET") == "" {
					err = errors.New("set LARK_APP_ID and LARK_APP_SECRET for sdk_ws")
				}
				checks["sdk_ws"] = check("", err)
			} else {
				checks["lark-cli"] = check(exec.LookPath("lark-cli"))
			}
			return printJSON(cmd, checks)
		},
	}
}
