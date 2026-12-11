package larkreg

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/larksuite/oapi-sdk-go/v3/scene/registration"
)

func TestRegisterUsesBugBotPreset(t *testing.T) {
	const defaultName = "{user}的 Bug 专员"
	const defaultDesc = "jtao-bridge 专用飞书 Bug 受理与治理机器人（仅响应白名单群 @我）"
	for _, tc := range []struct {
		name   string
		preset registration.AppPreset
		want   registration.AppPreset
	}{
		{name: "defaults", want: registration.AppPreset{Name: defaultName, Desc: defaultDesc}},
		{name: "custom name", preset: registration.AppPreset{Name: "QA Bot"}, want: registration.AppPreset{Name: "QA Bot", Desc: defaultDesc}},
		{name: "custom description", preset: registration.AppPreset{Desc: "QA intake"}, want: registration.AppPreset{Name: defaultName, Desc: "QA intake"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			result := &registration.RegisterAppResult{
				ClientID:     "cli_bug",
				ClientSecret: "fixture-secret",
				UserInfo:     &registration.UserInfo{OpenID: "ou_owner", TenantBrand: "feishu"},
			}
			var qr *registration.QRCodeInfo
			var status *registration.StatusChangeInfo
			got, err := Register(ctx, Options{
				AppPreset:      tc.preset,
				OnQRCode:       func(info *registration.QRCodeInfo) { qr = info },
				OnStatusChange: func(info *registration.StatusChangeInfo) { status = info },
			}, func(receivedCtx context.Context, opts *registration.Options) (*registration.RegisterAppResult, error) {
				if receivedCtx != ctx || opts.Source != "jtao-bridge" || !reflect.DeepEqual(opts.AppPreset, &tc.want) {
					t.Fatalf("unexpected registration source or app preset: %q, %+v", opts.Source, opts.AppPreset)
				}
				preset := false
				wantAddons := &registration.AppAddons{
					Preset: &preset,
					Scopes: registration.AppAddonsScopes{Tenant: []string{
						"im:message:readonly",
						"im:message.group_at_msg:readonly",
						"im:message.p2p_msg:readonly",
						"im:message:send_as_bot",
						"im:chat:readonly",
					}},
					Events: registration.AppAddonsEvents{
						Items: registration.AppAddonsEventItems{Tenant: []string{"im.message.receive_v1"}},
					},
				}
				if !reflect.DeepEqual(opts.Addons, wantAddons) {
					t.Fatalf("unexpected Bug Bot addons: %+v", opts.Addons)
				}
				opts.OnQRCode(&registration.QRCodeInfo{URL: "https://accounts.example/qr", ExpireIn: 60})
				opts.OnStatusChange(&registration.StatusChangeInfo{Status: registration.StatusPolling})
				return result, nil
			})
			if err != nil || got != result {
				t.Fatalf("registration result was not forwarded: %v", err)
			}
			if qr == nil || qr.URL != "https://accounts.example/qr" || qr.ExpireIn != 60 ||
				status == nil || status.Status != registration.StatusPolling {
				t.Fatalf("registration callbacks received QR %+v, status %+v", qr, status)
			}
		})
	}
}

func TestRegisterPropagatesRunnerError(t *testing.T) {
	_, err := Register(t.Context(), Options{}, func(context.Context, *registration.Options) (*registration.RegisterAppResult, error) {
		return nil, context.Canceled
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Register() error = %v, want context.Canceled", err)
	}
}

func TestRegisterDefaultsToSDK(t *testing.T) {
	// The SDK validates the QR callback before making a request.
	if _, err := Register(t.Context(), Options{}, nil); err == nil || !strings.Contains(err.Error(), "OnQRCode is required") {
		t.Fatalf("Register() error = %v, want SDK QR callback validation", err)
	}
}
