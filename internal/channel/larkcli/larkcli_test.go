package larkcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

const ndjsonMessage = `{"type":"im.message.receive_v1","event_id":"ev_1","chat_id":"oc_group","chat_type":"group","message_id":"om_message","sender_id":"ou_sender","message_type":"text","content":"@Owner Button is broken","mentions":[{"id":"ou_owner","key":"@_user_1","name":"Owner"}]}`

type consumerFunc func(string, ...string) (ConsumeProcess, error)

func (f consumerFunc) Start(binary string, args ...string) (ConsumeProcess, error) {
	return f(binary, args...)
}

type commandFunc func(context.Context, string, ...string) ([]byte, []byte, error)

func (f commandFunc) Run(ctx context.Context, binary string, args ...string) ([]byte, []byte, error) {
	return f(ctx, binary, args...)
}

func TestListenWaitsForReadinessAndStopsByStdinEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adapter := New("lark-cli", consumerFunc(func(binary string, args ...string) (ConsumeProcess, error) {
		want := []string{"event", "consume", "im.message.receive_v1", "--as", "bot"}
		if binary != "lark-cli" || !slices.Equal(args, want) {
			t.Fatalf("unexpected consume command: %q %q", binary, args)
		}
		return (execConsumeRunner{}).Start(os.Args[0], "-test.run=^TestConsumeChild$", "--", "larkcli-child")
	}), nil)

	ready, received := 0, 0
	err := adapter.Listen(ctx, func() { ready++ }, func(_ context.Context, event gateway.InboundEvent) error {
		received++
		cancel()
		if ready != 1 {
			return fmt.Errorf("message delivered with %d readiness notifications", ready)
		}
		if event.Channel != gateway.ChannelLarkIM || event.ChatType != gateway.ChatGroup ||
			event.EventID != "ev_1" || event.MessageID != "om_message" || event.ChatID != "oc_group" ||
			event.SenderOpenID != "ou_sender" || event.MessageType != "text" || event.Content != "@Owner Button is broken" ||
			!slices.Equal(event.MentionOpenIDs, []string{"ou_owner"}) || string(event.Payload) != ndjsonMessage {
			return fmt.Errorf("unexpected normalized event: %+v", event)
		}
		return nil
	})
	var exitErr *exec.ExitError
	if !errors.Is(err, context.Canceled) || errors.As(err, &exitErr) || err.Error() != context.Canceled.Error() || ready != 1 || received != 1 {
		t.Fatalf("listen err=%v, ready=%d, received=%d", err, ready, received)
	}
}

func TestConsumeChild(t *testing.T) {
	if os.Args[len(os.Args)-1] != "larkcli-child" {
		return
	}
	fmt.Fprintln(os.Stdout, ndjsonMessage)
	fmt.Fprintln(os.Stderr, "[event] ready event_key=im.message.receive_v1")
	stdinDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, os.Stdin)
		stdinDone <- err
	}()
	select {
	case err := <-stdinDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent did not close stdin")
	}
	fmt.Fprintln(os.Stderr, "[event] exited (reason: signal)")
	os.Exit(0)
}

type exitedProcess struct {
	stdout, stderr io.Reader
	closed         int
	exit           error
}

func (p *exitedProcess) Stdout() io.Reader { return p.stdout }
func (p *exitedProcess) Stderr() io.Reader { return p.stderr }
func (p *exitedProcess) CloseStdin() error {
	p.closed++
	return nil
}
func (p *exitedProcess) Wait() error { return p.exit }

func TestListenDoesNotDeliverEventsWhenStartupFails(t *testing.T) {
	exit := errors.New("exit status 3")
	process := &exitedProcess{
		stdout: strings.NewReader(ndjsonMessage + "\n"),
		stderr: strings.NewReader("[event] ready event_key=im.chat.updated_v1\nmissing bot credentials\n"),
		exit:   exit,
	}
	adapter := New("", consumerFunc(func(string, ...string) (ConsumeProcess, error) { return process, nil }), nil)
	err := adapter.Listen(context.Background(), func() { t.Fatal("reported ready for a different event key") },
		func(context.Context, gateway.InboundEvent) error {
			t.Fatal("delivered an event without a ready marker")
			return nil
		})
	if !errors.Is(err, exit) || !strings.Contains(err.Error(), "missing bot credentials") || process.closed != 1 {
		t.Fatalf("listen err=%v, stdin closes=%d", err, process.closed)
	}
}

func TestReplyRequiresApprovalAndUsesLiteralText(t *testing.T) {
	ctx := context.Background()
	calls := 0
	adapter := New("", nil, commandFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
		calls++
		want := []string{"im", "+messages-reply", "--as", "bot", "--message-id", "om_message", "--msg-type", "text",
			"--content", `{"text":"@literal\nResolved"}`, "--format", "json"}
		if binary != "lark-cli" || !slices.Equal(args, want) {
			t.Fatalf("unexpected reply command: %q %q", binary, args)
		}
		return []byte(`{"ok":true,"identity":"bot","data":{"message_id":"om_reply"}}`), nil, nil
	}))
	for _, token := range []*gateway.HumanApprovalToken{nil, {}} {
		if err := adapter.Reply(ctx, token, "om_message", "text"); !errors.Is(err, gateway.ErrHumanApprovalRequired) {
			t.Fatalf("got %v for invalid approval", err)
		}
	}
	if err := gateway.WithCLIResolution(ctx, true, gateway.ResolutionTarget{ReplyMessageID: "om_message"}, func(token *gateway.HumanApprovalToken) error {
		if err := adapter.Reply(ctx, token, "om_message", "@literal\nResolved"); err != nil {
			return err
		}
		if err := adapter.Reply(ctx, token, "om_message", "replay"); !errors.Is(err, gateway.ErrHumanApprovalRequired) {
			t.Fatalf("replayed reply got %v", err)
		}
		return nil
	}); err != nil || calls != 1 {
		t.Fatalf("reply err=%v, commands=%d", err, calls)
	}
}

func TestReplyReportsCLIErrorEnvelope(t *testing.T) {
	ctx := context.Background()
	adapter := New("", nil, commandFunc(func(context.Context, string, ...string) ([]byte, []byte, error) {
		return []byte(`{"ok":false,"error":{"message":"missing permission"}}`), nil, nil
	}))
	err := gateway.WithCLIResolution(ctx, true, gateway.ResolutionTarget{ReplyMessageID: "om_message"}, func(token *gateway.HumanApprovalToken) error {
		return adapter.Reply(ctx, token, "om_message", "Resolved")
	})
	if err == nil || !strings.Contains(err.Error(), "missing permission") {
		t.Fatalf("reply err=%v, want CLI business failure", err)
	}
}
