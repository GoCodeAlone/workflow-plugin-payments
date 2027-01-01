package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-payments/payments"
	stripe "github.com/stripe/stripe-go/v85"
	"github.com/stripe/stripe-go/v85/billingportal/session"
	checkoutsession "github.com/stripe/stripe-go/v85/checkout/session"
	"github.com/stripe/stripe-go/v85/customer"
	"github.com/stripe/stripe-go/v85/invoice"
	"github.com/stripe/stripe-go/v85/paymentintent"
	"github.com/stripe/stripe-go/v85/paymentmethod"
	"github.com/stripe/stripe-go/v85/payout"
	"github.com/stripe/stripe-go/v85/refund"
	"github.com/stripe/stripe-go/v85/subscription"
	"github.com/stripe/stripe-go/v85/transfer"
	"github.com/stripe/stripe-go/v85/webhook"
	"github.com/stripe/stripe-go/v85/webhookendpoint"
)

// Webhook-ensure mode constants for WebhookEndpointEnsureParams.Mode.
const (
	webhookEnsureModeEnsure  = "ensure"
	webhookEnsureModeReplace = "replace"
	stripeStablecoinPreview  = "2026-03-04.preview"
)

// errStripeKeyMissing aliases the exported payments.ErrStripeKeyMissing for
// internal use, so callers outside this package can also check it via errors.Is.
var errStripeKeyMissing = payments.ErrStripeKeyMissing

// stripeProvider implements payments.PaymentProvider using the Stripe API.
type stripeProvider struct {
	secretKey       string
	webhookSecret   string
	defaultCurrency string
	backends        stripe.Backends // instance-owned SDK backend; explicit test override
}

// newStripeProvider creates a Stripe provider from config.
// secretKey is intentionally optional at init (deferred-config-init pattern):
// the provider initialises successfully with an empty key and returns
// payments.ErrStripeKeyMissing on Stripe API calls that require secretKey.
// Callers must supply secretKey before making live API requests.
func newStripeProvider(config map[string]any) (*stripeProvider, error) {
	secretKey, _ := config["secretKey"].(string)
	if secretKey == "" {
		secretKey, _ = config["secret_key"].(string)
	}
	if secretKey == "" {
		log.Printf("[WARN] stripe provider configured without secretKey — payment API calls will fail until set")
	}
	webhookSecret, _ := config["webhookSecret"].(string)
	if webhookSecret == "" {
		webhookSecret, _ = config["webhook_secret"].(string)
	}
	defaultCurrency, _ := config["defaultCurrency"].(string)
	if defaultCurrency == "" {
		defaultCurrency, _ = config["default_currency"].(string)
	}
	if defaultCurrency == "" {
		defaultCurrency = "usd"
	}
	return &stripeProvider{
		secretKey:       secretKey,
		webhookSecret:   webhookSecret,
		defaultCurrency: defaultCurrency,
		backends:        stripe.Backends{API: newStripeAPIBackend()},
	}, nil
}

// checkKey returns payments.ErrStripeKeyMissing if the provider was initialised
// without a secretKey.  Every API-call method calls this before touching the Stripe SDK.
func (p *stripeProvider) checkKey() error {
	if p.secretKey == "" {
		return errStripeKeyMissing
	}
	return nil
}

// newStripeAPIBackend preserves the pinned SDK's default HTTP timeout while
// owning the HTTP client explicitly. A nil HTTPClient would inherit the
// mutable package client set by stripe.SetHTTPClient.
func newStripeAPIBackend() stripe.Backend {
	return stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		HTTPClient: &http.Client{Timeout: 80 * time.Second},
	})
}

// apiBackend returns the instance's explicit SDK transport. Direct internal
// fixtures without one receive a fresh SDK backend, never the mutable package
// backend. Resource-specific clients bind this backend and this provider's
// key; package-level client functions must not be used.
func (p *stripeProvider) apiBackend() stripe.Backend {
	if p.backends.API != nil {
		return p.backends.API
	}
	return newStripeAPIBackend()
}

