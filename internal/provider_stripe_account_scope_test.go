package internal

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-payments/payments"
	stripe "github.com/stripe/stripe-go/v85"
)

const stripeScopeSentinel = "synthetic-global-key"

// The old implementation is deliberately kept on a local trap backend in
// the test-first projection. No test can send even a synthetic key to Stripe.
func stripeScopeGlobalTrap(t *testing.T, backend stripe.Backend) {
	t.Helper()
	oldBackend, oldKey := stripe.GetBackend(stripe.APIBackend), stripe.Key
	stripe.SetBackend(stripe.APIBackend, backend)
	stripe.Key = stripeScopeSentinel
	t.Cleanup(func() {
		stripe.SetBackend(stripe.APIBackend, oldBackend)
		stripe.Key = oldKey
	})
}

func stripeScopeBackend(server *httptest.Server, retries int64) stripe.Backend {
	return stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(server.URL),
		HTTPClient:        server.Client(),
		MaxNetworkRetries: stripe.Int64(retries),
		LeveledLogger:     &stripe.LeveledLogger{Level: stripe.LevelNull},
	})
}

func stripeScopeProvider(t *testing.T, key string, backend stripe.Backend) *stripeProvider {
	t.Helper()
	p, err := newStripeProvider(map[string]any{"secretKey": key})
	if err != nil {
		t.Fatal(err)
	}
	p.backends.API = backend
	return p
}

