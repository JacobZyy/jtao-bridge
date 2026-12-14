package larkws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

type connectionFunc func(context.Context) error

func (f connectionFunc) Start(ctx context.Context) error { return f(ctx) }

type replyFunc func(context.Context, *larkim.ReplyMessageReq) (*larkim.ReplyMessageResp, error)

func (f replyFunc) Reply(ctx context.Context, req *larkim.ReplyMessageReq, _ ...larkcore.RequestOptionFunc) (*larkim.ReplyMessageResp, error) {
	return f(ctx, req)
}

type chatFunc func(context.Context, *larkim.GetChatReq) (*larkim.GetChatResp, error)

func (f chatFunc) Get(ctx context.Context, req *larkim.GetChatReq, _ ...larkcore.RequestOptionFunc) (*larkim.GetChatResp, error) {
	return f(ctx, req)
}

func TestGetChatInfo(t *testing.T) {
	const chatID = "oc_group"
	name := "Checkout QA"
	adapter := NewWithClients(nil, nil)
	adapter.chats = chatFunc(func(_ context.Context, req *larkim.GetChatReq) (*larkim.GetChatResp, error) {
		if want := larkim.NewGetChatReqBuilder().ChatId(chatID).Build(); !reflect.DeepEqual(req, want) {
			t.Fatal("SDK chat lookup did not use the requested chat ID")
		}
		return &larkim.GetChatResp{Data: &larkim.GetChatRespData{Name: &name}}, nil
	})
	got, err := adapter.GetChatInfo(t.Context(), chatID)
	if err != nil || got != (gateway.ChatInfo{ChatID: chatID, Name: name}) {
		t.Fatalf("chat info = %+v, %v", got, err)
	}
	adapter.chats = chatFunc(func(context.Context, *larkim.GetChatReq) (*larkim.GetChatResp, error) {
		return &larkim.GetChatResp{CodeError: larkcore.CodeError{Code: 99991672, Msg: "permission denied"}}, nil
	})
	if _, err := adapter.GetChatInfo(t.Context(), chatID); err == nil || !strings.Contains(err.Error(), "99991672") {
		t.Fatalf("chat lookup err = %v, want the SDK business error", err)
	}
}