func (p *stripeProvider) CreateCharge(ctx context.Context, cp payments.ChargeParams) (*payments.Charge, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	currency := cp.Currency
	if currency == "" {
		currency = p.defaultCurrency
	}

	params := &stripe.PaymentIntentParams{
		Params:      stripe.Params{Context: ctx},
		Amount:      stripe.Int64(cp.Amount),
		Currency:    stripe.String(currency),
		Description: stripe.String(cp.Description),
	}
	if cp.CustomerID != "" {
		params.Customer = stripe.String(cp.CustomerID)
	}
	if cp.CaptureMethod == "manual" {
		params.CaptureMethod = stripe.String(string(stripe.PaymentIntentCaptureMethodManual))
	} else {
		params.CaptureMethod = stripe.String(string(stripe.PaymentIntentCaptureMethodAutomatic))
	}
	for k, v := range cp.Metadata {
		params.AddMetadata(k, v)
	}

	client := paymentintent.Client{B: p.apiBackend(), Key: p.secretKey}
	pi, err := client.New(params)
	if err != nil {
		return nil, fmt.Errorf("stripe CreateCharge: %w", err)
	}
	return &payments.Charge{
		ID:           pi.ID,
		ClientSecret: pi.ClientSecret,
		Status:       string(pi.Status),
		Amount:       pi.Amount,
		Currency:     string(pi.Currency),
	}, nil
}

func (p *stripeProvider) CreateStablecoinDepositIntent(ctx context.Context, sp payments.StablecoinDepositIntentParams) (*payments.StablecoinDepositIntent, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	if sp.Amount <= 0 {
		return nil, fmt.Errorf("stripe CreateStablecoinDepositIntent: amount is required")
	}
	currency := strings.ToLower(strings.TrimSpace(sp.Currency))
	if currency == "" {
		currency = p.defaultCurrency
	}
	stablecoin := strings.ToLower(strings.TrimSpace(sp.Stablecoin))
	if stablecoin == "" {
		stablecoin = "usdc"
	}
	if stablecoin != "usdc" {
		return nil, fmt.Errorf("stripe CreateStablecoinDepositIntent: unsupported stablecoin %q", sp.Stablecoin)
	}
	networks, err := normalizeStablecoinDepositNetworks(sp.Networks)
	if err != nil {
		return nil, err
	}

	params := &stripe.PaymentIntentParams{
		Params: stripe.Params{
			Context: ctx,
			Headers: http.Header{
				"Stripe-Version": []string{stripeStablecoinPreview},
			},
		},
		Amount:             stripe.Int64(sp.Amount),
		Currency:           stripe.String(currency),
		Confirm:            stripe.Bool(true),
		Description:        stripe.String(sp.Description),
		PaymentMethodTypes: []*string{stripe.String("crypto")},
		PaymentMethodData: &stripe.PaymentIntentPaymentMethodDataParams{
			Type: stripe.String("crypto"),
		},
	}
	if sp.IdempotencyKey != "" {
		params.SetIdempotencyKey(sp.IdempotencyKey)
	}
	params.AddExtra("payment_method_options[crypto][mode]", "deposit")
	for _, network := range networks {
		params.AddExtra("payment_method_options[crypto][deposit_options][networks][]", network)
	}
	for k, v := range sp.Metadata {
		params.AddMetadata(k, v)
	}

	client := paymentintent.Client{B: p.apiBackend(), Key: p.secretKey}
	pi, err := client.New(params)
	if err != nil {
		return nil, fmt.Errorf("stripe CreateStablecoinDepositIntent: %w", err)
	}
	addresses, err := stripeStablecoinDepositAddresses(pi, stablecoin, networks)
	if err != nil {
		return nil, fmt.Errorf("stripe CreateStablecoinDepositIntent: %w", err)
	}
	return &payments.StablecoinDepositIntent{
		ID:               pi.ID,
		ClientSecret:     pi.ClientSecret,
		Status:           string(pi.Status),
		Amount:           pi.Amount,
		Currency:         string(pi.Currency),
		Stablecoin:       stablecoin,
		DepositAddresses: addresses,
	}, nil
}

func normalizeStablecoinDepositNetworks(networks []string) ([]string, error) {
	if len(networks) == 0 {
		networks = []string{"base", "tempo", "solana"}
	}
	allowed := map[string]struct{}{"base": {}, "tempo": {}, "solana": {}}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(networks))
	for _, network := range networks {
		normalized := strings.ToLower(strings.TrimSpace(network))
		if normalized == "" {
			continue
		}
		if _, ok := allowed[normalized]; !ok {
			return nil, fmt.Errorf("stripe CreateStablecoinDepositIntent: unsupported network %q", network)
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("stripe CreateStablecoinDepositIntent: at least one network is required")
	}
	return out, nil
}

