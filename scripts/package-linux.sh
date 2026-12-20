#!/usr/bin/env bash
# Produce checked tar and Debian release/CI bundles from the Runner checkout and stock Lore.
set -euo pipefail
export LC_ALL=C

fail() { printf 'package-linux: %s\n' "$*" >&2; exit 1; }

if [[ $# -lt 2 || $# -gt 3 ]]; then
    printf 'Usage: %s <amd64|arm64> <output-directory> [staged-official-lore-archive]\n' "$0" >&2
    exit 2
fi
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
arch="$1"
case "$arch" in
    amd64)
        suffix=x86_64-unknown-linux-gnu
        digest=5da5feb601b350b22e70cd3a97f5da27f70528817f363d83b2583386b2904d20
        machine='Advanced Micro Devices X86-64'
        uname_arch=x86_64
        ;;
    arm64)
        suffix=aarch64-unknown-linux-gnu
        digest=8b5bce73462951e9648fc10f22a2de874ba0ec4cce6ef70d92ca7c9696ac7644
        machine=AArch64
        uname_arch=aarch64
        ;;
    *) fail 'supported Linux architectures: amd64 and arm64' ;;
esac
version="$(<"$root/internal/runner/lore.version")"
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail 'invalid pinned Lore release'
asset="lore-v$version-$suffix.tar.gz"
filename="sourcelab-runner-linux-$arch.tar.gz"
package_version="${SOURCELAB_RUNNER_PACKAGE_VERSION:-0.0.0~dev}"
[[ "$package_version" =~ ^[0-9][0-9A-Za-z.+~-]{0,127}$ ]] &&
    dpkg --validate-version "$package_version" || fail 'invalid Debian package version'
debname="sourcelab-runner_${package_version}_$arch.deb"

mkdir -p -- "$2"
out="$(cd "$2" && pwd -P)"
for file in "$filename" "$filename.sha256" "$debname" "$debname.sha256"; do
    [[ ! -e "$out/$file" && ! -L "$out/$file" ]] || fail "output already exists: $file"
done
work="$(mktemp -d)"
publish="$(mktemp -d "$out/.runner-bundle-$arch.XXXXXXXX")"
trap 'rm -rf -- "$work" "$publish"' EXIT
trap 'exit 1' HUP INT TERM

if [[ $# == 3 ]]; then
    [[ -f "$3" ]] || fail 'staged Lore archive not found'
    cp -- "$3" "$work/$asset"
else
    curl -fSsL --proto '=https' --proto-redir '=https' --retry 3 \
        --output "$work/$asset" "https://github.com/EpicGames/lore/releases/download/v$version/$asset"
fi
(cd "$work" && printf '%s  %s\n' "$digest" "$asset" | sha256sum --check --strict)

bundle="$work/bundle"
mkdir -p "$work/lore" "$bundle/bin" "$bundle/licenses/lore"
tar -xzf "$work/$asset" -C "$work/lore" ./lore ./LICENSE.txt ./THIRD-PARTY-NOTICES.txt
install -m 0755 "$work/lore/lore" "$bundle/bin/lore"
install -m 0644 "$work/lore/LICENSE.txt" "$work/lore/THIRD-PARTY-NOTICES.txt" "$bundle/licenses/lore/"
install -m 0644 "$root/LICENSE" "$root/cmd/sourcelab-runner/"runner{,.shared,.kubernetes}.example.toml \
    "$root/packaging/"sourcelab-runner{,-shared,-kubernetes}.service "$bundle/"

(
    cd "$root"
    GOTOOLCHAIN=local GOWORK=off GOFLAGS='' CGO_ENABLED=0 GOOS=linux GOARCH="$arch" \
        go build -mod=readonly -buildvcs=false -trimpath -ldflags="-s -w -X main.buildVersion=${package_version/\~/-}" -o "$bundle/bin/sourcelab-runner" ./cmd/sourcelab-runner
)
for name in lore sourcelab-runner; do
    built_machine="$(readelf -h "$bundle/bin/$name" | sed -n 's/^[[:space:]]*Machine:[[:space:]]*//p')"
    [[ "$built_machine" == "$machine" ]] || fail "$name has wrong ELF architecture: $built_machine"
done
if [[ "$(uname -s)" == Linux && "$(uname -m)" == "$uname_arch" ]]; then
    reported="$("$bundle/bin/lore" --version)"
    case "$reported" in
        "lore $version"|"lore $version+"*) ;;
        *) fail "packaged Lore does not report version $version" ;;
    esac
    "$bundle/bin/sourcelab-runner" -h
fi

(
    cd "$bundle"
    find . -type f ! -path './SHA256SUMS' -print0 | sort -z | xargs -0 -r sha256sum > SHA256SUMS
    sha256sum --check --strict --quiet SHA256SUMS
)
tar --format=ustar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner \
    -C "$bundle" -cf - LICENSE SHA256SUMS bin licenses runner{,.shared,.kubernetes}.example.toml sourcelab-runner{,-shared,-kubernetes}.service |
    gzip -n > "$publish/$filename"
gzip -t "$publish/$filename"

# No active config, tokens, maintainer scripts, or Docker package dependencies.
# apt may install the runtime libraries stock Lore requires, but cannot start
# Runner or touch the forge, an existing Docker daemon, or operator state.
deb="$work/deb"
doc="$deb/usr/share/doc/sourcelab-runner"
mkdir -p "$deb/DEBIAN" "$deb/usr/bin" "$deb/usr/lib/sourcelab-runner" "$deb/usr/lib/systemd/system" "$doc/lore"
install -m 0755 "$bundle/bin/sourcelab-runner" "$deb/usr/bin/"
install -m 0755 "$bundle/bin/lore" "$deb/usr/lib/sourcelab-runner/"
install -m 0644 "$bundle/LICENSE" "$doc/copyright"
install -m 0644 "$bundle/"runner{,.shared,.kubernetes}.example.toml "$doc/"
install -m 0644 "$bundle/"sourcelab-runner{,-shared,-kubernetes}.service "$deb/usr/lib/systemd/system/"
install -m 0644 "$bundle/licenses/lore/"{LICENSE.txt,THIRD-PARTY-NOTICES.txt} "$doc/lore/"
cat > "$deb/DEBIAN/control" <<CONTROL
Package: sourcelab-runner
Version: $package_version
Architecture: $arch
Section: devel
Priority: optional
Maintainer: Open-VCS SourceLab project
Homepage: https://github.com/Open-VCS/sourcelab-runner
Depends: libc6 (>= 2.39), libgcc-s1, ca-certificates
Description: Standalone SourceLab CI job worker
 Includes the official Lore CLI pinned by this SourceLab Runner release.
 Configure Docker or an admitted Kubernetes executor; no service starts on install.
CONTROL
SOURCE_DATE_EPOCH=0 dpkg-deb --root-owner-group -Zgzip --build "$deb" "$publish/$debname"
(cd "$publish" && sha256sum "$filename" > "$filename.sha256" && sha256sum "$debname" > "$debname.sha256")

published=()
for file in "$filename" "$filename.sha256" "$debname" "$debname.sha256"; do
    if ! ln -T -- "$publish/$file" "$out/$file"; then
        if [[ ${#published[@]} -gt 0 ]]; then rm -f -- "${published[@]}"; fi
        fail "could not publish $file"
    fi
    published+=("$out/$file")
done
cat -- "$out/$filename.sha256" "$out/$debname.sha256"
