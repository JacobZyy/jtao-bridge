package gateway_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func TestInboundAllowlistAndOpenIDs(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "bridge.db"))
	var handled []string
	g := gateway.New(config.Config{OwnerOpenID: "ou_owner", AllowedChatIDs: []string{"oc_allowed"}, GroupChatMuted: new(bool)}, db,
		func(_ context.Context, event gateway.InboundEvent) (bool, error) {
			handled = append(handled, event.MessageID)
			return event.Content == "Button is broken", nil
		})
	tests := []struct {
		name         string
		chatType     gateway.ChatType
		chatID       string
		sender       string
		mentions     []string
		content      string
		missingMsgID bool
		wantStatus   string
	}{
		{name: "group bug", chatType: gateway.ChatGroup, chatID: "oc_allowed", sender: "ou_reporter", mentions: []string{"ou_other", "ou_owner"}, content: "Button is broken", wantStatus: "handled"},
		{name: "group chatter", chatType: gateway.ChatGroup, chatID: "oc_allowed", sender: "ou_reporter", mentions: []string{"ou_owner"}, content: "Hello", wantStatus: "ignored"},
		{name: "group without mention", chatType: gateway.ChatGroup, chatID: "oc_allowed", sender: "ou_owner", content: "@ou_owner"},
		{name: "group with name only", chatType: gateway.ChatGroup, chatID: "oc_allowed", sender: "ou_reporter", mentions: []string{"Owner"}},
		{name: "owner mentions bot", chatType: gateway.ChatGroup, chatID: "oc_allowed", sender: "ou_owner", mentions: []string{"ou_bot"}, content: "Button is broken", wantStatus: "handled"},
		{name: "reporter mentions bot", chatType: gateway.ChatGroup, chatID: "oc_allowed", sender: "ou_reporter", mentions: []string{"ou_bot"}, content: "Button is broken"},
		{name: "group outside allowlist", chatType: gateway.ChatGroup, chatID: "oc_other", sender: "ou_owner", mentions: []string{"ou_owner"}},
		{name: "owner binds unlisted group", chatType: gateway.ChatGroup, chatID: "oc_other", sender: "ou_owner", content: "/bind", wantStatus: "ignored"},
		{name: "owner unbinds unlisted group", chatType: gateway.ChatGroup, chatID: "oc_other", sender: "ou_owner", content: "/unbind", wantStatus: "ignored"},
		{name: "owner syncs unlisted group", chatType: gateway.ChatGroup, chatID: "oc_other", sender: "ou_owner", content: "@_user_1 /sync", wantStatus: "ignored"},
		{name: "owner checks unlisted group", chatType: gateway.ChatGroup, chatID: "oc_other", sender: "ou_owner", content: `{"text":"@_user_1 /status"}`, wantStatus: "ignored"},
		{name: "unknown command in unlisted group", chatType: gateway.ChatGroup, chatID: "oc_other", sender: "ou_owner", content: "/binding"},
		{name: "non-owner command in unlisted group", chatType: gateway.ChatGroup, chatID: "oc_other", sender: "ou_reporter", mentions: []string{"ou_owner"}, content: "/bind"},
		{name: "control command without group ID", chatType: gateway.ChatGroup, sender: "ou_owner", content: "/status"},
		{name: "owner direct chat", chatType: gateway.ChatDirect, chatID: "oc_direct", sender: "ou_owner", content: "Button is broken", wantStatus: "handled"},
		{name: "other direct chat", chatType: gateway.ChatDirect, chatID: "oc_allowed", sender: "ou_reporter", mentions: []string{"ou_owner"}},
		{name: "unknown chat type", chatType: "unknown", chatID: "oc_allowed", sender: "ou_owner", mentions: []string{"ou_owner"}},
		{name: "missing message ID", chatType: gateway.ChatDirect, chatID: "oc_direct", sender: "ou_owner", missingMsgID: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			event := gateway.InboundEvent{
				Channel: gateway.ChannelLarkIM, EventID: "delivery-id", MessageID: tt.name,
				ChatType: tt.chatType, ChatID: tt.chatID, SenderOpenID: tt.sender, MentionOpenIDs: tt.mentions,
				Content: tt.content,
			}
			if tt.missingMsgID {
				event.MessageID = ""
			}
			previousCalls := len(handled)
			if err := g.HandleInbound(ctx, event); err != nil {
				t.Fatal(err)
			}
			entry, err := db.GetBotEvent(ctx, event.Channel, event.MessageID)
			if tt.wantStatus == "" {
				if len(handled) != previousCalls || !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("discarded event reached the handler or store: calls=%v, row error=%v", handled, err)
				}
				return
			}
			if len(handled) != previousCalls+1 || err != nil || entry.Status != tt.wantStatus {
				t.Fatalf("calls=%v, row status=%q err=%v; want status %q", handled, entry.Status, err, tt.wantStatus)
			}
		})
	}
}

