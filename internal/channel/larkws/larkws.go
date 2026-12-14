package larkws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	sdkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

type Connection interface {
	Start(context.Context) error
}

type ConnectionFactory func(events *dispatcher.EventDispatcher, onReady func()) Connection

type IMClient interface {
	Reply(context.Context, *larkim.ReplyMessageReq, ...larkcore.RequestOptionFunc) (*larkim.ReplyMessageResp, error)
}

type chatClient interface {
	Get(context.Context, *larkim.GetChatReq, ...larkcore.RequestOptionFunc) (*larkim.GetChatResp, error)
}

type Adapter struct {
	connect   ConnectionFactory
	messages  IMClient
	chats     chatClient
	appSecret string
}

var _ gateway.ChannelAdapter = (*Adapter)(nil)
var _ gateway.ChatInfoLookup = (*Adapter)(nil)

func New(credentials config.Credentials) (*Adapter, error) {
	appID, appSecret := credentials.LarkAppID, credentials.LarkAppSecret
	if appID == "" || appSecret == "" {
		return nil, errors.New("Feishu app ID and secret are required for sdk_ws")
	}
	domain := lark.FeishuBaseUrl
	if credentials.TenantBrand == "lark" {
		domain = lark.LarkBaseUrl
	}
	client := lark.NewClient(appID, appSecret, lark.WithOpenBaseUrl(domain))
	adapter := NewWithClients(func(events *dispatcher.EventDispatcher, onReady func()) Connection {
		return sdkws.NewClient(appID, appSecret, sdkws.WithDomain(domain), sdkws.WithEventHandler(events), sdkws.WithOnReady(onReady))
	}, client.Im.Message)
	adapter.chats = client.Im.Chat
	adapter.appSecret = appSecret
	return adapter, nil
}

func NewWithClients(connect ConnectionFactory, messages IMClient) *Adapter {
	return &Adapter{connect: connect, messages: messages}
}

func (a *Adapter) Listen(ctx context.Context, onReady func(), handle gateway.EventHandler) error {
	events := dispatcher.NewEventDispatcher("", "").OnP2MessageReceiveV1(func(ctx context.Context, raw *larkim.P2MessageReceiveV1) error {
		event, err := decodeMessage(raw)
		if err != nil {
			return err
		}
		return handle(ctx, event)
	})
	// The SDK owns reconnect and shutdown. Each listener run needs a fresh client.
	if err := a.connect(events, onReady).Start(ctx); err != nil {
		return fmt.Errorf("Feishu WebSocket listener: %w", a.redactSDKError(err))
	}
	return nil
}

func (a *Adapter) Reply(ctx context.Context, approval *gateway.HumanApprovalToken, messageID, text string) error {
	if err := approval.AuthorizeFeishuReply(messageID); err != nil {
		return err
	}
	content, _ := json.Marshal(map[string]string{"text": text})
	req := larkim.NewReplyMessageReqBuilder().MessageId(messageID).Body(
		larkim.NewReplyMessageReqBodyBuilder().MsgType("text").Content(string(content)).Build(),
	).Build()
	result, err := a.messages.Reply(ctx, req)
	if err != nil {
		return fmt.Errorf("Feishu IM reply: %w", a.redactSDKError(err))
	}
	if result == nil {
		return errors.New("Feishu IM reply returned no result")
	}
	if !result.Success() {
		return a.redactSDKError(fmt.Errorf("Feishu IM reply failed (%d): %s", result.Code, result.Msg))
	}
	return nil
}

func (a *Adapter) GetChatInfo(ctx context.Context, chatID string) (gateway.ChatInfo, error) {
	if a.chats == nil {
		return gateway.ChatInfo{}, errors.New("Feishu chat lookup is unavailable")
	}
	req := larkim.NewGetChatReqBuilder().ChatId(chatID).Build()
	result, err := a.chats.Get(ctx, req)
	if err != nil {
		return gateway.ChatInfo{}, fmt.Errorf("Feishu IM get chat: %w", a.redactSDKError(err))
	}
	if result == nil {
		return gateway.ChatInfo{}, errors.New("Feishu IM get chat returned no result")
	}
	if !result.Success() {
		return gateway.ChatInfo{}, a.redactSDKError(fmt.Errorf("Feishu IM get chat failed (%d): %s", result.Code, result.Msg))
	}
	if result.Data == nil {
		return gateway.ChatInfo{}, errors.New("Feishu IM get chat returned no data")
	}
	return gateway.ChatInfo{ChatID: chatID, Name: larkcore.StringValue(result.Data.Name)}, nil
}

// SDK errors can contain upstream response text and reach the bridge's HTTP responses.
func (a *Adapter) redactSDKError(err error) error {
	if a.appSecret == "" {
		return err
	}
	message := err.Error()
	if strings.Contains(message, a.appSecret) {
		return errors.New(strings.ReplaceAll(message, a.appSecret, "[redacted]"))
	}
	return err
}

func decodeMessage(raw *larkim.P2MessageReceiveV1) (gateway.InboundEvent, error) {
	if raw == nil || raw.Event == nil || raw.Event.Message == nil {
		return gateway.InboundEvent{}, errors.New("Feishu message event has no message")
	}
	message := raw.Event.Message
	// Store the event body without the SDK envelope, which can contain a verification token.
	payload, err := json.Marshal(raw.Event)
	if err != nil {
		return gateway.InboundEvent{}, fmt.Errorf("encode Feishu message event: %w", err)
	}
	event := gateway.InboundEvent{
		Channel:     gateway.ChannelLarkIM,
		ChatID:      larkcore.StringValue(message.ChatId),
		ChatType:    gateway.ChatType(larkcore.StringValue(message.ChatType)),
		MessageID:   larkcore.StringValue(message.MessageId),
		MessageType: larkcore.StringValue(message.MessageType),
		Content:     larkcore.StringValue(message.Content),
		Payload:     payload,
	}
	if base := raw.EventV2Base; base != nil && base.Header != nil {
		event.EventID = base.Header.EventID
	}
	if sender := raw.Event.Sender; sender != nil && sender.SenderId != nil {
		event.SenderOpenID = larkcore.StringValue(sender.SenderId.OpenId)
	}
	for _, mention := range message.Mentions {
		if mention != nil && mention.Id != nil {
			if id := larkcore.StringValue(mention.Id.OpenId); id != "" {
				event.MentionOpenIDs = append(event.MentionOpenIDs, id)
			}
		}
	}
	if event.MessageType == "text" {
		var body struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(event.Content), &body); err != nil {
			return gateway.InboundEvent{}, fmt.Errorf("decode Feishu text message: %w", err)
		}
		event.Content = body.Text
	}
	return event, nil
}
