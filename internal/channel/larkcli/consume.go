package larkcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

const (
	readyMarker  = "[event] ready"
	maxLineBytes = 4 << 20
)

func (a *Adapter) Listen(ctx context.Context, onReady func(), handle gateway.EventHandler) (listenErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	process, err := a.consumer.Start(a.binary, "event", "consume", messageEventKey, "--as", "bot")
	if err != nil {
		return fmt.Errorf("start lark-cli event consume: %w", err)
	}
	closeStdin := sync.OnceFunc(func() { _ = process.CloseStdin() })
	stopClose := context.AfterFunc(ctx, closeStdin)
	defer stopClose()

	started := make(chan bool, 1)
	stderrDone := make(chan stderrResult, 1)
	go func() {
		stderrDone <- monitorStderr(process.Stderr(), started, closeStdin)
	}()

	stdout := process.Stdout()
	var ready bool
	defer func() {
		closeStdin()
		// Drain both pipes before Wait, which closes exec.Cmd's pipe readers.
		_, drainErr := io.Copy(io.Discard, stdout)
		stderr := <-stderrDone
		waitErr := process.Wait()
		if waitErr != nil {
			waitErr = withDiagnostic(fmt.Errorf("lark-cli event consume exited: %w", waitErr), stderr.lastLine)
		} else if !ready && ctx.Err() == nil {
			waitErr = withDiagnostic(errors.New("lark-cli event consume exited before readiness"), stderr.lastLine)
		}
		listenErr = errors.Join(ctx.Err(), listenErr, stderr.err, drainErr, waitErr)
	}()

	select {
	case ready = <-started:
		if ready && ctx.Err() == nil {
			if onReady != nil {
				onReady()
			}
			return readMessages(ctx, stdout, handle)
		}
	case <-ctx.Done():
	}
	return nil
}

type stderrResult struct {
	lastLine string
	err      error
}

func monitorStderr(stderr io.Reader, started chan<- bool, closeStdin func()) stderrResult {
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(nil, maxLineBytes)
	var ready bool
	var lastLine string
	for scanner.Scan() {
		line := scanner.Text()
		if !ready && (line == readyMarker || line == readyMarker+" event_key="+messageEventKey) {
			ready = true
			started <- true
		}
		if line != "" {
			lastLine = line
		}
	}
	if !ready {
		started <- false
	}
	if err := scanner.Err(); err != nil {
		closeStdin()
		_, drainErr := io.Copy(io.Discard, stderr)
		return stderrResult{lastLine: lastLine, err: errors.Join(fmt.Errorf("read lark-cli stderr: %w", err), drainErr)}
	}
	return stderrResult{lastLine: lastLine}
}

func readMessages(ctx context.Context, stdout io.Reader, handle gateway.EventHandler) error {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(nil, maxLineBytes)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		event, err := decodeMessage(scanner.Bytes())
		if err != nil {
			return err
		}
		if err := handle(ctx, event); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read lark-cli stdout: %w", err)
	}
	return nil
}

func decodeMessage(raw []byte) (gateway.InboundEvent, error) {
	var message struct {
		Type        string           `json:"type"`
		EventID     string           `json:"event_id"`
		ChatID      string           `json:"chat_id"`
		ChatType    gateway.ChatType `json:"chat_type"`
		MessageID   string           `json:"message_id"`
		SenderID    string           `json:"sender_id"`
		MessageType string           `json:"message_type"`
		Content     string           `json:"content"`
		Mentions    []struct {
			ID string `json:"id"`
		} `json:"mentions"`
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		return gateway.InboundEvent{}, fmt.Errorf("decode lark-cli event: %w", err)
	}
	if message.Type != messageEventKey {
		return gateway.InboundEvent{}, fmt.Errorf("unexpected lark-cli event type %q", message.Type)
	}
	mentions := make([]string, 0, len(message.Mentions))
	for _, mention := range message.Mentions {
		if mention.ID != "" {
			mentions = append(mentions, mention.ID)
		}
	}
	return gateway.InboundEvent{
		Channel:        gateway.ChannelLarkIM,
		EventID:        message.EventID,
		ChatID:         message.ChatID,
		ChatType:       message.ChatType,
		MessageID:      message.MessageID,
		SenderOpenID:   message.SenderID,
		MentionOpenIDs: mentions,
		MessageType:    message.MessageType,
		Content:        message.Content,
		Payload:        bytes.Clone(raw),
	}, nil
}
