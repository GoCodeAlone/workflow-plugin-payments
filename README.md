# workflow-plugin-payments

> ✅ **Verified** — used in production at **buymywishlist**. This plugin has been validated end-to-end in a merged main-branch wfctl.yaml of an active GoCodeAlone project.

Multi-provider payment processing for the [GoCodeAlone/workflow](https://github.com/GoCodeAlone/workflow) engine. Stripe and PayPal today; designed so additional providers slot in behind the same `payments.provider` module type.

## Capabilities

| Surface | Purpose |
|---|---|
| `payments.provider` module | Provider-backed runtime (Stripe, PayPal). Configures secret keys + defaults. |
| 18 `step.payment_*` step types | Charge / stablecoin deposit intent / capture / refund / fee-calculate / customer / subscription / checkout / portal / webhook verify + ensure / transfer / payout / invoice / payment-method ops. |
| `wfctl payments` CLI | Plugin-CLI commands operators run without standing the engine up — e.g. one-shot webhook endpoint provisioning. |

## Install

The plugin ships pre-built binaries via [GoReleaser](https://github.com/GoCodeAlone/workflow-plugin-payments/releases) and is registered in [GoCodeAlone/workflow-registry](https://github.com/GoCodeAlone/workflow-registry/tree/main/plugins/payments). Install into a workflow project's plugin directory:

```sh
wfctl plugin install workflow-plugin-payments
```

This downloads the latest release tarball, extracts to `data/plugins/payments/`, and writes the installed manifest. The binary registers as `data/plugins/payments/payments` and is discovered by:

- the engine via `payments.provider` module instantiation
- `wfctl <subcommand>` via the plugin-CLI registry (requires wfctl ≥ v0.27.5)

To pin a specific version, use `<name>@<tag>`:

```sh
wfctl plugin install workflow-plugin-payments@<tag>     # e.g. @v0.3.1
```

Replace `<tag>` with the desired [release tag](https://github.com/GoCodeAlone/workflow-plugin-payments/releases). The repo-level `plugin.json` shows the previous release version; the version stamped into the installed manifest comes from the registry entry, which is updated each release.

## Configure

Add a `payments.provider` module to your `app.yaml`. Stripe example:

```yaml
modules:
  - name: stripe                  # module name pipelines reference via step config
    type: payments.provider
    config:
      provider: stripe
      secretKey: '{{config "stripe_secret_key"}}'
      webhookSecret: '{{config "stripe_webhook_secret"}}'
```

Source the secrets via your `config.provider` schema (env vars, secrets module, etc.). The plugin reads `secretKey` lazily so an empty value at init returns `payments.ErrStripeKeyMissing` from API calls rather than failing module load — useful for dev/test environments where the key is unset.

PayPal works identically; replace `provider: stripe` with `provider: paypal` and configure `clientID` + `clientSecret`.

See [`docs/SETUP.md`](docs/SETUP.md) for the full module schema, multi-tenant configurations, and provider-specific knobs.

## Step types

```
step.payment_charge                    step.payment_subscription_create
step.payment_stablecoin_deposit_intent step.payment_subscription_update
step.payment_capture                   step.payment_subscription_cancel
step.payment_refund                    step.payment_checkout_create
step.payment_customer_ensure           step.payment_portal_create
step.payment_fee_calculate             step.payment_webhook_endpoint_ensure
step.payment_webhook_verify            step.payment_method_attach
step.payment_transfer                  step.payment_method_list
step.payment_payout                    step.payment_invoice_list
```

Every step takes a `module` config field selecting the `payments.provider` module instance to dispatch to (defaults to `payments`). Outputs use JSON-compatible scalar values, maps, and lists across the gRPC structpb boundary. In particular, stablecoin deposit intents return `deposit_addresses` as a list of address/token objects.

`step.payment_checkout_create` supports hosted Stripe Checkout for both one-time
and recurring payments. For recurring Checkout, set `mode: subscription` and
provide either an existing `price_id` or inline price fields:
`amount`, `currency`, `interval`, and optional `product_name`. `metadata` is
attached to the Checkout Session; `subscription_metadata` is attached to the
Stripe Subscription created by Checkout.

`step.payment_stablecoin_deposit_intent` is Stripe-only private-preview support for [Stripe deposit-mode stablecoin payments](https://docs.stripe.com/payments/deposit-mode-stablecoin-payments). It creates a confirmed `crypto` PaymentIntent with `mode=deposit`, requests deposit addresses for `base`, `tempo`, and/or `solana`, and returns address/token details for downstream settlement evidence. The step intentionally fails closed outside the documented USDC networks.

For provider workflows that hand stablecoin evidence to `workflow-compute`, see [`docs/WFCOMPUTE-SETTLEMENT.md`](docs/WFCOMPUTE-SETTLEMENT.md).

## CLI commands

```
wfctl payments webhook ensure --provider stripe \
  --url https://<your-host>/api/v1/webhooks/stripe/issuing \
  --events <comma-separated-event-list> \
  [--description "..."] \
  [--mode ensure|replace] \
  [--api-key-env STRIPE_SECRET_KEY]
```

Idempotently provisions a webhook endpoint and returns JSON with `endpoint_id`, `created`, `events_drift`, and `signing_secret` (populated only on fresh-create). See [`docs/WEBHOOK-PROVISIONING.md`](docs/WEBHOOK-PROVISIONING.md) for the full operator playbook including the GitHub Actions persistence pattern.

The CLI surface is registered via [the plugin-CLI registry](https://github.com/GoCodeAlone/workflow/blob/main/cmd/wfctl/plugin_cli_commands.go) — the plugin manifest declares `capabilities.cliCommands: [{name: "payments"}]` and wfctl dispatches `wfctl payments …` to the plugin binary's `RunCLI`.

## Versions

| | Version |
|---|---|
| `payments.PaymentProvider` Go interface | `WebhookEndpointEnsure` added at v0.3.0; latest release is the source of truth (see [releases](https://github.com/GoCodeAlone/workflow-plugin-payments/releases)) |
| stripe-go | v85 |
| Minimum workflow engine | v0.57.2 (declared in `plugin.json:minEngineVersion`) |
| Minimum wfctl for plugin-CLI dispatch | **v0.27.5** (4-fix lineage: `#591`/`#595`/`#612`/`#613`) |

Note: the repo-level `plugin.json` records the most recent release's version metadata at release time (via `goreleaser-prepare.sh`). Between releases the file lags behind the Git tag — always trust the [releases page](https://github.com/GoCodeAlone/workflow-plugin-payments/releases) and the [registry manifest](https://github.com/GoCodeAlone/workflow-registry/blob/main/plugins/workflow-plugin-payments/manifest.json) over the in-tree `plugin.json` version field.

The engine floor is v0.57.2 because earlier supported-version hosts could reject file-configured strict-proto payment steps when executing them with the engine-injected `_config_dir` field. The historical host test exercises the real external plugin manager and a keyless fee calculation against v0.57.2. This runtime floor is separate from the wfctl CLI dispatch floor.

The wfctl floor is real: earlier versions silently fail to dispatch `wfctl payments …` because of bugs in BuildCLIRegistry's binary-path resolution, the post-install plugin.json's stripped `cliCommands`, etc. Pin `setup-wfctl@v1` to `version: v0.27.5` or later.

## Development

```sh
go build -o bin/workflow-plugin-payments ./cmd/workflow-plugin-payments
GOWORK=off go test ./... -count=1
GOWORK=off go vet ./...
```

The plugin runs as a [HashiCorp go-plugin](https://github.com/hashicorp/go-plugin) gRPC subprocess; the host workflow engine spawns it on demand. `cmd/workflow-plugin-payments/main.go` calls `sdk.ServePluginFull(plugin, cli, nil)` so the binary handles three modes:

- `--wfctl-cli <args>` → `CLIProvider.RunCLI` (operator commands)
- `--wfctl-hook <event>` → `HookHandler.HandleBuildHook` (none today)
- default → standard gRPC server for the engine

## License

Apache-2.0
