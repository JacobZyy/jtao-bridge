package larkreg

import (
	"context"

	"github.com/larksuite/oapi-sdk-go/v3/scene/registration"
)

type Runner func(context.Context, *registration.Options) (*registration.RegisterAppResult, error)

type Options struct {
	AppPreset      registration.AppPreset
	Domain         string
	OnQRCode       func(*registration.QRCodeInfo)
	OnStatusChange func(*registration.StatusChangeInfo)
}

// Register runs QR registration with the Bug Bot preset. A nil runner uses the SDK.
func Register(ctx context.Context, options Options, runner Runner) (*registration.RegisterAppResult, error) {
	if runner == nil {
		runner = registration.RegisterApp
	}
	if options.AppPreset.Name == "" {
		options.AppPreset.Name = "{user}的 Bug 专员"
	}
	if options.AppPreset.Desc == "" {
		options.AppPreset.Desc = "jtao-bridge 专用飞书 Bug 受理与治理机器人（仅响应白名单群 @我）"
	}

	preset := false
	return runner(ctx, &registration.Options{
		Source:     "jtao-bridge",
		Domain:     options.Domain,
		CreateOnly: true,
		AppPreset:  &options.AppPreset,
		Addons: &registration.AppAddons{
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
		},
		OnQRCode:       options.OnQRCode,
		OnStatusChange: options.OnStatusChange,
	})
}
