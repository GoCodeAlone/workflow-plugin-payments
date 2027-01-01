//go:build linux

// Temporary cross-version qualification fixture for exact immutable Workflow
// v0.53.0 or v0.57.2 source. Not a product file or a substitute for a full engine test.
package external

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/module"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

const paymentsCompatName = "workflow-plugin-payments"
const paymentsCompatVersion = "0.0.1"

// The coordinator supplies externally observed exact artifact hashes. There is
// no fallback, executable search, download or plugin registration.
func paymentsCompatCopy(t *testing.T, pathVar, hashVar, dest string, limit int64, mode os.FileMode) {
	t.Helper()
	path, digest := os.Getenv(pathVar), os.Getenv(hashVar)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(digest) {
		t.Fatalf("missing or invalid %s/%s custody", pathVar, hashVar)
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || canonical != path {
		t.Fatalf("%s is not an exact physical path", pathVar)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		t.Fatalf("%s is not a bounded regular input", pathVar)
	}
	in, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	held, err := in.Stat()
	if err != nil || !os.SameFile(info, held) || held.Size() != info.Size() {
		t.Fatal("input identity changed")
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, hash), io.LimitReader(in, limit+1))
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil || n != info.Size() || fmt.Sprintf("%x", hash.Sum(nil)) != digest {
		t.Fatal("exact input bytes not proved")
	}
	after, err := in.Stat()
	if err != nil || !os.SameFile(held, after) || after.Size() != n {
		t.Fatal("held input identity changed")
	}
}

