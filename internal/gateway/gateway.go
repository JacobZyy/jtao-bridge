package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

const ChannelLarkIM = "lark_im"

type ChatType string

const (
	ChatGroup  ChatType = "group"
	ChatDirect ChatType = "p2p"
)

type InboundEvent struct {
	Channel        string
	EventID        string
	ChatID         string
	ChatType       ChatType
	MessageID      string
	SenderOpenID   string
	MentionOpenIDs []string
	MessageType    string
	Content        string
	Payload        []byte
}

type EventHandler func(context.Context, InboundEvent) error

type ChannelAdapter interface {
	Listen(ctx context.Context, onReady func(), handle EventHandler) error
	Reply(ctx context.Context, approval *HumanApprovalToken, messageID, text string) error
}

type EventStore interface {
	CreateBotEvent(context.Context, store.BotEvent) (bool, error)
	UpdateBotEvent(context.Context, store.BotEvent) error
}

// BugSpecialist is the sole ingress handler. It returns false for non-bug messages.
type BugSpecialist func(context.Context, InboundEvent) (handled bool, err error)

type Gateway struct {
	ownerOpenID    string
	allowedChatIDs []string
	events         EventStore
	specialist     BugSpecialist
}

func New(cfg config.Config, events EventStore, specialist BugSpecialist) *Gateway {
	return &Gateway{
		ownerOpenID:    cfg.OwnerOpenID,
		allowedChatIDs: slices.Clone(cfg.AllowedChatIDs),
		events:         events,
		specialist:     specialist,
	}
}

func (g *Gateway) Run(ctx context.Context, channel ChannelAdapter, onReady func()) error {
	return channel.Listen(ctx, onReady, g.HandleInbound)
}

func (g *Gateway) HandleInbound(ctx context.Context, event InboundEvent) error {
	if !g.accepts(event) {
		return nil
	}
	if g.events == nil || g.specialist == nil {
		return errors.New("gateway requires an event store and bug_specialist")
	}

	entry := store.BotEvent{
		Channel:        event.Channel,
		IdempotencyKey: event.MessageID,
		ChatID:         event.ChatID,
		MessageID:      event.MessageID,
		SenderOpenID:   event.SenderOpenID,
		Status:         "processing",
		Payload:        event.Payload,
	}
	claimed, err := g.events.CreateBotEvent(ctx, entry)
	if err != nil {
		return fmt.Errorf("claim bot message %q: %w", event.MessageID, err)
	}
	if !claimed {
		return nil
	}

	handled, handlerErr := g.specialist(ctx, event)
	switch {
	case handlerErr != nil:
		entry.Status = "failed"
		handlerErr = fmt.Errorf("bug_specialist for message %q: %w", event.MessageID, handlerErr)
	case handled:
		entry.Status = "handled"
	default:
		entry.Status = "ignored"
	}

	// Finalize the claim even if listener shutdown canceled the handler.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := g.events.UpdateBotEvent(finishCtx, entry); err != nil {
		return errors.Join(handlerErr, fmt.Errorf("record bot message %q status: %w", event.MessageID, err))
	}
	return handlerErr
}

func (g *Gateway) accepts(event InboundEvent) bool {
	if g.ownerOpenID == "" || event.Channel == "" || event.MessageID == "" {
		return false
	}
	switch event.ChatType {
	case ChatGroup:
		return event.ChatID != "" && slices.Contains(g.allowedChatIDs, event.ChatID) &&
			slices.Contains(event.MentionOpenIDs, g.ownerOpenID)
	case ChatDirect:
		return event.SenderOpenID == g.ownerOpenID
	default:
		return false
	}
}