func stripeStablecoinDepositAddresses(pi *stripe.PaymentIntent, stablecoin string, networks []string) ([]payments.StablecoinDepositAddress, error) {
	if pi == nil || pi.LastResponse == nil || len(pi.LastResponse.RawJSON) == 0 {
		return nil, errors.New("stablecoin deposit evidence: provider response data is missing")
	}
	var raw struct {
		NextAction struct {
			CryptoDisplayDetails struct {
				DepositAddresses map[string]struct {
					Address         string `json:"address"`
					SupportedTokens []struct {
						TokenCurrency        string `json:"token_currency"`
						TokenContractAddress string `json:"token_contract_address"`
					} `json:"supported_tokens"`
				} `json:"deposit_addresses"`
			} `json:"crypto_display_details"`
		} `json:"next_action"`
	}
	if err := json.Unmarshal(pi.LastResponse.RawJSON, &raw); err != nil {
		// Decode errors can contain provider-controlled field names or values.
		// Keep the outward error independent of the raw response.
		return nil, errors.New("stablecoin deposit evidence: malformed provider response")
	}
	requested := make(map[string]struct{}, len(networks))
	for _, network := range networks {
		requested[network] = struct{}{}
	}
	addresses := make([]payments.StablecoinDepositAddress, 0, len(raw.NextAction.CryptoDisplayDetails.DepositAddresses))
	for network, address := range raw.NextAction.CryptoDisplayDetails.DepositAddresses {
		if _, ok := requested[network]; !ok {
			return nil, errors.New("stablecoin deposit evidence: provider returned an unrequested network")
		}
		for _, token := range address.SupportedTokens {
			if strings.EqualFold(token.TokenCurrency, stablecoin) {
				if strings.TrimSpace(address.Address) == "" || strings.TrimSpace(token.TokenContractAddress) == "" {
					return nil, errors.New("stablecoin deposit evidence: deposit address or token contract is missing")
				}
				addresses = append(addresses, payments.StablecoinDepositAddress{
					Network:              network,
					Address:              address.Address,
					Stablecoin:           strings.ToLower(token.TokenCurrency),
					TokenContractAddress: token.TokenContractAddress,
				})
				break
			}
		}
	}
	if len(addresses) == 0 {
		return nil, errors.New("stablecoin deposit evidence: no usable USDC deposit addresses")
	}
	sort.Slice(addresses, func(i, j int) bool {
		return addresses[i].Network < addresses[j].Network
	})
	return addresses, nil
}

func (p *stripeProvider) CaptureCharge(ctx context.Context, chargeID string, amount int64) (*payments.Charge, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	params := &stripe.PaymentIntentCaptureParams{Params: stripe.Params{Context: ctx}}
	if amount > 0 {
		params.AmountToCapture = stripe.Int64(amount)
	}
	client := paymentintent.Client{B: p.apiBackend(), Key: p.secretKey}
	pi, err := client.Capture(chargeID, params)
	if err != nil {
		return nil, fmt.Errorf("stripe CaptureCharge: %w", err)
	}
	return &payments.Charge{
		ID:     pi.ID,
		Status: string(pi.Status),
		Amount: pi.Amount,
	}, nil
}

func (p *stripeProvider) RefundCharge(ctx context.Context, rp payments.RefundParams) (*payments.Refund, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	params := &stripe.RefundParams{
		Params:        stripe.Params{Context: ctx},
		PaymentIntent: stripe.String(rp.ChargeID),
	}
	if rp.Amount > 0 {
		params.Amount = stripe.Int64(rp.Amount)
	}
	if rp.Reason != "" {
		params.Reason = stripe.String(rp.Reason)
	}
	client := refund.Client{B: p.apiBackend(), Key: p.secretKey}
	re, err := client.New(params)
	if err != nil {
		return nil, fmt.Errorf("stripe RefundCharge: %w", err)
	}
	return &payments.Refund{
		ID:     re.ID,
		Status: string(re.Status),
		Amount: re.Amount,
	}, nil
}

