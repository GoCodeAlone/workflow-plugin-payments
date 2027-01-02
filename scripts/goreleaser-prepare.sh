#!/usr/bin/env bash
# goreleaser-prepare.sh <version>
# Stamps the release version into plugin.json and validates strict contracts.
# The GoReleaser before hook inherits WFCTL_PREPARE_BIN from its caller.
set -euo pipefail

VERSION="${1:?usage: goreleaser-prepare.sh <version>}"

# Verify the original v0.20.1 release file before touching plugin.json.
validator=${WFCTL_PREPARE_BIN:-}
if [[ "$validator" != /* || ! -f "$validator" || ! -x "$validator" || -L "$validator" ]]; then
  echo "Set WFCTL_PREPARE_BIN to the absolute path of an executable wfctl v0.20.1 release file." >&2
  exit 1
fi
case "$(uname -s)/$(uname -m)" in
  Linux/x86_64)  expected=6b2e95aad70f6acc9ed9feccde955a4496515c95a83a463f6546a015660bd8b4 ;;
  Linux/aarch64) expected=ab8ba86734ea4fe10433f401793b88ccc7e07a464436a6c4c9d2fd691133ff74 ;;
  Darwin/x86_64) expected=71993dba17c84a03980cd8db83f401d2da437ac8b8705c39e61c004c5789c84c ;;
  Darwin/arm64)  expected=a843538ad972b94390a6b7feb37a09986a813d540e0bee565f6e0c717d6ee48b ;;
  *) echo "Unsupported wfctl v0.20.1 preparation platform" >&2; exit 1 ;;
esac
if command -v sha256sum >/dev/null; then
  digest=$(sha256sum < "$validator")
else
  digest=$(shasum -a 256 < "$validator")
fi
if [[ "${digest%% *}" != "$expected" ]]; then
  echo "Expected the pinned wfctl v0.20.1 release for this platform" >&2
  exit 1
fi

cp -p plugin.json plugin.json.orig
cleanup() { mv plugin.json.orig plugin.json; }
trap cleanup ERR

# Stamp public release metadata, retaining its declared archive member mode.
# mktemp is private at birth; set 0644 only after successful writing.
tmp=$(mktemp)
sed "s/\"version\": \".*\"/\"version\": \"${VERSION}\"/" plugin.json > "$tmp"
chmod 0644 "$tmp"
mv "$tmp" plugin.json

# Update download URLs.
tmp=$(mktemp)
sed "s|releases/download/v[^/]*/|releases/download/v${VERSION}/|g" plugin.json > "$tmp"
chmod 0644 "$tmp"
mv "$tmp" plugin.json

# Validate stamped manifest against strict contracts.
"$validator" plugin validate --file plugin.json --strict-contracts