func TestListenDispatchesSDKMessageAndPropagatesCancellation(t *testing.T) {
	const raw = `{
		"schema":"2.0",
		"header":{"event_type":"im.message.receive_v1","event_id":"ev_1","token":"verification-secret"},
		"event":{
			"sender":{"sender_id":{"user_id":"uid_sender","open_id":"ou_sender"}},
			"message":{"message_id":"om_message","chat_id":"oc_group","chat_type":"group","message_type":"text",
				"content":"{\"text\":\"Button is broken\"}",
				"mentions":[{"id":{"open_id":"ou_owner"}},{"id":{"user_id":"uid_only"}},null]}
		}
	}`
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adapter := NewWithClients(func(events *dispatcher.EventDispatcher, onReady func()) Connection {
		return connectionFunc(func(ctx context.Context) error {
			onReady()
			if _, err := events.Do(ctx, []byte(raw)); err != nil {
				return err
			}
			return ctx.Err()
		})
	}, nil)

	ready, received := false, 0
	err := adapter.Listen(ctx, func() { ready = true }, func(_ context.Context, event gateway.InboundEvent) error {
		received++
		if !ready || event.Channel != gateway.ChannelLarkIM || event.ChatType != gateway.ChatGroup || event.ChatID != "oc_group" ||
			event.MessageID != "om_message" || event.EventID != "ev_1" || event.SenderOpenID != "ou_sender" ||
			event.MessageType != "text" || event.Content != "Button is broken" || !slices.Equal(event.MentionOpenIDs, []string{"ou_owner"}) {
			return fmt.Errorf("unexpected normalized event: %+v", event)
		}
		if bytes.Contains(event.Payload, []byte("verification-secret")) || !bytes.Contains(event.Payload, []byte("om_message")) {
			return errors.New("persisted event payload should contain the message body without the verification token")
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || received != 1 {
		t.Fatalf("listen err=%v, events received=%d", err, received)
	}
}

func TestReplyUsesSDKAndRequiresScopedApproval(t *testing.T) {
	ctx := context.Background()
	calls := 0
	adapter := NewWithClients(nil, replyFunc(func(_ context.Context, req *larkim.ReplyMessageReq) (*larkim.ReplyMessageResp, error) {
		calls++
		want := larkim.NewReplyMessageReqBuilder().MessageId("om_message").Body(
			larkim.NewReplyMessageReqBodyBuilder().MsgType("text").Content(`{"text":"Resolved\nVerified"}`).Build(),
		).Build()
		if !reflect.DeepEqual(req, want) {
			t.Fatal("SDK reply request has an unexpected body or message ID")
		}
		return &larkim.ReplyMessageResp{}, nil
	}))
	if err := adapter.Reply(ctx, nil, "om_message", "text"); !errors.Is(err, gateway.ErrHumanApprovalRequired) {
		t.Fatalf("missing approval got %v", err)
	}
	if err := gateway.WithCLIResolution(ctx, true, gateway.ResolutionTarget{ReplyMessageID: "om_message"}, func(token *gateway.HumanApprovalToken) error {
		if err := adapter.Reply(ctx, token, "om_other", "text"); !errors.Is(err, gateway.ErrHumanApprovalRequired) {
			t.Fatalf("unapproved reply target got %v", err)
		}
		return adapter.Reply(ctx, token, "om_message", "Resolved\nVerified")
	}); err != nil || calls != 1 {
		t.Fatalf("reply err=%v, SDK calls=%d", err, calls)
	}
}

func TestReplySurfacesSDKBusinessError(t *testing.T) {
	ctx := context.Background()
	adapter := NewWithClients(nil, replyFunc(func(context.Context, *larkim.ReplyMessageReq) (*larkim.ReplyMessageResp, error) {
		return &larkim.ReplyMessageResp{CodeError: larkcore.CodeError{Code: 99991672, Msg: "permission denied"}}, nil
	}))
	err := gateway.WithCLIResolution(ctx, true, gateway.ResolutionTarget{ReplyMessageID: "om_message"}, func(token *gateway.HumanApprovalToken) error {
		return adapter.Reply(ctx, token, "om_message", "Resolved")
	})
	if err == nil || !strings.Contains(err.Error(), "99991672") {
		t.Fatalf("reply err=%v, want the SDK business error", err)
	}
}

func TestSDKErrorsRedactAppSecret(t *testing.T) {
	const secret = "fixture-app-secret"
	adapter := NewWithClients(func(*dispatcher.EventDispatcher, func()) Connection {
		return connectionFunc(func(context.Context) error {
			return errors.New("bootstrap rejected " + secret)
		})
	}, replyFunc(func(context.Context, *larkim.ReplyMessageReq) (*larkim.ReplyMessageResp, error) {
		return &larkim.ReplyMessageResp{CodeError: larkcore.CodeError{Code: 99991672, Msg: "reply rejected " + secret}}, nil
	}))
	adapter.appSecret = secret

	if err := adapter.Listen(t.Context(), nil, nil); err == nil || !strings.Contains(err.Error(), "bootstrap rejected [redacted]") {
		t.Fatal("listener error should retain its diagnostic and redact the secret")
	}
	err := gateway.WithCLIResolution(t.Context(), true, gateway.ResolutionTarget{ReplyMessageID: "om_message"}, func(token *gateway.HumanApprovalToken) error {
		return adapter.Reply(t.Context(), token, "om_message", "Resolved")
	})
	if err == nil || !strings.Contains(err.Error(), "99991672") || !strings.Contains(err.Error(), "reply rejected [redacted]") {
		t.Fatal("reply error should retain its diagnostic and redact the secret")
	}
}