func (p *stripeProvider) EnsureCustomer(ctx context.Context, cp payments.CustomerParams) (*payments.Customer, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	// Search for existing customer by email.
	client := customer.Client{B: p.apiBackend(), Key: p.secretKey}
	listParams := &stripe.CustomerListParams{ListParams: stripe.ListParams{Context: ctx}}
	listParams.Filters.AddFilter("email", "", cp.Email)
	listParams.Limit = stripe.Int64(1)
	it := client.List(listParams)
	for it.Next() {
		c := it.Customer()
		return &payments.Customer{
			ID:    c.ID,
			Email: string(c.Email),
			Name:  c.Name,
		}, nil
	}
	if err := it.Err(); err != nil {
		return nil, fmt.Errorf("stripe EnsureCustomer list: %w", err)
	}

	// Create new customer.
	newParams := &stripe.CustomerParams{
		Params: stripe.Params{Context: ctx},
		Email:  stripe.String(cp.Email),
		Name:   stripe.String(cp.Name),
	}
	for k, v := range cp.Metadata {
		newParams.AddMetadata(k, v)
	}
	c, err := client.New(newParams)
	if err != nil {
		return nil, fmt.Errorf("stripe EnsureCustomer create: %w", err)
	}
	return &payments.Customer{
		ID:    c.ID,
		Email: string(c.Email),
		Name:  c.Name,
	}, nil
}

func (p *stripeProvider) CreateSubscription(ctx context.Context, sp payments.SubscriptionParams) (*payments.Subscription, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	// Two pricing modes:
	//   - sp.PriceID set: reference an existing provider Price.
	//   - sp.PriceID empty: create an inline price_data from Amount + Currency + Interval.
	var item *stripe.SubscriptionItemsParams
	switch {
	case sp.PriceID != "":
		item = &stripe.SubscriptionItemsParams{Price: stripe.String(sp.PriceID)}
	case sp.Amount > 0 && sp.Currency != "" && sp.Interval != "":
		item = &stripe.SubscriptionItemsParams{
			PriceData: &stripe.SubscriptionItemPriceDataParams{
				Currency:   stripe.String(sp.Currency),
				UnitAmount: stripe.Int64(sp.Amount),
				Recurring: &stripe.SubscriptionItemPriceDataRecurringParams{
					Interval: stripe.String(sp.Interval),
				},
			},
		}
	default:
		return nil, fmt.Errorf("stripe CreateSubscription: requires price_id or (amount + currency + interval)")
	}
	params := &stripe.SubscriptionParams{
		Params:   stripe.Params{Context: ctx},
		Customer: stripe.String(sp.CustomerID),
		Items:    []*stripe.SubscriptionItemsParams{item},
	}
	for k, v := range sp.Metadata {
		params.AddMetadata(k, v)
	}
	client := subscription.Client{B: p.apiBackend(), Key: p.secretKey}
	sub, err := client.New(params)
	if err != nil {
		return nil, fmt.Errorf("stripe CreateSubscription: %w", err)
	}
	return &payments.Subscription{
		ID:     sub.ID,
		Status: string(sub.Status),
	}, nil
}

func (p *stripeProvider) CancelSubscription(ctx context.Context, subscriptionID string, cancelAtPeriodEnd bool) (*payments.Subscription, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	client := subscription.Client{B: p.apiBackend(), Key: p.secretKey}
	if cancelAtPeriodEnd {
		params := &stripe.SubscriptionParams{
			Params:            stripe.Params{Context: ctx},
			CancelAtPeriodEnd: stripe.Bool(true),
		}
		sub, err := client.Update(subscriptionID, params)
		if err != nil {
			return nil, fmt.Errorf("stripe CancelSubscription (at period end): %w", err)
		}
		return &payments.Subscription{
			ID:     sub.ID,
			Status: string(sub.Status),
		}, nil
	}
	sub, err := client.Cancel(subscriptionID, &stripe.SubscriptionCancelParams{Params: stripe.Params{Context: ctx}})
	if err != nil {
		return nil, fmt.Errorf("stripe CancelSubscription: %w", err)
	}
	return &payments.Subscription{
		ID:     sub.ID,
		Status: string(sub.Status),
	}, nil
}

