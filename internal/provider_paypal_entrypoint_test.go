package internal

import (
	"context"
	"testing"

	paymentsv1 "github.com/GoCodeAlone/workflow-plugin-payments/proto/payments/v1"
	"google.golang.org/protobuf/types/known/anypb"
)

// Exercise the actual legacy and typed SDK module paths; Init only registers
// the provider and does not contact PayPal.
func TestPayPalSDKModuleEndpointPolicy(t *testing.T) {
	plugin := &paymentsPlugin{}
	legacy, err := plugin.CreateModule("payments.provider", "paypal-legacy-transport-refused", map[string]any{
		"provider": "paypal", "client_id": "fixture-id", "client_secret": paypalFixtureMarker,
		"_baseURL": "https://outside.invalid/" + paypalFixtureMarker,
	})
	if err != nil {
		t.Fatal("legacy module construction refused before Init")
	}
	t.Cleanup(func() { _ = legacy.Stop(context.Background()) })
	if err := legacy.Init(); err == nil {
		t.Error("legacy module registered an unapproved endpoint")
	}
	if _, ok := GetProvider("paypal-legacy-transport-refused"); ok {
		t.Error("unapproved legacy provider was registered")
	}

	legacyOK, err := plugin.CreateModule("payments.provider", "paypal-legacy-transport-valid", map[string]any{
		"provider": "paypal", "client_id": "fixture-id", "client_secret": paypalFixtureMarker,
		"environment": "sandbox", "webhook_id": "fixture-webhook",
	})
	if err != nil {
		t.Fatal("valid legacy module construction refused")
	}
	t.Cleanup(func() { _ = legacyOK.Stop(context.Background()) })
	if err := legacyOK.Init(); err != nil {
		t.Fatal("valid legacy provider refused")
	}
	legacyProvider, _ := GetProvider("paypal-legacy-transport-valid")
	p, ok := legacyProvider.(*paypalProvider)
	if !ok || p.baseURL != "https://api-m.sandbox.paypal.com" || p.webhookID != "fixture-webhook" {
		t.Fatal("legacy configuration did not reach exact sandbox provider")
	}

	for _, tc := range []struct {
		environment, want string
	}{
		{"sandbox", "https://api-m.sandbox.paypal.com"},
		{"production", "https://api-m.paypal.com"},
		{"live", "https://api-m.paypal.com"},
		{"unsupported", ""},
	} {
		t.Run(tc.environment, func(t *testing.T) {
			name := "paypal-typed-transport-" + tc.environment
			cfg, err := anypb.New(&paymentsv1.ProviderConfig{
				Provider: "paypal", ClientId: "fixture-id", ClientSecret: paypalFixtureMarker,
				Environment: tc.environment, WebhookId: "fixture-webhook",
			})
			if err != nil {
				t.Fatal("typed fixture configuration failed")
			}
			mod, err := plugin.CreateTypedModule("payments.provider", name, cfg)
			if err != nil {
				t.Fatal("typed module construction refused before Init")
			}
			t.Cleanup(func() { _ = mod.Stop(context.Background()) })
			err = mod.Init()
			provider, registered := GetProvider(name)
			if tc.want == "" {
				if err == nil || registered {
					t.Fatal("typed unsupported environment acquired a provider")
				}
				return
			}
			p, ok := provider.(*paypalProvider)
			if err != nil || !registered || !ok || p.baseURL != tc.want || p.webhookID != "fixture-webhook" {
				t.Fatal("typed configuration did not reach exact approved provider")
			}
		})
	}
}