func TestMutedGroupOnlyAcceptsOwnerCommands(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "bridge.db"))
	cfg := config.Config{OwnerOpenID: "ou_owner", AllowedChatIDs: []string{"oc_team"}}
	g := gateway.New(cfg, db, func(context.Context, gateway.InboundEvent) (bool, error) { return true, nil })
	for _, tc := range []struct {
		text, sender string
		want         bool
	}{
		{"/bug page crashes", "ou_owner", false},
		{"Button is broken", "ou_reporter", false},
		{"/bind", "ou_reporter", false},
		{"/bind 42", "ou_owner", true},
		{"/unbind", "ou_owner", true},
		{"/sync", "ou_owner", true},
		{"@_user_1 /status", "ou_owner", true},
	} {
		event := gateway.InboundEvent{
			Channel: gateway.ChannelLarkIM, ChatType: gateway.ChatGroup, ChatID: "oc_team",
			MessageID: tc.text, Content: tc.text, SenderOpenID: tc.sender, MentionOpenIDs: []string{"ou_owner"},
		}
		if err := g.HandleInbound(t.Context(), event); err != nil {
			t.Fatal(err)
		}
		entry, err := db.GetBotEvent(t.Context(), event.Channel, event.MessageID)
		if tc.want && (err != nil || entry.Status != "handled") || !tc.want && !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("message %q = %+v, %v", tc.text, entry, err)
		}
	}
}

func TestParseControlCommand(t *testing.T) {
	for _, tc := range []struct {
		content, messageType string
		cmd, args            string
	}{
		{content: " @_user_1 @_user_2： /bind\thttps://project.feishu.cn/demo/story/detail/42 ", cmd: "bind", args: "https://project.feishu.cn/demo/story/detail/42"},
		{content: `{"text":"@_user_1 /sync project name"}`, messageType: "text", cmd: "sync", args: "project name"},
		{content: "@_user_1\u3000/status", cmd: "status"},
		{content: "/status\n current group", cmd: "status", args: "current group"},
		{content: "/unbind", cmd: "unbind"},
		{content: "please /bind"},
		{content: "/status-update"},
		{content: "/bind", messageType: "post"},
		{content: "@_user_1"},
	} {
		t.Run(tc.content, func(t *testing.T) {
			cmd, args, ok := gateway.ParseControlCommand(gateway.InboundEvent{Content: tc.content, MessageType: tc.messageType})
			if cmd != tc.cmd || args != tc.args || ok != (tc.cmd != "") {
				t.Fatalf("got (%q, %q, %t), want (%q, %q, %t)", cmd, args, ok, tc.cmd, tc.args, tc.cmd != "")
			}
		})
	}
}

func TestDedupUsesMessageIDAcrossConcurrentDeliveriesAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.db")
	db := openStore(t, path)
	cfg := config.Config{OwnerOpenID: "ou_owner"}
	var handled atomic.Int32
	specialist := func(context.Context, gateway.InboundEvent) (bool, error) {
		handled.Add(1)
		return true, nil
	}
	g := gateway.New(cfg, db, specialist)
	var workers sync.WaitGroup
	workers.Add(16)
	for i := range 16 {
		go func() {
			defer workers.Done()
			if err := g.HandleInbound(ctx, directEvent(fmt.Sprintf("delivery-%d", i))); err != nil {
				t.Errorf("handle inbound: %v", err)
			}
		}()
	}
	workers.Wait()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	newDB := openStore(t, path)
	if err := gateway.New(cfg, newDB, specialist).HandleInbound(ctx, directEvent("after-reconnect")); err != nil {
		t.Fatal(err)
	}
	entries, err := newDB.ListBotEvents(ctx)
	if err != nil || handled.Load() != 1 || len(entries) != 1 || entries[0].IdempotencyKey != "om_message" || entries[0].Status != "handled" {
		t.Fatalf("handled %d times, entries=%v, err=%v", handled.Load(), entries, err)
	}
}

func TestCanceledHandlerKeepsClaimAndRecordsFailure(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "bridge.db"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	g := gateway.New(config.Config{OwnerOpenID: "ou_owner"}, db, func(context.Context, gateway.InboundEvent) (bool, error) {
		calls++
		cancel()
		return false, context.Canceled
	})
	if err := g.HandleInbound(ctx, directEvent("first")); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context cancellation", err)
	}
	if err := g.HandleInbound(context.Background(), directEvent("redelivery")); err != nil {
		t.Fatal(err)
	}
	row, err := db.GetBotEvent(context.Background(), gateway.ChannelLarkIM, "om_message")
	if err != nil || row.Status != "failed" || calls != 1 {
		t.Fatalf("calls=%d, status=%q, err=%v", calls, row.Status, err)
	}
}

func TestIngressFailsClosedWithoutIdentityOrWorkingStore(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "bridge.db"))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	specialist := func(context.Context, gateway.InboundEvent) (bool, error) {
		t.Fatal("handler ran without identity or a claim")
		return false, nil
	}
	ctx := context.Background()
	if err := gateway.New(config.Config{}, db, specialist).HandleInbound(ctx, directEvent("first")); err != nil {
		t.Fatalf("unconfigured identity should discard the message: %v", err)
	}
	if err := gateway.New(config.Config{OwnerOpenID: "ou_owner"}, db, specialist).HandleInbound(ctx, directEvent("second")); err == nil {
		t.Fatal("expected the claim error")
	}
}

func openStore(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func directEvent(eventID string) gateway.InboundEvent {
	return gateway.InboundEvent{
		Channel: gateway.ChannelLarkIM, MessageID: "om_message", EventID: eventID, ChatID: "oc_direct",
		ChatType: gateway.ChatDirect, SenderOpenID: "ou_owner",
	}
}