func (p *stripeProvider) UpdateSubscription(ctx context.Context, subscriptionID string, up payments.SubscriptionUpdateParams) (*payments.Subscription, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	client := subscription.Client{B: p.apiBackend(), Key: p.secretKey}
	params := &stripe.SubscriptionParams{Params: stripe.Params{Context: ctx}}
	if up.PriceID != "" {
		// Retrieve current subscription to get item ID.
		existing, err := client.Get(subscriptionID, &stripe.SubscriptionParams{Params: stripe.Params{Context: ctx}})
		if err != nil {
			return nil, fmt.Errorf("stripe UpdateSubscription get: %w", err)
		}
		if len(existing.Items.Data) > 0 {
			params.Items = []*stripe.SubscriptionItemsParams{
				{
					ID:    stripe.String(existing.Items.Data[0].ID),
					Price: stripe.String(up.PriceID),
				},
			}
		}
	}
	for k, v := range up.Metadata {
		params.AddMetadata(k, v)
	}
	sub, err := client.Update(subscriptionID, params)
	if err != nil {
		return nil, fmt.Errorf("stripe UpdateSubscription: %w", err)
	}
	return &payments.Subscription{
		ID:     sub.ID,
		Status: string(sub.Status),
	}, nil
}

func (p *stripeProvider) CreateCheckoutSession(ctx context.Context, cp payments.CheckoutParams) (*payments.CheckoutSession, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	mode := cp.Mode
	if mode == "" {
		mode = "subscription"
	}
	lineItem, err := checkoutLineItem(cp, mode)
	if err != nil {
		return nil, err
	}
	params := &stripe.CheckoutSessionParams{
		Params:     stripe.Params{Context: ctx},
		Mode:       stripe.String(mode),
		SuccessURL: stripe.String(cp.SuccessURL),
		CancelURL:  stripe.String(cp.CancelURL),
		LineItems:  []*stripe.CheckoutSessionLineItemParams{lineItem},
	}
	if cp.CustomerID != "" {
		params.Customer = stripe.String(cp.CustomerID)
	} else if cp.CustomerEmail != "" {
		params.CustomerEmail = stripe.String(cp.CustomerEmail)
	}
	if cp.AllowPromotionCodes {
		params.AllowPromotionCodes = stripe.Bool(true)
	}
	for k, v := range cp.Metadata {
		params.AddMetadata(k, v)
	}
	if mode == "subscription" && len(cp.SubscriptionMetadata) > 0 {
		params.SubscriptionData = &stripe.CheckoutSessionSubscriptionDataParams{}
		for k, v := range cp.SubscriptionMetadata {
			params.SubscriptionData.AddMetadata(k, v)
		}
	}
	client := checkoutsession.Client{B: p.apiBackend(), Key: p.secretKey}
	sess, err := client.New(params)
	if err != nil {
		return nil, fmt.Errorf("stripe CreateCheckoutSession: %w", err)
	}
	return &payments.CheckoutSession{
		ID:  sess.ID,
		URL: sess.URL,
	}, nil
}

func checkoutLineItem(cp payments.CheckoutParams, mode string) (*stripe.CheckoutSessionLineItemParams, error) {
	if cp.PriceID != "" {
		return &stripe.CheckoutSessionLineItemParams{
			Price:    stripe.String(cp.PriceID),
			Quantity: stripe.Int64(1),
		}, nil
	}
	if cp.Amount <= 0 || cp.Currency == "" {
		return nil, fmt.Errorf("stripe CreateCheckoutSession: requires price_id or (amount + currency)")
	}
	if mode == "subscription" && cp.Interval == "" {
		return nil, fmt.Errorf("stripe CreateCheckoutSession: subscription inline pricing requires interval")
	}
	productName := cp.ProductName
	if productName == "" {
		productName = "Payment"
	}
	priceData := &stripe.CheckoutSessionLineItemPriceDataParams{
		Currency:   stripe.String(cp.Currency),
		UnitAmount: stripe.Int64(cp.Amount),
		ProductData: &stripe.CheckoutSessionLineItemPriceDataProductDataParams{
			Name: stripe.String(productName),
		},
	}
	if mode == "subscription" {
		priceData.Recurring = &stripe.CheckoutSessionLineItemPriceDataRecurringParams{
			Interval: stripe.String(cp.Interval),
		}
	}
	return &stripe.CheckoutSessionLineItemParams{
		PriceData: priceData,
		Quantity:  stripe.Int64(1),
	}, nil
}

