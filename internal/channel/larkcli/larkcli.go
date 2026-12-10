package larkcli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/channel"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

const messageEventKey = "im.message.receive_v1"

type Adapter struct {
	binary   string
	consumer ConsumeRunner
	commands channel.Runner
}

var _ gateway.ChannelAdapter = (*Adapter)(nil)

func New(binary string, consumer ConsumeRunner, commands channel.Runner) *Adapter {
	if binary == "" {
		binary = "lark-cli"
	}
	if consumer == nil {
		consumer = execConsumeRunner{}
	}
	if commands == nil {
		commands = channel.ExecRunner{}
	}
	return &Adapter{binary: binary, consumer: consumer, commands: commands}
}

func (a *Adapter) Reply(ctx context.Context, approval *gateway.HumanApprovalToken, messageID, text string) error {
	if err := approval.AuthorizeFeishuReply(messageID); err != nil {
		return err
	}
	content, _ := json.Marshal(map[string]string{"text": text})
	stdout, stderr, err := a.commands.Run(ctx, a.binary, "im", "+messages-reply", "--as", "bot",
		"--message-id", messageID, "--msg-type", "text", "--content", string(content), "--format", "json")
	if err != nil {
		return withDiagnostic(fmt.Errorf("lark-cli reply: %w", err), string(stderr))
	}
	var result struct {
		OK    bool `json:"ok"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout, &result); err != nil {
		return fmt.Errorf("decode lark-cli reply result: %w", err)
	}
	if !result.OK {
		return withDiagnostic(fmt.Errorf("lark-cli reply failed"), result.Error.Message)
	}
	return nil
}

func withDiagnostic(err error, diagnostic string) error {
	if diagnostic = strings.TrimSpace(diagnostic); diagnostic != "" {
		return fmt.Errorf("%w: %s", err, diagnostic)
	}
	return err
}
