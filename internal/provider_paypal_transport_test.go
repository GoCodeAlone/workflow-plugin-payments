package internal

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-payments/payments"
)

const paypalFixtureMarker = "INVENTED_PAYPAL_CREDENTIAL_MARKER"

func TestPayPalProductionEndpointPolicy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		environment any
		omit        bool
		want        string
	}{
		{"default", nil, true, "https://api-m.sandbox.paypal.com"},
		{"empty", "", false, "https://api-m.sandbox.paypal.com"},
		{"sandbox", "sandbox", false, "https://api-m.sandbox.paypal.com"},
		{"production", "production", false, "https://api-m.paypal.com"},
		{"live", "live", false, "https://api-m.paypal.com"},
		{"unknown", paypalFixtureMarker, false, ""},
		{"wrong_type", 1, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]any{"clientId": "fixture-id", "clientSecret": paypalFixtureMarker, "webhookId": "fixture-webhook"}
			if !tc.omit {
				config["environment"] = tc.environment
			}
			p, err := newPayPalProvider(config)
			if tc.want == "" {
				if err == nil || p != nil {
					t.Fatal("unknown PayPal environment was accepted")
				}
				if strings.Contains(err.Error(), paypalFixtureMarker) {
					t.Fatal("configuration error disclosed fixture credential")
				}
				return
			}
			if err != nil || p == nil || p.baseURL != tc.want || p.clientID != "fixture-id" ||
				p.clientSecret != paypalFixtureMarker || p.webhookID != "fixture-webhook" {
				t.Fatal("supported PayPal configuration changed")
			}
			transport, ok := p.httpClient.Transport.(*http.Transport)
			if !ok || transport.Proxy != nil || transport.TLSClientConfig == nil ||
				transport.TLSClientConfig.InsecureSkipVerify || transport.TLSClientConfig.MinVersion < tls.VersionTLS12 {
				t.Error("production transport does not require direct authenticated TLS")
			}
			if p.httpClient.CheckRedirect == nil || p.httpClient.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
				t.Error("production redirect policy is not closed")
			}
		})
	}
}

func TestPayPalUnapprovedEndpointNeverReceivesCredentials(t *testing.T) {
	var calls atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") == "" {
			t.Error("unexpected empty credentials at synthetic sink")
		}
		_, _ = io.WriteString(w, `{"access_token":"synthetic","expires_in":3600}`)
	}))
	defer sink.Close()
	ctx := context.Background()
	// This is an actual local HTTP sink, never a live provider.
	p, err := newPayPalProvider(map[string]any{
		"client_id": "fixture-id", "client_secret": paypalFixtureMarker, "_baseURL": sink.URL,
	})
	if err == nil {
		_, _ = p.getAccessToken(ctx)
		t.Error("legacy config was allowed to select an unapproved endpoint")
	}
	if err != nil && strings.Contains(err.Error(), paypalFixtureMarker) {
		t.Error("configuration refusal disclosed credential")
	}
	for _, value := range []any{"", nil, "https://outside.invalid/" + paypalFixtureMarker} {
		if p, err := newPayPalProvider(map[string]any{
			"client_id": "fixture-id", "client_secret": paypalFixtureMarker, "_baseURL": value,
		}); err == nil || p != nil {
			t.Error("custom endpoint key was not refused")
		}
	}
	// Defensive request-boundary check: even internal field drift must not
	// attach credentials to a different origin. No live endpoint is invoked.
	p, err = newPayPalProvider(map[string]any{"client_id": "fixture-id", "client_secret": paypalFixtureMarker})
	if err != nil {
		t.Fatal("valid sandbox configuration refused")
	}
	p.baseURL = sink.URL
	if _, err := p.getAccessToken(ctx); err == nil {
		t.Error("token request accepted unapproved origin")
	}
	p.accessToken = paypalFixtureMarker
	p.tokenExpiry = time.Now().Add(time.Hour)
	if _, err := p.CreateCharge(ctx, payments.ChargeParams{Amount: 100, Currency: "USD"}); err == nil {
		t.Error("authenticated request accepted unapproved origin")
	}
	if calls.Load() != 0 {
		t.Error("synthetic unapproved endpoint received a request")
	}
}