func (p *stripeProvider) CreatePortalSession(ctx context.Context, customerID, returnURL string) (*payments.PortalSession, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	params := &stripe.BillingPortalSessionParams{
		Params:    stripe.Params{Context: ctx},
		Customer:  stripe.String(customerID),
		ReturnURL: stripe.String(returnURL),
	}
	client := session.Client{B: p.apiBackend(), Key: p.secretKey}
	sess, err := client.New(params)
	if err != nil {
		return nil, fmt.Errorf("stripe CreatePortalSession: %w", err)
	}
	return &payments.PortalSession{
		ID:  sess.ID,
		URL: sess.URL,
	}, nil
}

func (p *stripeProvider) VerifyWebhook(_ context.Context, payload []byte, headers http.Header) (*payments.WebhookEvent, error) {
	if p.webhookSecret == "" {
		return nil, fmt.Errorf("stripe VerifyWebhook: webhookSecret not configured")
	}
	event, err := webhook.ConstructEventWithOptions(payload, headers.Get("Stripe-Signature"), p.webhookSecret, webhook.ConstructEventOptions{
		IgnoreAPIVersionMismatch: true,
	})
	if err != nil {
		return nil, payments.ErrWebhookInvalid
	}
	data := event.Data.Object
	return &payments.WebhookEvent{
		ID:       event.ID,
		Type:     string(event.Type),
		Data:     data,
		Metadata: stripeMetadata(data),
	}, nil
}

func stripeMetadata(data map[string]any) map[string]string {
	raw, ok := data["metadata"].(map[string]any)
	if !ok {
		return nil
	}
	metadata := make(map[string]string, len(raw))
	for key, value := range raw {
		if str, ok := value.(string); ok {
			metadata[key] = str
		}
	}
	return metadata
}

func (p *stripeProvider) CreateTransfer(ctx context.Context, tp payments.TransferParams) (*payments.Transfer, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	params := &stripe.TransferParams{
		Params:      stripe.Params{Context: ctx},
		Amount:      stripe.Int64(tp.Amount),
		Currency:    stripe.String(tp.Currency),
		Destination: stripe.String(tp.DestinationAccountID),
	}
	if tp.Description != "" {
		params.Description = stripe.String(tp.Description)
	}
	for k, v := range tp.Metadata {
		params.AddMetadata(k, v)
	}
	client := transfer.Client{B: p.apiBackend(), Key: p.secretKey}
	t, err := client.New(params)
	if err != nil {
		return nil, fmt.Errorf("stripe CreateTransfer: %w", err)
	}
	return &payments.Transfer{
		ID:     t.ID,
		Status: "paid",
	}, nil
}

func (p *stripeProvider) CreatePayout(ctx context.Context, pp payments.PayoutParams) (*payments.Payout, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	params := &stripe.PayoutParams{
		Params:      stripe.Params{Context: ctx},
		Amount:      stripe.Int64(pp.Amount),
		Currency:    stripe.String(pp.Currency),
		Description: stripe.String(pp.Description),
	}
	if pp.DestinationBankID != "" {
		params.Destination = stripe.String(pp.DestinationBankID)
	}
	client := payout.Client{B: p.apiBackend(), Key: p.secretKey}
	po, err := client.New(params)
	if err != nil {
		return nil, fmt.Errorf("stripe CreatePayout: %w", err)
	}
	return &payments.Payout{
		ID:     po.ID,
		Status: string(po.Status),
	}, nil
}

func (p *stripeProvider) ListInvoices(ctx context.Context, lp payments.InvoiceListParams) ([]*payments.Invoice, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	params := &stripe.InvoiceListParams{ListParams: stripe.ListParams{Context: ctx}}
	if lp.CustomerID != "" {
		params.Customer = stripe.String(lp.CustomerID)
	}
	if lp.Limit > 0 {
		params.Limit = stripe.Int64(lp.Limit)
	}
	if lp.Status != "" {
		params.Status = stripe.String(lp.Status)
	}

	var invoices []*payments.Invoice
	client := invoice.Client{B: p.apiBackend(), Key: p.secretKey}
	it := client.List(params)
	for it.Next() {
		inv := it.Invoice()
		customerID := ""
		if inv.Customer != nil {
			customerID = inv.Customer.ID
		}
		invoices = append(invoices, &payments.Invoice{
			ID:         inv.ID,
			CustomerID: customerID,
			Amount:     inv.AmountDue,
			Currency:   string(inv.Currency),
			Status:     string(inv.Status),
			Created:    inv.Created,
		})
	}
	if err := it.Err(); err != nil {
		return nil, fmt.Errorf("stripe ListInvoices: %w", err)
	}
	return invoices, nil
}