// This is a deterministic wrong-account witness, not a probabilistic race:
// A's customer list is held in the HTTP server while B completes a charge.
// A's subsequent create must still use A's credential.
func TestStripeProviderAccountInterleaving(t *testing.T) {
	const keyA, keyB = "synthetic-account-a", "synthetic-account-b"
	entered, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var aCreates atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/customers":
			if r.Header.Get("Authorization") != "Bearer "+keyA {
				t.Error("customer lookup used wrong account")
			}
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
			writeJSON(w, stripeListResponse([]any{}))
		case r.Method == "POST" && r.URL.Path == "/v1/payment_intents":
			if r.Header.Get("Authorization") != "Bearer "+keyB {
				t.Error("interleaved charge used wrong account")
			}
			writeJSON(w, stripePaymentIntentResponse("pi_scope_b", "succeeded", 100))
		case r.Method == "POST" && r.URL.Path == "/v1/customers":
			aCreates.Add(1)
			if r.Header.Get("Authorization") != "Bearer "+keyA {
				t.Error("customer create crossed account boundary")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				writeJSON(w, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "synthetic account mismatch"}})
				return
			}
			writeJSON(w, stripeCustomerResponse("cus_scope_a", "a@example.invalid"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	stripeScopeGlobalTrap(t, stripeScopeBackend(server, 0))
	a := stripeScopeProvider(t, keyA, stripeScopeBackend(server, 0))
	b := stripeScopeProvider(t, keyB, stripeScopeBackend(server, 0))
	result := make(chan error, 1)
	go func() {
		c, err := a.EnsureCustomer(ctx, payments.CustomerParams{Email: "a@example.invalid"})
		if err == nil && (c == nil || c.ID != "cus_scope_a") {
			err = fmt.Errorf("wrong customer result")
		}
		result <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("customer list did not reach loopback server")
	}
	charge, err := b.CreateCharge(ctx, payments.ChargeParams{Amount: 100})
	close(release)
	if err != nil || charge == nil || charge.ID != "pi_scope_b" {
		t.Errorf("interleaved charge failed: %v", err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Errorf("customer operation failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("customer operation did not finish")
	}
	if aCreates.Load() != 1 || stripe.Key != stripeScopeSentinel {
		t.Error("customer create count or global key custody changed")
	}
}

type stripeScopeOperation struct {
	name  string
	calls int64
	run   func(context.Context, *stripeProvider) error
}

func stripeScopeOperations() []stripeScopeOperation {
	return []stripeScopeOperation{
		{"charge", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.CreateCharge(c, payments.ChargeParams{Amount: 100})
			return e
		}},
		{"stablecoin", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.CreateStablecoinDepositIntent(c, payments.StablecoinDepositIntentParams{Amount: 100, Networks: []string{"base"}})
			return e
		}},
		{"capture", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.CaptureCharge(c, "pi_scope", 100)
			return e
		}},
		{"refund", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.RefundCharge(c, payments.RefundParams{ChargeID: "pi_scope"})
			return e
		}},
		{"customer", 2, func(c context.Context, p *stripeProvider) error {
			_, e := p.EnsureCustomer(c, payments.CustomerParams{Email: "fixture@example.invalid"})
			return e
		}},
		{"subscribe", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.CreateSubscription(c, payments.SubscriptionParams{CustomerID: "cus_scope", PriceID: "price_scope"})
			return e
		}},
		{"cancel-at-period-end", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.CancelSubscription(c, "sub_scope", true)
			return e
		}},
		{"cancel-now", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.CancelSubscription(c, "sub_scope", false)
			return e
		}},
		{"subscription-update", 2, func(c context.Context, p *stripeProvider) error {
			_, e := p.UpdateSubscription(c, "sub_scope", payments.SubscriptionUpdateParams{PriceID: "price_updated"})
			return e
		}},
		{"checkout", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.CreateCheckoutSession(c, payments.CheckoutParams{PriceID: "price_scope", SuccessURL: "https://scope.invalid/ok", CancelURL: "https://scope.invalid/no"})
			return e
		}},
		{"portal", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.CreatePortalSession(c, "cus_scope", "https://scope.invalid")
			return e
		}},
		{"transfer", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.CreateTransfer(c, payments.TransferParams{Amount: 100, Currency: "usd", DestinationAccountID: "acct_scope"})
			return e
		}},
		{"payout", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.CreatePayout(c, payments.PayoutParams{Amount: 100, Currency: "usd"})
			return e
		}},
		{"invoices-two-pages", 2, func(c context.Context, p *stripeProvider) error {
			_, e := p.ListInvoices(c, payments.InvoiceListParams{CustomerID: "cus_scope"})
			return e
		}},
		{"payment-method-attach", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.AttachPaymentMethod(c, "cus_scope", "pm_scope")
			return e
		}},
		{"payment-method-list", 1, func(c context.Context, p *stripeProvider) error {
			_, e := p.ListPaymentMethods(c, "cus_scope", "card")
			return e
		}},
		{"webhook-update", 2, func(c context.Context, p *stripeProvider) error {
			_, e := p.WebhookEndpointEnsure(c, payments.WebhookEndpointEnsureParams{URL: "https://scope.invalid/hook", Events: []string{"new.event"}})
			return e
		}},
		{"webhook-replace", 3, func(c context.Context, p *stripeProvider) error {
			_, e := p.WebhookEndpointEnsure(c, payments.WebhookEndpointEnsureParams{URL: "https://scope.invalid/hook", Events: []string{"new.event"}, Mode: "replace"})
			return e
		}},
	}
}

