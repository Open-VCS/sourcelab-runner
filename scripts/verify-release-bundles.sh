#!/usr/bin/env bash
# Fail closed on missing, extra, damaged, or wrong-version release assets.
set -euo pipefail
fail() { printf 'Runner release: %s\n' "$*" >&2; exit 1; }
[[ $# == 2 ]] || fail 'usage: verify-release-bundles.sh <version-tag> <bundle-directory>'
version_script="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/runner-package-version.sh"
version=$(bash "$version_script" "$1")
cd -- "$2"
shopt -s nullglob dotglob
rpm_version=${version//-/.}
files=(
  sourcelab-runner-linux-amd64.tar.gz
  sourcelab-runner-linux-arm64.tar.gz
  "sourcelab-runner_${version}_amd64.deb"
  "sourcelab-runner_${version}_arm64.deb"
  "sourcelab-runner-${rpm_version}-1.x86_64.rpm"
  "sourcelab-runner-${rpm_version}-1.aarch64.rpm"
  sourcelab-runner-windows-amd64.zip
)
for file in "${files[@]}"; do
  [[ -f "$file" && ! -L "$file" && -s "$file" ]] || fail "missing or unverified asset: $file"
  [[ -f "$file.sha256" && ! -L "$file.sha256" ]] || fail "missing checksum: $file.sha256"
  if ! sha256sum -- "$file" | cmp -s - "$file.sha256"; then
    fail "checksum or checksum filename does not match: $file"
  fi
done
entries=(*)
(( ${#entries[@]} == 2 * ${#files[@]} )) || fail 'unexpected release assets'
printf '%s\n' 'Verified Linux AMD64/ARM64 and Windows AMD64 release bundles.'