func TestPaymentsCrossVersionHost(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	plugins := filepath.Join(root, "plugins")
	dir := filepath.Join(plugins, paymentsCompatName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, paymentsCompatName)
	manifest := filepath.Join(dir, "plugin.json")
	paymentsCompatCopy(t, "PAYMENTS_COMPAT_BINARY", "PAYMENTS_COMPAT_BINARY_SHA256", bin, 1<<30, 0o700)
	paymentsCompatCopy(t, "PAYMENTS_COMPAT_MANIFEST", "PAYMENTS_COMPAT_MANIFEST_SHA256", manifest, 1<<20, 0o600)
	raw, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var declared struct {
		Name             string `json:"name"`
		Version          string `json:"version"`
		MinEngineVersion string `json:"minEngineVersion"`
	}
	if err := json.Unmarshal(raw, &declared); err != nil || declared.Name != paymentsCompatName || declared.Version != paymentsCompatVersion || declared.MinEngineVersion != "0.53.0" {
		t.Fatal("wrong exact staged manifest identity or floor")
	}
	lock := func(digest string) {
		t.Helper()
		body := fmt.Sprintf("plugins:\n  %s:\n    sha256: %s\n", paymentsCompatName, digest)
		if err := os.WriteFile(filepath.Join(root, ".wfctl.yaml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manager := NewExternalPluginManager(plugins, log.New(io.Discard, "", 0))
	defer manager.Shutdown()
	names, err := manager.DiscoverPlugins()
	if err != nil || !reflect.DeepEqual(names, []string{paymentsCompatName}) {
		t.Fatalf("exact discovery: %v %v", names, err)
	}
	t.Run("wrong-pinned-hash", func(t *testing.T) {
		lock(strings.Repeat("0", 64))
		if _, err := manager.LoadPlugin(paymentsCompatName); err == nil || !strings.Contains(err.Error(), "integrity check failed") || manager.IsLoaded(paymentsCompatName) {
			t.Fatal("incorrect lock hash was not rejected before load")
		}
	})
	lock(os.Getenv("PAYMENTS_COMPAT_BINARY_SHA256"))
	a, err := manager.LoadPlugin(paymentsCompatName)
	if err != nil {
		t.Fatal(err)
	}
	child := manager.clients[paymentsCompatName]
	defer func() {
		if manager.IsLoaded(paymentsCompatName) {
			if err := manager.UnloadPlugin(paymentsCompatName); err != nil {
				t.Errorf("unload: %v", err)
			}
		}
		if manager.IsLoaded(paymentsCompatName) || child == nil || !child.Exited() {
			t.Error("manager child did not settle")
		}
	}()
	if child == nil || child.Exited() || !manager.IsLoaded(paymentsCompatName) {
		t.Fatal("real manager did not retain a live plugin child")
	}
	if a.Name() != paymentsCompatName || a.Version() != paymentsCompatVersion {
		t.Fatalf("runtime identity %q %q", a.Name(), a.Version())
	}
	reg := a.ContractRegistry()
	if a.ContractRegistryError() != nil || reg == nil || len(reg.Contracts) != 19 || reg.FileDescriptorSet == nil || len(reg.FileDescriptorSet.File) != 2 {
		t.Fatal("strict contract registry not obtained from actual plugin")
	}
	for _, c := range reg.Contracts {
		if c.Mode != pb.ContractMode_CONTRACT_MODE_STRICT_PROTO {
			t.Fatal("non-strict registry entry")
		}
	}
	mods, steps := a.ModuleFactories(), a.StepFactories()
	if len(mods) != 1 || mods["payments.provider"] == nil || len(steps) != 18 || steps["step.payment_fee_calculate"] == nil || len(a.TriggerFactories()) != 0 {
		t.Fatal("unexpected real module/step capability inventory")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	app := modular.NewStdApplication(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// No payment credentials, provider request, or provider network call.
	// Stripe's real deferred constructor accepts no key and fee calculation
	// is pure arithmetic. Hold the real registered module through both steps.
	m := mods["payments.provider"]("synthetic-payments", map[string]any{
		"provider":        "stripe",
		"defaultCurrency": "usd",
		"_config_dir":     root,
	})
	remote, ok := m.(*RemoteModule)
	if !ok {
		t.Fatal("old factory did not construct its real remote module")
	}
	defer func() {
		if err := remote.Destroy(); err != nil {
			t.Errorf("destroy module: %v", err)
		}
	}()
	if err := remote.RegisterConfig(app); err != nil {
		t.Fatal(err)
	}
	if err := remote.Init(app); err != nil {
		t.Fatal(err)
	}
	if err := remote.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := remote.Stop(ctx); err != nil {
			t.Errorf("stop module: %v", err)
		}
	}()

	t.Run("invalid-types-config", func(t *testing.T) {
		if _, err := steps["step.payment_fee_calculate"]("bad-config", map[string]any{"module": "synthetic-payments", "unsupported_field": true}, app); err == nil {
			t.Fatal("unknown strict config accepted")
		}
		resp, err := a.client.client.CreateStep(ctx, &pb.CreateStepRequest{Type: "step.unknown.synthetic", Name: "bad-type"})
		if err != nil || resp == nil || resp.Error != `payments plugin: unknown step type "step.unknown.synthetic"` || resp.HandleId != "" {
			t.Fatalf("unknown step application refusal not proved: %v %v", resp, err)
		}
		resp, err = a.client.client.CreateStep(ctx, &pb.CreateStepRequest{
			Type: "step.payment_fee_calculate",
			Name: "bad-wire-config",
			TypedConfig: &anypb.Any{
				TypeUrl: "type.googleapis.com/workflow.plugins.payments.v1.PaymentFeeCalculateConfig",
				Value:   []byte{0x0a, 0xff},
			},
		})
		if err != nil || resp == nil || !strings.Contains(resp.Error, "typed config") || resp.HandleId != "" {
			t.Fatalf("malformed typed Any application refusal not proved: %v %v", resp, err)
		}
	})

	for _, scenario := range []struct {
		name          string
		withConfigDir bool
	}{
		{"direct-config", false},
		{"engine-file-config", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			cfg := map[string]any{
				"module":               "synthetic-payments",
				"amount":               `{{ index .steps "prior" "amount" }}`,
				"currency":             "usd",
				"platform_fee_percent": "5",
			}
			// Exact historical StdEngine.buildPipelineSteps injection for
			// a file-config directory; retain it through the host's real
			// adapter and Execute rather than stripping or normalizing here.
			if scenario.withConfigDir {
				cfg["_config_dir"] = root
			}
			obj, err := steps["step.payment_fee_calculate"]("synthetic-fees", cfg, app)
			if err != nil {
				t.Fatal(err)
			}
			step, ok := obj.(*RemoteStep)
			if !ok {
				t.Fatal("old factory did not construct its real RemoteStep")
			}
			defer func() {
				if err := step.Destroy(); err != nil {
					t.Errorf("destroy step: %v", err)
				}
			}()
			pc := module.NewPipelineContext(map[string]any{}, nil)
			pc.StepOutputs["prior"] = map[string]any{"amount": "2500"}
			got, err := step.Execute(ctx, pc)
			if err != nil {
				t.Fatalf("real old typed execute: %v", err)
			}
			want := map[string]any{
				"contribution_amount": "2272",
				"processing_fee":      "103",
				"platform_fee":        "125",
				"total_charge":        "2500",
			}
			// Protojson encodes int64 fields as decimal strings. The old
			// actual adapter preserves that representation.
			if got == nil || got.Stop || !reflect.DeepEqual(got.Output, want) {
				t.Fatalf("unexpected typed fee output: %v", got)
			}
		})
	}
}