func stripeScopeResponse(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" && r.URL.Path == "/v1/payment_intents" {
		_ = r.ParseForm()
		response := stripePaymentIntentResponse("pi_scope", "succeeded", 100)
		if r.Form.Get("payment_method_types[0]") == "crypto" {
			response["next_action"] = map[string]any{"type": "crypto_display_details", "crypto_display_details": map[string]any{"deposit_addresses": map[string]any{"base": map[string]any{"address": "fixture-address", "supported_tokens": []map[string]any{{"token_currency": "usdc", "token_contract_address": "fixture-token"}}}}}}
		}
		writeJSON(w, response)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /v1/payment_intents/pi_scope/capture":
		writeJSON(w, stripePaymentIntentResponse("pi_scope", "succeeded", 100))
	case "POST /v1/refunds":
		writeJSON(w, map[string]any{"id": "re_scope", "object": "refund", "status": "succeeded", "amount": 100})
	case "GET /v1/customers":
		writeJSON(w, stripeListResponse([]any{}))
	case "POST /v1/customers":
		writeJSON(w, stripeCustomerResponse("cus_scope", "fixture@example.invalid"))
	case "POST /v1/subscriptions", "GET /v1/subscriptions/sub_scope", "POST /v1/subscriptions/sub_scope", "DELETE /v1/subscriptions/sub_scope":
		writeJSON(w, map[string]any{"id": "sub_scope", "object": "subscription", "status": "active", "items": map[string]any{"object": "list", "data": []map[string]any{{"id": "si_scope", "object": "subscription_item"}}, "has_more": false}})
	case "POST /v1/checkout/sessions", "POST /v1/billing_portal/sessions":
		writeJSON(w, map[string]any{"id": "session_scope", "url": "https://scope.invalid/session"})
	case "POST /v1/transfers":
		writeJSON(w, map[string]any{"id": "tr_scope", "object": "transfer"})
	case "POST /v1/payouts":
		writeJSON(w, map[string]any{"id": "po_scope", "object": "payout", "status": "pending"})
	case "GET /v1/invoices":
		id, more := "in_first", true
		if r.URL.Query().Get("starting_after") == "in_first" {
			id, more = "in_second", false
		}
		writeJSON(w, map[string]any{"object": "list", "data": []map[string]any{{"id": id, "object": "invoice", "amount_due": 100, "currency": "usd"}}, "has_more": more, "url": "/v1/invoices"})
	case "POST /v1/payment_methods/pm_scope/attach":
		writeJSON(w, map[string]any{"id": "pm_scope", "object": "payment_method", "type": "card"})
	case "GET /v1/payment_methods":
		writeJSON(w, map[string]any{"object": "list", "data": []map[string]any{{"id": "pm_scope", "object": "payment_method", "type": "card"}}, "has_more": false, "url": "/v1/payment_methods"})
	case "GET /v1/webhook_endpoints":
		writeJSON(w, map[string]any{"object": "list", "data": []map[string]any{{"id": "we_scope", "object": "webhook_endpoint", "url": "https://scope.invalid/hook", "enabled_events": []string{"old.event"}}}, "has_more": false, "url": "/v1/webhook_endpoints"})
	case "DELETE /v1/webhook_endpoints/we_scope":
		writeJSON(w, map[string]any{"id": "we_scope", "object": "webhook_endpoint", "deleted": true})
	case "POST /v1/webhook_endpoints", "POST /v1/webhook_endpoints/we_scope":
		writeJSON(w, map[string]any{"id": "we_scope", "object": "webhook_endpoint", "url": "https://scope.invalid/hook", "enabled_events": []string{"new.event"}, "secret": "synthetic-signing-secret"})
	default:
		http.NotFound(w, r)
	}
}

func TestStripeProviderScopedOperationsAndCancellation(t *testing.T) {
	var globalCalls atomic.Int64
	global := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		globalCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(w, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "global backend trap"}})
	}))
	t.Cleanup(global.Close)
	stripeScopeGlobalTrap(t, stripeScopeBackend(global, 0))

	type account struct {
		provider *stripeProvider
		calls    *atomic.Int64
	}
	accounts := make([]account, 0, 2)
	for _, key := range []string{"synthetic-a", "synthetic-b"} {
		calls := new(atomic.Int64)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("Stripe-Account") != "" || r.Header.Get("Stripe-Context") != "" {
				t.Error("wrong provider credential or unexpected connected account override")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			stripeScopeResponse(w, r)
		}))
		t.Cleanup(server.Close)
		accounts = append(accounts, account{stripeScopeProvider(t, key, stripeScopeBackend(server, 0)), calls})
	}
	// Distinct provider objects and SDK backends execute concurrently. Each
	// loopback server accepts only its own credential.
	var wg sync.WaitGroup
	for _, a := range accounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, op := range stripeScopeOperations() {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				before := a.calls.Load()
				err := op.run(ctx, a.provider)
				cancel()
				if err != nil || a.calls.Load()-before != op.calls {
					t.Errorf("%s scoped operation: error=%v, calls=%d want %d", op.name, err, a.calls.Load()-before, op.calls)
				}
				before = a.calls.Load()
				canceled, stop := context.WithCancel(context.Background())
				stop()
				if err := op.run(canceled, a.provider); err == nil || a.calls.Load() != before {
					t.Errorf("%s canceled context did not refuse HTTP", op.name)
				}
			}
		}()
	}
	wg.Wait()
	if globalCalls.Load() != 0 || stripe.Key != stripeScopeSentinel {
		t.Error("provider operations changed or used global Stripe state")
	}
}

