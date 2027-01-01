//go:build linux

package external_test

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/modular"
	workflow "github.com/GoCodeAlone/workflow"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/plugin/external"
	"github.com/GoCodeAlone/workflow/plugins/all"
)

// Exercise the default built-ins and ordinary file-config engine, not a
// hand-constructed remote step or a fake provider. The only payment operation
// is the keyless Stripe fee calculation, which is pure arithmetic.
func TestPaymentsOrdinaryEngine(t *testing.T) {
	const name = "workflow-plugin-payments"
	root := t.TempDir()
	t.Chdir(root)
	plugins := filepath.Join(root, "plugins")
	dir := filepath.Join(plugins, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	external.PaymentsCompatCopy(t, "PAYMENTS_COMPAT_BINARY", "PAYMENTS_COMPAT_BINARY_SHA256", filepath.Join(dir, name), 1<<30, 0o700)
	external.PaymentsCompatCopy(t, "PAYMENTS_COMPAT_MANIFEST", "PAYMENTS_COMPAT_MANIFEST_SHA256", filepath.Join(dir, "plugin.json"), 1<<20, 0o600)
	lock := fmt.Sprintf("plugins:\n  %s:\n    sha256: %s\n", name, os.Getenv("PAYMENTS_COMPAT_BINARY_SHA256"))
	if err := os.WriteFile(filepath.Join(root, ".wfctl.yaml"), []byte(lock), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := external.NewExternalPluginManager(plugins, log.New(io.Discard, "", 0))
	defer manager.Shutdown()
	a, err := manager.LoadPlugin(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := manager.UnloadPlugin(name); err != nil {
			t.Errorf("unload plugin: %v", err)
		}
		if manager.IsLoaded(name) {
			t.Error("plugin still loaded after unload")
		}
	}()
	if !manager.IsLoaded(name) || a.Name() != name || a.Version() != "0.0.1" {
		t.Fatal("wrong current plugin runtime identity")
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := modular.NewStdApplication(nil, logger)
	engine := workflow.NewStdEngine(app, logger)
	if err := all.LoadAll(engine); err != nil {
		t.Fatalf("load historical default built-ins: %v", err)
	}
	if slices.Contains(engine.RegisteredModuleTypes(), "payments.provider") {
		t.Fatal("default built-in payments.provider collides with external owner")
	}
	for _, step := range engine.RegisteredStepTypes() {
		if strings.HasPrefix(step, "step.payment_") {
			t.Fatalf("default built-in step %q collides with external owner", step)
		}
	}
	if err := engine.LoadPlugin(a); err != nil {
		t.Fatalf("load external payment plugin without override: %v", err)
	}
	if !slices.Contains(engine.RegisteredModuleTypes(), "payments.provider") || !slices.Contains(engine.RegisteredStepTypes(), "step.payment_fee_calculate") {
		t.Fatal("external runtime registration missing")
	}
	const yaml = `modules:
  - name: synthetic-payments
    type: payments.provider
    config:
      provider: stripe
      default_currency: usd
workflows: {}
triggers: {}
pipelines:
  fees:
    steps:
      - name: prior
        type: step.set
        config:
          values:
            amount: "2500"
      - name: calculate
        type: step.payment_fee_calculate
        config:
          module: synthetic-payments
          amount: '{{ index .steps "prior" "amount" }}'
          currency: usd
          platform_fee_percent: "5"
`
	path := filepath.Join(root, "workflow.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConfigDir != root {
		t.Fatalf("file-config directory not set: %q", cfg.ConfigDir)
	}
	if err := engine.BuildFromConfig(cfg); err != nil {
		t.Fatalf("build actual file-config engine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := engine.Stop(stopCtx); err != nil {
			t.Errorf("stop engine: %v", err)
		}
	}()
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("start actual file-config engine: %v", err)
	}
	pc, err := engine.ExecutePipelineContext(ctx, "fees", map[string]any{})
	if err != nil {
		t.Fatalf("execute actual file-config fee pipeline: %v", err)
	}
	if pc == nil || pc.StepOutputs["prior"]["amount"] != "2500" {
		t.Fatal("ordinary builtin prior step did not execute")
	}
	out := pc.StepOutputs["calculate"]
	want := map[string]string{
		"contribution_amount": "2272",
		"processing_fee":      "103",
		"platform_fee":        "125",
		"total_charge":        "2500",
	}
	if len(out) != len(want) {
		t.Fatalf("unexpected typed payment output fields: %v", out)
	}
	for key, value := range want {
		if out[key] != value {
			t.Fatalf("unexpected typed payment output %s: %v", key, out[key])
		}
	}
}
