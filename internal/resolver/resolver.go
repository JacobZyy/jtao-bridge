package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

type ResolveInput struct {
	ChatID           string `json:"chatId"`
	ChatName         string `json:"chatName"`
	MeegleProjectKey string `json:"meegleProjectKey"`
	MeegleSimpleName string `json:"meegleSimpleName"`
	MeegleStoryID    string `json:"meegleStoryId"`
	MeegleStoryName  string `json:"meegleStoryName"`
	MeegleStoryURL   string `json:"meegleStoryUrl"`
	Hint             string `json:"hint"`
}

type ResolvedRepo struct {
	Name      string          `json:"name"`
	Branch    string          `json:"branch"`
	RepoRole  config.RepoRole `json:"repoRole"`
	GitURL    string          `json:"gitUrl"`
	LocalPath string          `json:"localPath"`
	State     string          `json:"state"`
}

type ResolveOutput struct {
	Repos []ResolvedRepo `json:"repos"`
}

func Invoke(ctx context.Context, command []string, input ResolveInput) (ResolveOutput, error) {
	if len(command) == 0 {
		return ResolveOutput{}, nil
	}
	var stdin bytes.Buffer
	if err := json.NewEncoder(&stdin).Encode(input); err != nil {
		return ResolveOutput{}, fmt.Errorf("encode repo resolver input: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdin = &stdin
	cmd.WaitDelay = time.Second
	stdout, err := cmd.Output()
	if ctx.Err() != nil {
		return ResolveOutput{}, fmt.Errorf("run repo resolver: %w", ctx.Err())
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
				err = fmt.Errorf("%w: %s", err, stderr)
			}
		}
		return ResolveOutput{}, fmt.Errorf("run repo resolver: %w", err)
	}
	var result *ResolveOutput
	if err := json.Unmarshal(stdout, &result); err != nil {
		return ResolveOutput{}, fmt.Errorf("decode repo resolver output: %w", err)
	}
	if result == nil {
		return ResolveOutput{}, errors.New("repo resolver output must be a JSON object")
	}
	return *result, nil
}
