#!/usr/bin/env bash
# Offline contract check. No release tools, real plugin manifest or download.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
ci="$root/.github/workflows/ci.yml"
release="$root/.github/workflows/release.yml"
setup=GoCodeAlone/setup-wfctl@2e0915cc52dc050bd004dd2116ee151f5c243de7
base="\${{ runner.temp }}/wfctl-\${{ github.run_id }}-\${{ github.run_attempt }}-\${{ github.job }}"
linux_x64=6b2e95aad70f6acc9ed9feccde955a4496515c95a83a463f6546a015660bd8b4
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"

# Bind each tool version to its own installation, digest and actual consumer.
check_setup() {
  local file=$1 role=$2 version=$3 sha=$4 uses=$5
  local key="WFCTL_${role}_VERSION"
  local expr="\${{ env.$key }}"
  [[ "$(awk -v key="$key:" '$1 == key { print $2 }' "$file")" == "$version" ]]
  grep -A6 -F "uses: $setup " "$file" > stanzas
  grep -A4 -Fx "          version: $expr" stanzas > settings
  grep -Fxq "          install-dir: $base-$expr" settings
  grep -Fxq "          expected-sha256: $sha" settings
  grep -Fxq "          use-cache: 'false'" settings
  grep -Fxq '          skip-update: true' settings
  [[ "$(grep -Fc "$base-$expr/wfctl" "$file")" == "$uses" ]]
}
check_setup "$ci" VALIDATE v0.51.2 817521c665fd1e721f0e129df2aad6189da53c10dcd84b755f1c6430079a2974 1
check_setup "$release" PREPARE v0.20.1 "$linux_x64" 1
grep -Fxq "          WFCTL_PREPARE_BIN: $base-\${{ env.WFCTL_PREPARE_VERSION }}/wfctl" "$release"
validate="\"$base-\${{ env.WFCTL_VALIDATE_VERSION }}/wfctl\""
# The modern publish verifier is independently pinned; the legacy validator
# must still use the exact older setup and binary above.
publish_setup=GoCodeAlone/setup-wfctl@4e13a33aa45854f7f457847b02c6ee86e1e51ea0
publish_sha=a0cb54574ef42b6beed88f2b70fb9cb01bd29f8579b0bb6e44b49d626051b8a4
grep -Fxq "      WFCTL_SHA256: $publish_sha" "$release"
grep -A6 -F "uses: $publish_setup " "$release" > publish-settings
grep -Fxq '          version: v0.104.0' publish-settings
grep -Fxq '          install-dir: ${{ runner.temp }}/payments-wfctl-${{ github.run_id }}-${{ github.run_attempt }}' publish-settings
grep -Fxq '          expected-sha256: ${{ env.WFCTL_SHA256 }}' publish-settings
grep -Fxq "          use-cache: 'false'" publish-settings
grep -Fxq '          skip-update: true' publish-settings
[[ "$(grep -Fxc '          WFCTL_BIN="$RUNNER_TEMP/payments-wfctl-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT/wfctl"' "$release")" == 2 ]]
publish='"$WFCTL_BIN"'
tag_check="plugin validate-contract --for-publish --tag \"\$GITHUB_REF_NAME\""
grep -Fxq "          $validate plugin validate --file plugin.json --strict-contracts" "$ci"
grep -Fxq "          $publish $tag_check ." "$release"
grep -Fxq '          "$WFCTL_BIN" plugin verify-capabilities --binary "$root/$native" .' "$release"
grep -Fxq '          "$WFCTL_BIN" plugin verify-release-archives --plan dist/release-custody/plan.json . > dist/release-custody/proof.json' "$release"
grep -Fxq '          [[ -n "$native" ]]' "$release"
if grep -Fq 'gh release edit' "$release"; then
  echo 'release workflow must not publish its own draft' >&2
  exit 1
