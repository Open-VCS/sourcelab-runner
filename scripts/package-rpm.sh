#!/usr/bin/env bash
# Repackage the checked Linux tar bundle without modifying either executable.
set -euo pipefail
export LC_ALL=C

fail() { printf 'package-rpm: %s\n' "$*" >&2; exit 1; }
[[ $# == 2 ]] || fail 'usage: package-rpm.sh <amd64|arm64> <bundle-directory>'
arch="$1"
case "$arch" in
    amd64) rpm_arch=x86_64 ;;
    arm64) rpm_arch=aarch64 ;;
    *) fail 'supported Linux architectures: amd64 and arm64' ;;
esac
dir="$(cd -- "$2" && pwd -P)"
archive="sourcelab-runner-linux-$arch.tar.gz"
version="${SOURCELAB_RUNNER_PACKAGE_VERSION:-0.0.0~dev}"
# RPM uses a hyphen between the version and package release.
version="${version//-/.}"
[[ "$version" =~ ^[0-9][0-9A-Za-z.+~]{0,127}$ ]] || fail 'invalid RPM version'
name="sourcelab-runner-$version-1.$rpm_arch.rpm"
for file in "$name" "$name.sha256"; do
    [[ ! -e "$dir/$file" && ! -L "$dir/$file" ]] || fail "output already exists: $file"
done
read -r sha _ < "$dir/$archive.sha256"
[[ "$sha" =~ ^[0-9a-f]{64}$ ]] || fail 'invalid bundle SHA-256'
(cd "$dir" && printf '%s  %s\n' "$sha" "$archive" | sha256sum --check --strict)

work="$(mktemp -d)"
publish="$(mktemp -d "$dir/.runner-rpm-$arch.XXXXXXXX")"
trap 'rm -rf -- "$work" "$publish"' EXIT
trap 'exit 1' HUP INT TERM
mkdir -p "$work"/{bundle,payload,rpm/SOURCES}
tar -xzf "$dir/$archive" -C "$work/bundle"
(cd "$work/bundle" && sha256sum --check --strict --quiet SHA256SUMS)
b="$work/bundle"
p="$work/payload"
doc="$p/usr/share/doc/sourcelab-runner"
license="$p/usr/share/licenses/sourcelab-runner"
mkdir -p "$p/usr/bin" "$p/usr/lib/sourcelab-runner" "$p/usr/lib/systemd/system" "$doc" "$license/lore"
install -m 0755 "$b/bin/sourcelab-runner" "$p/usr/bin/"
install -m 0755 "$b/bin/lore" "$p/usr/lib/sourcelab-runner/"
install -m 0644 "$b/"runner{,.shared,.kubernetes}.example.toml "$doc/"
install -m 0644 "$b/"sourcelab-runner{,-shared,-kubernetes}.service "$p/usr/lib/systemd/system/"
install -m 0644 "$b/LICENSE" "$license/"
install -m 0644 "$b/licenses/lore/"{LICENSE.txt,THIRD-PARTY-NOTICES.txt} "$license/lore/"
tar -C "$p" --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner -cf "$work/rpm/SOURCES/runner-rpm-payload.tar" usr

cat > "$work/runner.spec" <<'SPEC'
# These are already-built, checksum-verified release executables. Do not
# strip them or apply host distro byte rewriting during RPM packaging.
%global debug_package %{nil}
%global __os_install_post %{nil}
Name: sourcelab-runner
Version: %{runner_version}
Release: 1
Summary: Standalone SourceLab CI job worker
License: GPL-3.0 AND MIT
URL: https://github.com/Open-VCS/sourcelab-runner
Source0: runner-rpm-payload.tar
Requires: glibc >= 2.39
Requires: libgcc
Requires: ca-certificates
AutoReqProv: no

%description
Standalone SourceLab Runner with the matching official Lore CLI. Requires
an operator-configured Docker daemon or admitted Kubernetes executor.
No service starts on install.

%install
mkdir -p "%{buildroot}"
tar --no-same-owner -xf "%{SOURCE0}" -C "%{buildroot}"

%files
/usr/bin/sourcelab-runner
%dir /usr/lib/sourcelab-runner
/usr/lib/sourcelab-runner/lore
/usr/lib/systemd/system/sourcelab-runner.service
/usr/lib/systemd/system/sourcelab-runner-shared.service
/usr/lib/systemd/system/sourcelab-runner-kubernetes.service
%dir /usr/share/doc/sourcelab-runner
%doc /usr/share/doc/sourcelab-runner/runner.example.toml
%doc /usr/share/doc/sourcelab-runner/runner.shared.example.toml
%doc /usr/share/doc/sourcelab-runner/runner.kubernetes.example.toml
%license /usr/share/licenses/sourcelab-runner
SPEC

rpmbuild -bb --target "$rpm_arch"     --define "_topdir $work/rpm" --define "runner_version $version" "$work/runner.spec"
install -m 0644 "$work/rpm/RPMS/$rpm_arch/$name" "$publish/$name"
(cd "$publish" && sha256sum "$name" > "$name.sha256")
ln -T -- "$publish/$name" "$dir/$name"
if ! ln -T -- "$publish/$name.sha256" "$dir/$name.sha256"; then
    rm -f -- "$dir/$name"
    fail "could not publish $name.sha256"
fi
cat -- "$dir/$name.sha256"