func TestPayPalCredentialFlowOverTLS(t *testing.T) {
	var tokenCalls, apiCalls atomic.Int32
	p, _ := newTestPayPalProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			t.Error("synthetic credential request was not TLS")
		}
		switch r.URL.Path {
		case "/v1/oauth2/token":
			tokenCalls.Add(1)
			id, secret, ok := r.BasicAuth()
			if !ok || id != "test_client_id" || secret != "test_secret" ||
				r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
				r.ParseForm() != nil || r.Form.Get("grant_type") != "client_credentials" {
				t.Error("OAuth credential request changed")
			}
			_, _ = io.WriteString(w, `{"access_token":"test_access_token","expires_in":3600}`)
		case "/v2/checkout/orders":
			apiCalls.Add(1)
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer test_access_token" {
				t.Error("authenticated API request changed")
			}
			_, _ = io.WriteString(w, `{"id":"fixture-order","status":"CREATED"}`)
		case "/v1/billing/subscriptions/fixture-sub/cancel":
			apiCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer test_access_token" {
				t.Error("cancellation bearer credential changed")
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	charge, err := p.CreateCharge(ctx, payments.ChargeParams{Amount: 100, Currency: "USD"})
	if err != nil || charge == nil || charge.ID != "fixture-order" || charge.Status != "CREATED" {
		t.Fatal("valid authenticated operation refused")
	}
	sub, err := p.CancelSubscription(ctx, "fixture-sub", false)
	if err != nil || sub == nil || sub.Status != "CANCELLED" {
		t.Fatal("valid 204 response refused")
	}
	if tokenCalls.Load() != 1 || apiCalls.Load() != 2 {
		t.Fatal("credential cache or request count changed")
	}
}

func TestPayPalTokenResponseRefusals(t *testing.T) {
	for _, name := range []string{"external_redirect", "same_origin_redirect", "http_failure", "provider_error", "oversize_chunked"} {
		t.Run(name, func(t *testing.T) {
			var redirects atomic.Int32
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				redirects.Add(1)
				_, _ = io.WriteString(w, `{"access_token":"synthetic","expires_in":3600}`)
			}))
			defer sink.Close()
			p, _ := newTestPayPalProvider(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/unexpected" {
					redirects.Add(1)
					_, _ = io.WriteString(w, `{"access_token":"synthetic","expires_in":3600}`)
					return
				}
				switch name {
				case "external_redirect":
					http.Redirect(w, r, sink.URL, http.StatusTemporaryRedirect)
				case "same_origin_redirect":
					http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
				case "http_failure":
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, `{"access_token":"synthetic","expires_in":3600}`)
				case "provider_error":
					_, _ = fmt.Fprintf(w, `{"error":"%s"}`, paypalFixtureMarker)
				case "oversize_chunked":
					w.(http.Flusher).Flush()
					_, _ = fmt.Fprintf(w, `{"access_token":"synthetic","expires_in":3600,"padding":"%s"}`, strings.Repeat("x", 64<<10))
				}
			})
			token, err := p.getAccessToken(context.Background())
			if err == nil || token != "" || p.accessToken != "" {
				t.Error("unsafe token response was accepted or cached")
			}
			if err != nil && strings.Contains(err.Error(), paypalFixtureMarker) {
				t.Error("token failure disclosed provider response")
			}
			if redirects.Load() != 0 {
				t.Error("token redirect was followed")
			}
		})
	}
}

func TestPayPalAPIResponseRefusals(t *testing.T) {
	for _, name := range []string{"external_redirect", "same_origin_redirect", "http_failure", "oversize_chunked"} {
		t.Run(name, func(t *testing.T) {
			var redirects atomic.Int32
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				redirects.Add(1)
				_, _ = io.WriteString(w, `{"id":"unexpected","status":"CREATED"}`)
			}))
			defer sink.Close()
			p, _ := newTestPayPalProvider(t, paypalTokenHandler(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/unexpected" {
					redirects.Add(1)
					_, _ = io.WriteString(w, `{"id":"unexpected","status":"CREATED"}`)
					return
				}
				switch name {
				case "external_redirect":
					http.Redirect(w, r, sink.URL, http.StatusTemporaryRedirect)
				case "same_origin_redirect":
					http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
				case "http_failure":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprintf(w, `{"message":"%s"}`, paypalFixtureMarker)
				case "oversize_chunked":
					w.(http.Flusher).Flush()
					_, _ = fmt.Fprintf(w, `{"id":"unexpected","status":"CREATED","padding":"%s"}`, strings.Repeat("x", 4<<20))
				}
			}))
			charge, err := p.CreateCharge(context.Background(), payments.ChargeParams{Amount: 100, Currency: "USD"})
			if err == nil || charge != nil {
				t.Error("unsafe API response was accepted")
			}
			if err != nil && strings.Contains(err.Error(), paypalFixtureMarker) {
				t.Error("API failure disclosed provider response")
			}
			if redirects.Load() != 0 {
				t.Error("API redirect was followed")
			}
		})
	}
}

func TestPayPalTransportFailureDoesNotDiscloseRequestPath(t *testing.T) {
	p, srv := newTestPayPalProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("closed listener unexpectedly received request")
		http.NotFound(w, r)
	})
	p.accessToken = paypalFixtureMarker
	p.tokenExpiry = time.Now().Add(time.Hour)
	srv.Close()
	charge, err := p.CaptureCharge(context.Background(), paypalFixtureMarker, 0)
	if err == nil || charge != nil {
		t.Fatal("closed transport did not refuse request")
	}
	if strings.Contains(err.Error(), paypalFixtureMarker) {
		t.Fatal("transport error disclosed request path or token")
	}
}
