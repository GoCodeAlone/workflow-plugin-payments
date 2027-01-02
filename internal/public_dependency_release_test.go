package internal

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// All resolved first-party Go modules are public. Keep publication and
// release-asset credentials confined to their existing scoped steps.
func TestPublicDependencyReleaseCredentials(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..")
	cases := []struct {
		path     string
		required []string
		counts   map[string]int
	}{
		{
			path: ".github/workflows/ci.yml",
			required: []string{
				"permissions:\n  contents: read",
				"go-version-file: go.mod",
				"- run: go test -race ./...",
				"- run: go vet ./...",
				"plugin-contracts:",
				"WFCTL_VALIDATE_VERSION: v0.51.2",
				"expected-sha256: 817521c665fd1e721f0e129df2aad6189da53c10dcd84b755f1c6430079a2974",
				"version: v0.63.2",
				"expected-sha256: 046b445cf14ba53d7b4185b43ebd20528a7c118b33dcb8a7c38cd5094e274fb0",
				"version: v0.20.1",
				"expected-sha256: 6b2e95aad70f6acc9ed9feccde955a4496515c95a83a463f6546a015660bd8b4",
				"bash scripts/goreleaser-prepare_test.sh",
				"plugin validate --file plugin.json --strict-contracts",
				"git archive --format=tar HEAD",
				`version=$(jq -er '.version | strings | select(. != "0.0.0" and test("^(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$"))' "$scratch/plugin.before")`,
				`([.downloads[] | [.os,.arch]]|unique|length)==4`,
				`[[ "$(stat -c '%a' "$work/plugin.json")" == 644 ]]`,
				"WFCTL_PREPARE_BIN=\"$PREPARE_BIN\" timeout --kill-after=5s 60s bash scripts/goreleaser-prepare.sh \"$version\"",
				"plugin validate-contract --for-publish --tag \"v$version\" --release-dir . .",
				"git diff --exit-code -- plugin.json plugin.contracts.json scripts/goreleaser-prepare.sh",
				"PAYMENTS_REAL_RELEASE_TOOLS_AND_SOURCE_PREPARE_OBSERVED_NO_TAG_NO_RELEASE",
				"if [[ \"$PREPARE_SETUP_OUTCOME\" != success || \"$legacy_version_status\" != 0 ]]; then",
			},
			counts: map[string]int{
				"persist-credentials: false": 2,
				"secrets.RELEASES_TOKEN":     0,
				"token: ''":                  2,
			},
		},
		{
			path: ".github/workflows/grpc-version-sync.yml",
			required: []string{
				"    permissions:\n      contents: read",
				"go-version-file: go.mod",
				"WORKFLOW_VERSION=$(go list -m -f '{{.Version}}' github.com/GoCodeAlone/workflow)",
				"GH_TOKEN: ${{ secrets.RELEASES_TOKEN || secrets.GITHUB_TOKEN }}",
				"gh release download \"${WORKFLOW_VERSION}\"",
				"--repo GoCodeAlone/workflow",
				"--pattern grpc-versions.txt",
				"--output workflow-grpc-versions.txt",
				"PLUGIN_GRPC=$(go list -m -f '{{.Version}}' google.golang.org/grpc)",
				"WORKFLOW_GRPC=$(grep '^grpc=' workflow-grpc-versions.txt | cut -d= -f2)",
				"if [ \"${PLUGIN_GRPC}\" != \"${WORKFLOW_GRPC}\" ]; then",
				"exit 1",
			},
			counts: map[string]int{
				"persist-credentials: false": 1,
				"secrets.RELEASES_TOKEN":     1,
				"GH_TOKEN:":                  1,
			},
		},
		{
			path: ".github/workflows/release.yml",
			required: []string{
				"permissions:\n  contents: read",
				"fetch-depth: 0",
				"go-version-file: go.mod",
				"WFCTL_PREPARE_VERSION: v0.20.1",
				"expected-sha256: 6b2e95aad70f6acc9ed9feccde955a4496515c95a83a463f6546a015660bd8b4",
				"GoCodeAlone/setup-wfctl@4e13a33aa45854f7f457847b02c6ee86e1e51ea0",
				"version: v0.104.0",
				"a0cb54574ef42b6beed88f2b70fb9cb01bd29f8579b0bb6e44b49d626051b8a4",
				"goreleaser/goreleaser-action@5daf1e915a5f0af01ddbcd89a43b8061ff4f1a89",
				"version: '2.20.7'",
				"plugin validate-contract --for-publish --tag \"$GITHUB_REF_NAME\" .",
				"args: release --clean",
				"WFCTL_PREPARE_BIN: ${{ runner.temp }}/wfctl-${{ github.run_id }}-${{ github.run_attempt }}-${{ github.job }}-${{ env.WFCTL_PREPARE_VERSION }}/wfctl",
				"GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}",
				"plugin verify-capabilities --binary \"$root/$native\" .",
				"plugin validate-contract --for-publish --tag \"$GITHUB_REF_NAME\" --release-dir . .",
				"plugin verify-release-archives --plan",
				"[[ -n \"$native\" ]]",
				"if: github.event_name == 'push'",
				"types: [published]",
				"github.event_name == 'release'",
				".immutable==true",
				"Qualified draft observed; publication requires independent exact asset readback.",
				"token: ${{ secrets.repo_dispatch_token }}",
				"repository: GoCodeAlone/workflow-registry",
				"event-type: plugin-release",
				"\"plugin\": \"workflow-plugin-payments\"",
			},
			counts: map[string]int{
				"persist-credentials: false":   1,
				"secrets.GITHUB_TOKEN":         1,
				"secrets.RELEASES_TOKEN":       0,
				"secrets.repo_dispatch_token":  1,
				"gh release edit":              0,
				"skipping verify-capabilities": 0,
				"~> v2":                        0,
				"draft: false":                 0,
				"repos.updateRelease":          0,
				"tar -x":                       0,
			},
		},
		{
			path: ".github/workflows/workflow-compat.yml",
			required: []string{
				"permissions:\n  contents: read",
				"go-version-file: go.mod",
				"GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}",
				"gh api repos/GoCodeAlone/workflow/releases/latest --jq '.tag_name'",
				"gh release download \"$TAG\"",
				"--repo GoCodeAlone/workflow",
				"--pattern 'wfctl-linux-amd64'",
				"go build -o data/plugins/workflow-plugin-payments/workflow-plugin-payments",
				"wfctl validate --plugin-dir data/plugins --strict example/compat-check.yaml",
				"cron: '0 6 * * *'",
			},
			counts: map[string]int{
				"persist-credentials: false": 1,
				"GH_TOKEN:":                  2,
				"secrets.RELEASES_TOKEN":     0,
			},
		},
		{
			path: ".goreleaser.yml",
			required: []string{
				"bash scripts/goreleaser-prepare.sh {{ .Version }}",
				"main: ./cmd/workflow-plugin-payments",
				"- CGO_ENABLED=0",
				"- linux",
				"- darwin",
				"- amd64",
				"- arm64",
				"- plugin.json",
				"- plugin.contracts.json",
				"- LICENSE",
				"name_template: \"checksums.txt\"",
				"draft: true",
				"owner: GoCodeAlone",
				"name: workflow-plugin-payments",
			},
		},
		{
			path: "Makefile",
			required: []string{
				"\tgo build $(LDFLAGS) -o bin/$(BINARY_NAME) ./cmd/$(BINARY_NAME)",
				"\tgo test ./... -v -race",
				"PLATFORMS = linux/amd64 linux/arm64 darwin/amd64 darwin/arm64",
				"CGO_ENABLED=0 GOOS=$${os} GOARCH=$${arch} \\",
				"\t\t\tgo build $(LDFLAGS) -o $${output} ./cmd/$(BINARY_NAME)",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(tc.path)))
			if err != nil {
				t.Fatal(err)
			}
			content := string(raw)
			if tc.path == ".github/workflows/release.yml" {
				jobEnv := strings.Index(content, "\n    env:\n")
				jobSteps := strings.Index(content, "\n    steps:\n")
				if jobEnv < 0 || jobSteps <= jobEnv || regexp.MustCompile(`(?i)\$\{\{\s*runner(?:\.|\[)`).MatchString(content[jobEnv:jobSteps]) {
					t.Error("job environment must not depend on runner context")
				}
				if strings.Count(content, `WFCTL_BIN="$RUNNER_TEMP/payments-wfctl-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT/wfctl"`) != 2 {
					t.Error("verifier consumers must use the exact installed runtime path")
				}
			}
			for _, violation := range publicDependencyCredentialViolations(content) {
				t.Errorf("public Go dependency fetch must not use %s", violation)
			}
			for _, required := range tc.required {
				if !strings.Contains(content, required) {
					t.Errorf("existing qualification or release contract missing %q", required)
				}
			}
			for marker, want := range tc.counts {
				if got := strings.Count(content, marker); got != want {
					t.Errorf("scoped marker %q count = %d, want %d", marker, got, want)
				}
			}
		})
	}
}