func (p *stripeProvider) AttachPaymentMethod(ctx context.Context, customerID, paymentMethodID string) (*payments.PaymentMethod, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	params := &stripe.PaymentMethodAttachParams{
		Params:   stripe.Params{Context: ctx},
		Customer: stripe.String(customerID),
	}
	client := paymentmethod.Client{B: p.apiBackend(), Key: p.secretKey}
	pm, err := client.Attach(paymentMethodID, params)
	if err != nil {
		return nil, fmt.Errorf("stripe AttachPaymentMethod: %w", err)
	}
	return &payments.PaymentMethod{
		ID:         pm.ID,
		Type:       string(pm.Type),
		CustomerID: customerID,
	}, nil
}

func (p *stripeProvider) ListPaymentMethods(ctx context.Context, customerID, pmType string) ([]*payments.PaymentMethod, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	params := &stripe.PaymentMethodListParams{
		ListParams: stripe.ListParams{Context: ctx},
		Customer:   stripe.String(customerID),
	}
	if pmType != "" {
		params.Type = stripe.String(pmType)
	}
	var methods []*payments.PaymentMethod
	client := paymentmethod.Client{B: p.apiBackend(), Key: p.secretKey}
	it := client.List(params)
	for it.Next() {
		pm := it.PaymentMethod()
		methods = append(methods, &payments.PaymentMethod{
			ID:         pm.ID,
			Type:       string(pm.Type),
			CustomerID: customerID,
		})
	}
	if err := it.Err(); err != nil {
		return nil, fmt.Errorf("stripe ListPaymentMethods: %w", err)
	}
	return methods, nil
}

func (p *stripeProvider) CalculateFees(amount int64, _ string, platformFeePercent float64) (*payments.FeeBreakdown, error) {
	// Stripe: 2.9% + $0.30 (30 cents)
	const processingFeeRate = 0.029
	const processingFeeFixed = int64(30) // cents

	processingFee := int64(math.Ceil(float64(amount)*processingFeeRate)) + processingFeeFixed
	platformFee := int64(math.Ceil(float64(amount) * platformFeePercent / 100.0))
	totalCharge := amount
	contributionAmount := amount - processingFee - platformFee

	return &payments.FeeBreakdown{
		ContributionAmount: contributionAmount,
		ProcessingFee:      processingFee,
		PlatformFee:        platformFee,
		TotalCharge:        totalCharge,
		ProcessingFeeRate:  processingFeeRate,
		ProcessingFeeFixed: processingFeeFixed,
	}, nil
}

