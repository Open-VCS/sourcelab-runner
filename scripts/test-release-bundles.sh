#!/usr/bin/env bash
set -euo pipefail
verify="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/verify-release-bundles.sh"
temp="$(mktemp -d)"
trap 'rm -rf -- "$temp"' EXIT
mkdir "$temp/assets"
cd -- "$temp/assets"

make_assets() {
  local file version=$1
  rm -f -- ./* ./.unexpected
  for file in sourcelab-runner-linux-{amd64,arm64}.tar.gz \
    sourcelab-runner_"${version}"_{amd64,arm64}.deb \
    sourcelab-runner-"${version}"-1.{x86_64,aarch64}.rpm \
    sourcelab-runner-windows-amd64.zip; do
    printf 'fixture payload for %s\n' "$file" >"$file"
    sha256sum -- "$file" >"$file.sha256"
  done
}

must_fail() {
  local expected=$1 tag=${2:-v0.1.0}
  if bash "$verify" "$tag" "$PWD" >"$temp/error" 2>&1; then
    printf 'Unexpected success for: %s\n' "$expected" >&2
    exit 1
  fi
  grep -Fq -- "$expected" "$temp/error"
}

make_assets 0.1.0
bash "$verify" v0.1.0 "$PWD"
rm sourcelab-runner-windows-amd64.zip
must_fail 'missing or unverified asset: sourcelab-runner-windows-amd64.zip'
make_assets 0.1.0
rm sourcelab-runner-linux-arm64.tar.gz
must_fail 'missing or unverified asset: sourcelab-runner-linux-arm64.tar.gz'
make_assets 0.1.0
printf 'corrupt\n' >> sourcelab-runner-windows-amd64.zip
must_fail 'checksum or checksum filename does not match: sourcelab-runner-windows-amd64.zip'
make_assets 0.1.0
sed -i 's/sourcelab-runner-windows-amd64.zip/another.zip/' sourcelab-runner-windows-amd64.zip.sha256
must_fail 'checksum or checksum filename does not match: sourcelab-runner-windows-amd64.zip'
make_assets 0.1.0
touch .unexpected
must_fail 'unexpected release assets'
make_assets 0.1.0
rm sourcelab-runner-windows-amd64.zip.sha256
must_fail 'missing checksum: sourcelab-runner-windows-amd64.zip.sha256'
make_assets 0.1.0
mv sourcelab-runner-windows-amd64.zip "$temp/zip"
ln -s "$temp/zip" sourcelab-runner-windows-amd64.zip
must_fail 'missing or unverified asset: sourcelab-runner-windows-amd64.zip'
make_assets 0.1.0~rc.1
bash "$verify" v0.1.0-rc.1 "$PWD"
must_fail 'Expected a vMAJOR.MINOR.PATCH tag' vx
must_fail 'Expected a vMAJOR.MINOR.PATCH tag' v00.1.0
must_fail 'Numeric prerelease identifiers cannot have leading zeros.' v0.1.0-rc.01
must_fail 'Expected a vMAJOR.MINOR.PATCH tag' v0.1.0+build
echo 'Release bundle verification: 13 cases passed.'