fi
grep -Fxq "          $publish $tag_check --release-dir . ." "$release"
grep -Fq 'bash scripts/goreleaser-prepare.sh {{ .Version }}' "$root/.goreleaser.yml"

mkdir bin
for tool in cp mv sed mktemp chmod; do
  ln -s "$(type -P "$tool")" "bin/$tool"
done
cat > bin/uname <<'STUB'
#!/bin/bash
case "$1" in -s) echo "$OS" ;; -m) echo "$ARCH" ;; *) exit 91 ;; esac
STUB
cat > bin/shasum <<'STUB'
#!/bin/bash
[[ ! -e plugin.json.orig ]] || exit 92
if [[ "$0" == */shasum && "$*" != '-a 256' ]]; then exit 95; fi
read -r first
[[ "$first" == '#!/bin/bash' ]] || exit 93
echo "$DIGEST  -"
STUB
ln -s shasum bin/sha256sum
cat > 'pinned validator' <<'STUB'
#!/bin/bash
[[ $# == 5 && "$1" == plugin && "$2" == validate && "$3" == --file &&
   "$4" == plugin.json && "$5" == --strict-contracts ]] || exit 94
[[ "$(<plugin.json)" == '{"version": "1.2.3"}' ]] || exit 96
echo "$0" >> calls
exit "$VALIDATOR_RC"
STUB
chmod +x bin/uname bin/shasum 'pinned validator'
printf '%s\n' '{"version": "0.0.0"}' > original
chmod 0644 original
# Exercise the real private mktemp creation path even under a restrictive umask.
umask 077
file_mode() { stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1"; }
check() {
  local os=$1 arch=$2 digest=$3 rc=$4 path=$5 status=0
  cp -p original plugin.json
  rm -f plugin.json.orig calls
  env -i PATH="$tmp/bin" TMPDIR="$tmp" OS="$os" ARCH="$arch" DIGEST="$digest" VALIDATOR_RC="${6:-0}" \
    WFCTL_PREPARE_BIN="$path" /bin/bash "$root/scripts/goreleaser-prepare.sh" 1.2.3 || status=$?
  [[ "$status" == "$rc" ]]
  [[ "$(file_mode plugin.json)" == 644 ]] || { echo 'public release metadata mode must be 0644' >&2; exit 1; }
  if [[ "$rc" == 1 ]]; then
    [[ ! -e calls && ! -e plugin.json.orig ]]
  else
    [[ "$(cat calls)" == "$tmp/pinned validator" ]]
  fi
  if [[ "$rc" == 0 ]]; then
    grep -Fxq '{"version": "1.2.3"}' plugin.json
  else
    cmp original plugin.json
  fi
}
validator="$tmp/pinned validator"
check Linux x86_64 "$linux_x64" 0 "$validator"
check Linux aarch64 ab8ba86734ea4fe10433f401793b88ccc7e07a464436a6c4c9d2fd691133ff74 0 "$validator"
rm bin/sha256sum
check Darwin x86_64 71993dba17c84a03980cd8db83f401d2da437ac8b8705c39e61c004c5789c84c 0 "$validator"
check Darwin arm64 a843538ad972b94390a6b7feb37a09986a813d540e0bee565f6e0c717d6ee48b 0 "$validator"
check Linux x86_64 "$linux_x64" 42 "$validator" 42
check Linux x86_64 "$linux_x64" 1 ""
check Linux x86_64 "$linux_x64" 1 'pinned validator'
check Linux x86_64 "$linux_x64" 1 "$tmp/missing"
check Linux aarch64 "$linux_x64" 1 "$validator"
check Linux riscv64 "$linux_x64" 1 "$validator"
check Linux x86_64 "" 1 "$validator"
ln -s "$validator" validator-link
check Linux x86_64 "$linux_x64" 1 "$tmp/validator-link"
chmod a-x "$validator"
check Linux x86_64 "$linux_x64" 1 "$validator"