// WebhookEndpointEnsure idempotently provisions a Stripe webhook endpoint.
// Behaviour:
//   - URL match + events identical → no-op (Created=false; SigningSecret="").
//   - URL match + events drift, mode=ensure → POST update; EventsDrift=true.
//   - No URL match → POST create; SigningSecret populated.
//   - Mode=replace + URL match → DELETE then POST; rotates signing secret.
//
// Events are sort+dedup+lowercased before equality so reorder/duplicate
// in the requested list does not register as drift.
//
// All operations share the invocation's explicit instance backend and key.
func (p *stripeProvider) WebhookEndpointEnsure(ctx context.Context, in payments.WebhookEndpointEnsureParams) (*payments.WebhookEndpointEnsureResult, error) {
	if err := p.checkKey(); err != nil {
		return nil, err
	}
	if in.URL == "" {
		return nil, errors.New("webhook ensure: url is required")
	}
	if len(in.Events) == 0 {
		return nil, errors.New("webhook ensure: events list must contain at least one event")
	}
	mode := in.Mode
	if mode == "" {
		mode = webhookEnsureModeEnsure
	}
	if mode != webhookEnsureModeEnsure && mode != webhookEnsureModeReplace {
		return nil, fmt.Errorf("webhook ensure: mode must be %q or %q (got %q)",
			webhookEnsureModeEnsure, webhookEnsureModeReplace, mode)
	}

	wantEvents := normalizeWebhookEvents(in.Events)
	client := p.webhookEndpointClient()

	existing, err := findWebhookByURL(ctx, client, in.URL)
	if err != nil {
		return nil, fmt.Errorf("list webhook endpoints: %w", err)
	}

	switch mode {
	case webhookEnsureModeReplace:
		if existing != nil {
			if _, err := client.Del(existing.ID, &stripe.WebhookEndpointParams{Params: stripe.Params{Context: ctx}}); err != nil {
				return nil, fmt.Errorf("delete existing endpoint %s for replace: %w", existing.ID, err)
			}
			log.Printf("payments-plugin: rotated webhook endpoint id=%s url=%s", existing.ID, in.URL)
		}
		return createWebhookEndpoint(ctx, client, in, wantEvents)

	case webhookEnsureModeEnsure:
		if existing == nil {
			return createWebhookEndpoint(ctx, client, in, wantEvents)
		}
		gotEvents := normalizeWebhookEvents(existing.EnabledEvents)
		if webhookEventsEqual(wantEvents, gotEvents) {
			return &payments.WebhookEndpointEnsureResult{
				EndpointID:    existing.ID,
				Created:       false,
				EventsDrift:   false,
				SigningSecret: "",
			}, nil
		}
		params := &stripe.WebhookEndpointParams{
			Params:        stripe.Params{Context: ctx},
			EnabledEvents: stripeStringSlice(wantEvents),
		}
		if in.Description != "" {
			params.Description = stripe.String(in.Description)
		}
		updated, err := client.Update(existing.ID, params)
		if err != nil {
			return nil, fmt.Errorf("update endpoint %s events: %w", existing.ID, err)
		}
		return &payments.WebhookEndpointEnsureResult{
			EndpointID:    updated.ID,
			Created:       false,
			EventsDrift:   true,
			SigningSecret: "",
		}, nil
	}
	return nil, fmt.Errorf("webhook ensure: unreachable mode %q", mode)
}

// webhookEndpointClient binds the configured provider account and API backend.
func (p *stripeProvider) webhookEndpointClient() webhookendpoint.Client {
	return webhookendpoint.Client{B: p.apiBackend(), Key: p.secretKey}
}

func findWebhookByURL(ctx context.Context, client webhookendpoint.Client, url string) (*stripe.WebhookEndpoint, error) {
	listParams := &stripe.WebhookEndpointListParams{ListParams: stripe.ListParams{Context: ctx}}
	listParams.Limit = stripe.Int64(100)
	iter := client.List(listParams)
	for iter.Next() {
		ep := iter.WebhookEndpoint()
		if ep != nil && ep.URL == url {
			return ep, nil
		}
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

func createWebhookEndpoint(ctx context.Context, client webhookendpoint.Client, in payments.WebhookEndpointEnsureParams, events []string) (*payments.WebhookEndpointEnsureResult, error) {
	params := &stripe.WebhookEndpointParams{
		Params:        stripe.Params{Context: ctx},
		URL:           stripe.String(in.URL),
		EnabledEvents: stripeStringSlice(events),
	}
	if in.Description != "" {
		params.Description = stripe.String(in.Description)
	}
	created, err := client.New(params)
	if err != nil {
		return nil, fmt.Errorf("create webhook endpoint: %w", err)
	}
	return &payments.WebhookEndpointEnsureResult{
		EndpointID:    created.ID,
		Created:       true,
		EventsDrift:   false,
		SigningSecret: created.Secret,
	}, nil
}

// normalizeWebhookEvents sorts, lowercases, and deduplicates an event list so
// equality comparison between requested and existing events is order- and
// duplicate-independent.
func normalizeWebhookEvents(events []string) []string {
	seen := make(map[string]struct{}, len(events))
	out := make([]string, 0, len(events))
	for _, e := range events {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if _, dup := seen[e]; dup {
			continue
		}
		seen[e] = struct{}{}
		out = append(out, e)
	}
	sort.Strings(out)
	return out
}

func webhookEventsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func stripeStringSlice(s []string) []*string {
	out := make([]*string, len(s))
	for i, v := range s {
		out[i] = stripe.String(v)
	}
	return out
}
