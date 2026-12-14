package gateway_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

func TestResolutionApprovalRequiresTheHumanEntryPoint(t *testing.T) {
	for _, request := range []struct{ method, path string }{
		{http.MethodGet, "/api/bugs/resolve"},
		{http.MethodPost, "/api/bugs/triage"},
		{http.MethodPost, "/api/bugs/move"},
	} {
		req, err := http.NewRequest(request.method, request.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		requireDenied(t, gateway.WithHTTPResolution(req, gateway.ResolutionTarget{}, func(*gateway.HumanApprovalToken) error {
			t.Fatal("authorization callback ran for an unrelated HTTP request")
			return nil
		}))
	}
	requireDenied(t, gateway.WithCLIResolution(context.Background(), false, gateway.ResolutionTarget{}, func(*gateway.HumanApprovalToken) error {
		t.Fatal("authorization callback ran without --yes")
		return nil
	}))
}

func TestResolutionApprovalScopesWritesAndPreventsReplay(t *testing.T) {
	request, err := http.NewRequest(http.MethodPost, "/api/bugs/resolve", nil)
	if err != nil {
		t.Fatal(err)
	}
	target := gateway.ResolutionTarget{MeegleProjectKey: "proj", MeegleWorkItemID: "42", ReplyMessageID: "om_message"}
	var captured *gateway.HumanApprovalToken
	err = gateway.WithHTTPResolution(request, target, func(token *gateway.HumanApprovalToken) error {
		captured = token
		requireDenied(t, token.AuthorizeMeegleTransition("different-project", "42"))
		requireDenied(t, token.AuthorizeMeegleUpdate("proj", "43"))
		requireDenied(t, token.AuthorizeFeishuReply("om_other"))
		copied := *token
		if err := token.AuthorizeMeegleTransition("proj", "42"); err != nil {
			t.Fatal(err)
		}
		requireDenied(t, copied.AuthorizeMeegleTransition("proj", "42"))
		if err := token.AuthorizeMeegleUpdate("proj", "42"); err != nil {
			t.Fatal(err)
		}
		requireDenied(t, copied.AuthorizeMeegleUpdate("proj", "42"))
		if err := token.AuthorizeFeishuReply("om_message"); err != nil {
			t.Fatal(err)
		}
		requireDenied(t, copied.AuthorizeFeishuReply("om_message"))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	requireDenied(t, captured.AuthorizeFeishuReply("om_message"))
}

func TestResolutionApprovalExpiresWithUnusedWrites(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var captured *gateway.HumanApprovalToken
	target := gateway.ResolutionTarget{MeegleProjectKey: "proj", MeegleWorkItemID: "42"}
	if err := gateway.WithCLIResolution(ctx, true, target, func(token *gateway.HumanApprovalToken) error {
		captured = token
		requireDenied(t, token.AuthorizeFeishuReply("om_message"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requireDenied(t, captured.AuthorizeMeegleUpdate("proj", "42"))

	if err := gateway.WithCLIResolution(ctx, true, target, func(token *gateway.HumanApprovalToken) error {
		cancel()
		requireDenied(t, token.AuthorizeMeegleUpdate("proj", "42"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOwnerCommandReplyIsScopedToOneMessage(t *testing.T) {
	for _, tc := range []struct{ sender, owner, message string }{
		{"ou_other", "ou_owner", "om_command"},
		{"", "", "om_command"},
		{"ou_owner", "ou_owner", ""},
	} {
		requireDenied(t, gateway.WithOwnerCommandReply(tc.sender, tc.owner, tc.message, func(*gateway.HumanApprovalToken) error {
			t.Fatal("callback ran for an unauthorized command reply")
			return nil
		}))
	}
	var captured *gateway.HumanApprovalToken
	failure := errors.New("reply transport error")
	err := gateway.WithOwnerCommandReply("ou_owner", "ou_owner", "om_command", func(token *gateway.HumanApprovalToken) error {
		captured = token
		requireDenied(t, token.AuthorizeMeegleTransition("project", "42"))
		requireDenied(t, token.AuthorizeMeegleUpdate("project", "42"))
		requireDenied(t, token.AuthorizeResolution(gateway.ResolutionTarget{BugID: "bug", ReplyMessageID: "om_command"}))
		requireDenied(t, token.AuthorizeFeishuReply("om_other"))
		if err := token.AuthorizeFeishuReply("om_command"); err != nil {
			t.Fatal(err)
		}
		requireDenied(t, token.AuthorizeFeishuReply("om_command"))
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("callback error = %v, want %v", err, failure)
	}
	requireDenied(t, captured.AuthorizeFeishuReply("om_command"))
}

func requireDenied(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, gateway.ErrHumanApprovalRequired) {
		t.Fatalf("got %v, want human approval denial", err)
	}
}