func TestPublicDependencyCredentialViolations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		want    int
	}{
		{"public", "permissions: contents: read\nrun: go test ./...", 0},
		{"asset-download", "GH_TOKEN: ${{ secrets.RELEASES_TOKEN || secrets.GITHUB_TOKEN }}", 0},
		{"scoped-publish", "GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}", 0},
		{"registry-notify", "token: ${{ secrets.repo_dispatch_token }}", 0},
		{"canonical-empty", "      GOPRIVATE: ''\n      GONOPROXY: 'none'\n      GONOSUMDB: 'none'", 0},
		{"mixed-private", "      GOPRIVATE: ''\nGOPRIVATE=github.com/GoCodeAlone/* go build", 1},
		{"mixed-sumdb", "      GONOSUMDB: 'none'\nGONOSUMDB: github.com/GoCodeAlone/*", 1},
		{"mixed-proxy", "      GONOPROXY: 'none'\nGONOPROXY: github.com/GoCodeAlone/*", 1},
		{"private", "GOPRIVATE: github.com/GoCodeAlone/*", 1},
		{"sumdb", "GONOSUMDB: github.com/GoCodeAlone/*", 1},
		{"sumcheck", "GONOSUMCHECK: github.com/GoCodeAlone/*", 1},
		{"proxy", "GONOPROXY: github.com/GoCodeAlone/*", 1},
		{"global-rewrite", "git config --global url.credential.insteadOf https://github.com/", 1},
		{"build-env", "GOPRIVATE=github.com/GoCodeAlone/* go build", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := len(publicDependencyCredentialViolations(tc.content)); got != tc.want {
				t.Fatalf("violations = %d, want %d", got, tc.want)
			}
		})
	}
}

func publicDependencyCredentialViolations(content string) []string {
	// Exact canonical safe public-fetch settings are not a private bypass.
	// Ignore only entire lines; mixed lines and other occurrences remain visible.
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		switch line {
		case "      GOPRIVATE: ''", "      GONOPROXY: 'none'", "      GONOSUMDB: 'none'":
			lines[i] = ""
		}
	}
	content = strings.ToLower(strings.Join(lines, "\n"))
	var violations []string
	for _, name := range []string{"goprivate", "gonosumdb", "gonosumcheck", "gonoproxy", "insteadof"} {
		if strings.Contains(content, name) {
			violations = append(violations, name)
		}
	}
	return violations
}