func TestStripeProviderScopedSDKRetry(t *testing.T) {
	const key = "synthetic-retry-account"
	var mu sync.Mutex
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("retry used wrong account")
		}
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if len(keys) == 1 {
			w.Header().Set("Stripe-Should-Retry", "true")
			w.Header().Set("Content-Type", "application/json")
			// The pinned SDK marks only HTTP 429 lock_timeout API errors
			// retriable here; Stripe-Should-Retry alone cannot override canRetry.
			w.WriteHeader(http.StatusTooManyRequests)
			writeJSON(w, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "lock_timeout", "message": "synthetic retry"}})
			return
		}
		writeJSON(w, stripePaymentIntentResponse("pi_retry", "succeeded", 100))
	}))
	t.Cleanup(server.Close)
	stripeScopeGlobalTrap(t, stripeScopeBackend(server, 1))
	p := stripeScopeProvider(t, key, stripeScopeBackend(server, 1))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	charge, err := p.CreateCharge(ctx, payments.ChargeParams{Amount: 100})
	if err != nil || charge == nil || charge.ID != "pi_retry" {
		t.Fatalf("retry failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] || stripe.Key != stripeScopeSentinel {
		t.Error("SDK retry did not retain one scoped request identity")
	}
}

// This trap is never contacted: construction must not inherit the mutable
// package HTTP client. The pinned SDK's default client remains restored.
type stripeScopeDenyTransport struct{ calls atomic.Int64 }

func (d *stripeScopeDenyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	d.calls.Add(1)
	return nil, fmt.Errorf("synthetic global HTTP transport denied")
}

func TestStripeProviderConstructorsOwnDistinctBackends(t *testing.T) {
	original, ok := stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{}).(*stripe.BackendImplementation)
	if !ok || original.HTTPClient == nil {
		t.Fatal("cannot read the pinned SDK's current default HTTP client")
	}
	deny := &stripeScopeDenyTransport{}
	trap := &http.Client{Transport: deny}
	stripe.SetHTTPClient(trap)
	t.Cleanup(func() { stripe.SetHTTPClient(original.HTTPClient) })
	witness, ok := stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{}).(*stripe.BackendImplementation)
	if !ok || witness.HTTPClient != trap {
		t.Fatal("global HTTP client trap was not installed")
	}

	first, err := newStripeProvider(map[string]any{"secretKey": "synthetic-module-a"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := newStripeProvider(map[string]any{"secretKey": "synthetic-module-b"})
	if err != nil {
		t.Fatal(err)
	}
	cli, err := buildCLIProvider("stripe", "synthetic-cli")
	if err != nil {
		t.Fatal(err)
	}
	cliStripe, ok := cli.(*stripeProvider)
	if !ok || cliStripe.secretKey != "synthetic-cli" || first.backends.API == nil || second.backends.API == nil || cliStripe.backends.API == nil {
		t.Fatal("all constructors must initialize an instance-local API backend")
	}
	if first.backends.API == second.backends.API || first.backends.API == cliStripe.backends.API || second.backends.API == cliStripe.backends.API {
		t.Fatal("provider instances unexpectedly share a package backend")
	}
	clients := make(map[*http.Client]bool)
	for _, p := range []*stripeProvider{first, second, cliStripe} {
		backend, ok := p.backends.API.(*stripe.BackendImplementation)
		if !ok || backend.HTTPClient == nil || backend.HTTPClient == trap ||
			backend.HTTPClient.Timeout != 80*time.Second || clients[backend.HTTPClient] {
			t.Fatal("provider did not own a distinct HTTP client with the pinned SDK timeout")
		}
		clients[backend.HTTPClient] = true
	}
	if deny.calls.Load() != 0 {
		t.Fatal("construction unexpectedly contacted the synthetic trap")
	}
}
