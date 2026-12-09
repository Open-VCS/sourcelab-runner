# Install SourceLab Runner

Use [the Fedora RPM](#fedora-rpm) or the Debian package below. Both bundle the official Lore CLI.

On Ubuntu 24.04+ with Docker already running, install **one Runner
package** with the official Lore CLI included. No Go, separate Lore install,
second Docker daemon, webhooks or inbound runner port are needed. Other
Debian-based hosts need glibc 2.39 or newer.

## 1. Install the package

Download the `sourcelab-runner_<version>_arm64.deb` and its matching
`.sha256` from [Runner releases](https://github.com/Open-VCS/sourcelab-runner/releases).
Use `arm64` on Oracle ARM or `amd64` on Intel/AMD. Before the first
tagged release, use the package from a successful
[Runner CI run](https://github.com/Open-VCS/sourcelab-runner/actions).

In the download directory, with one matching package per architecture:

```sh
arch=$(dpkg --print-architecture)
set -- sourcelab-runner_*_"$arch".deb
sha256sum -c "$1.sha256" && sudo apt install "./$1"
```

For upgrades, install the newer `.deb` the same way, then restart **Runner
only**. The package does not touch your settings, tokens, or Docker service.
Other compatible Linux setups can use the [tarball or source install](INSTALL_REFERENCE.md).

## 2. Register and configure

```sh
group=$(id -gn)
config=/etc/sourcelab-runner/runner.toml
sudo test -d /etc/sourcelab-runner ||
  sudo install -d -m 0750 -o root -g "$group" /etc/sourcelab-runner
sudo test -d /var/lib/sourcelab-runner ||
  sudo install -d -m 0700 -o "$(id -un)" -g "$group" /var/lib/sourcelab-runner
sudo test -e "$config" ||
  sudo install -m 0640 -o root -g "$group" /usr/share/doc/sourcelab-runner/runner.example.toml "$config"
```

1. Open **Repository settings → Revision status → SourceLab runners**.
   Register a trusted branch with a check name like `ci/smoke`.
2. Save the runner token and a separate **read-only Lore token** as
   `/etc/sourcelab-runner/runner-token` and `/etc/sourcelab-runner/lore-token`,
   owned by the runner account with mode `0600`.
3. Run `sudoedit /etc/sourcelab-runner/runner.toml` and enter both repo IDs and
   the forge's HTTPS URL. For same-host plaintext Lore use
   `lore://127.0.0.1:41337/<actual-repo-path>`. A remote worker uses
   `lores://`. If your forge uses a private CA, set `ca_file`.

Use an account already authorised for your Docker socket. A rootful
socket grants host-level control to that account, but jobs do not receive
it or the tokens. On the forge host, leave contributor PR builds off.

## 3. Start and verify

Pull the pinned smoke-test image once, then start the runner:

```sh
docker --host unix:///var/run/docker.sock pull \
  docker.io/library/debian@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
sourcelab-runner
```

Runner reads `/etc/sourcelab-runner/runner.toml` by default. Existing installs
can keep a different config path with `-config`. For rootless Docker, use its
socket in both the config and pull command. In SourceLab, confirm `ci/smoke` passes in **View jobs**, then
switch to your real build image and command or
[repository YAML](README.md#opt-in-to-a-repository-pipeline). Jobs have no
network; preload project dependencies in the image.

## Fedora RPM

From the same release or successful CI bundle, download the `x86_64` or
`aarch64` RPM and its matching `.sha256`. In the download directory,
with one matching package for your architecture:

```sh
arch=$(uname -m)
set -- sourcelab-runner-*."$arch".rpm
sha256sum -c "$1.sha256" && sudo dnf install "./$1"
```

Continue with [registration](#2-register-and-configure). The same command
updates to a newer package without changing your config or tokens. Restart
Runner after updating. Existing Docker is still required; the package
doesn't set up Docker or start a service.

[Reference: systemd, rootless Docker, tarballs and troubleshooting](INSTALL_REFERENCE.md)
