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
sudo /usr/bin/sourcelab-runner setup
```

Setup creates root-only config and token files without replacing existing
files. The packaged systemd service gives Runner private, read-only copies
when it starts. No login group is used.

1. Open **Repository settings → Revision status → SourceLab runners**.
   Register a trusted branch with a check name like `ci/smoke`.
2. Put the runner token and a separate **read-only Lore token** in the
   private files `/etc/sourcelab-runner/runner-token` and
   `/etc/sourcelab-runner/lore-token`. Don't paste tokens into a shell command.
3. Run `sudoedit /etc/sourcelab-runner/runner.toml` and enter both repo IDs and
   the forge's HTTPS URL. For same-host plaintext Lore use
   `lore://127.0.0.1:41337/<actual-repo-path>`. A remote worker uses
   `lores://`. For a private CA, see the [service reference](INSTALL_REFERENCE.md#service-credentials-and-docker-access).

## 3. Start and verify

[Authorise only the Runner service for the existing Docker socket](INSTALL_REFERENCE.md#service-credentials-and-docker-access).
Do not enable contributor PR builds on a shared forge host.

```sh
sudo docker pull docker.io/library/debian@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
sudo systemctl daemon-reload
sudo systemctl enable --now sourcelab-runner.service
```

In SourceLab, confirm `ci/smoke` passes in **View jobs**. Then switch to your
real build image and command or [repository YAML](README.md#opt-in-to-a-repository-pipeline).
Jobs cannot download dependencies; prepare them in the image. Restart only
Runner after editing settings or rotating tokens.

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
