# Install SourceLab Runner

For a dedicated Windows AMD64 runner, use the [Windows ZIP setup and upgrade guide](Docs/WINDOWS_RUNNER.md).

On Linux, use [the Fedora RPM](#fedora-rpm) or the Debian package below. Both bundle the official Lore CLI.

On Ubuntu 24.04+ with Docker already running, install **one Runner
package** with the official Lore CLI included. No Go, separate Lore install,
second Docker daemon, webhooks or inbound runner port are needed. Other
Debian-based hosts need glibc 2.39 or newer.

## 1. Install the package

Download the `sourcelab-runner_<version>_arm64.deb` and its matching
`.sha256` from [Runner releases](https://github.com/Open-VCS/sourcelab-runner/releases).
Use `arm64` on Oracle ARM or `amd64` on Intel/AMD. Stable releases are numbered
`vMAJOR.MINOR.PATCH`. The Windows ZIP and Linux tarballs use fixed asset names;
the release tag in the download URL selects the version. Successful
[Runner CI runs](https://github.com/Open-VCS/sourcelab-runner/actions) on
`main` provide development previews, not stable releases.

In the download directory, with one matching package per architecture:

```sh
arch=$(dpkg --print-architecture)
set -- sourcelab-runner_*_"$arch".deb
sha256sum -c "$1.sha256" && sudo apt install "./$1"
```

For upgrades, install the newer `.deb` the same way, then restart **Runner
only**. The package does not touch your settings, tokens, or Docker service.
Other compatible Linux setups can use the [tarball or source install](INSTALL_REFERENCE.md).

Starting with packages built after v0.1.0, run `sourcelab-runner --version`
(`sourcelab-runner.exe --version` on Windows) before registration to see the
installed Runner version. A plain source build reports `development`.

## 2. Register and configure

In SourceLab, open **Administration → Runners**, a team's **Runners** panel,
or **Repository settings → Runners**. Register a Docker worker with the
host's architecture and any tags you want to require. Repositories must
explicitly enable instance and team runners before they can claim jobs.

```sh
sudo sourcelab-runner setup --shared
sudoedit /etc/sourcelab-runner/shared.toml
sudoedit /etc/sourcelab-runner/shared-runner-token
```

Enter the SourceLab HTTPS URL and native Lore origin, without a repo path.
On the same host, use `lore://127.0.0.1:41337`; remotely use `lores://`.
Put the one-time registration token in the private token file. Do not
supply a personal Lore token. Setup keeps these files root-only and the
packaged service reads private copies.

## 3. Start and verify

[Authorise only the shared Runner service for the Docker socket](INSTALL_REFERENCE.md#service-credentials-and-docker-access).
Preload the exact pinned image in the configured Docker daemon.

```sh
sudo systemctl enable --now sourcelab-runner-shared.service
```

Queue a tagged smoke job in **Repository → Pipelines** against a revision
containing `.sourcelab-ci.yml`. The job cannot access the network; bake its
dependencies into the pinned image. Restart only the Runner after editing
its config or rotating the token.

For Kubernetes, use the same package with the separate
[isolated Kubernetes setup](KUBERNETES-EXECUTOR-SETUP.md).
The [installation reference](INSTALL_REFERENCE.md) covers the existing
repository-only/legacy workflow.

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
