# Runner installation reference

Start with the [package quick start](INSTALL.md). The rest of this
page is only for optional host provisioning, alternative installs and troubleshooting.

## Alternative: portable Linux tarball

Download `sourcelab-runner-linux-arm64.tar.gz` or
`sourcelab-runner-linux-amd64.tar.gz` and its matching `.sha256` from the
same release. From the download directory, verify and unpack your
architecture into a **new** directory:

```sh
archive=sourcelab-runner-linux-arm64.tar.gz  # use amd64 on Intel/AMD
sha256sum -c "$archive.sha256" &&
  mkdir -m 0700 "$HOME/sourcelab-runner" &&
  tar -xzf "$archive" -C "$HOME/sourcelab-runner"
```

Follow the quick start's registration steps, copying the unpacked
`runner.example.toml` to `/etc/sourcelab-runner/runner.toml` instead of copying
from `/usr/share/doc`. Set `lore_binary` to the absolute path of the unpacked
`bin/lore`, and run `./bin/sourcelab-runner` from the unpacked directory.

The systemd example below uses the paths from the optional source-install
walkthrough. If you installed a Debian or RPM package, use
`/usr/bin/sourcelab-runner` in `ExecStart` and your actual config path.
For the portable archive use its absolute `bin/sourcelab-runner` path.

This guide runs the worker as a separate, non-root service on the same
Ubuntu ARM64 or amd64 host as SourceLab. It uses **server jobs**, not webhooks.
The worker opens no listener. It makes outbound connections to the forge's
HTTPS API and the stock Lore endpoint, even if those endpoints are on the
same machine.

For the first installation, use a trusted test repository or branch. Keep
PR jobs off on a shared host. A rootless container reduces exposure but is
not a sufficient boundary for hostile contributors' code; move those jobs
to a dedicated VM. Nothing below requires stopping SourceLab, replacing its
Docker daemon, or sharing its volumes or Docker socket with jobs.

## 1. Check the forge and host

- Update SourceLab to a build that shows **Repository settings → Revision status
  → SourceLab runners**. You'll need repository administrator access.
- **Same-host plaintext Lore:** Keep the forge API on `https://`. If your
  native endpoint uses `lore://`, set the worker's clone URL to that scheme
  with a literal loopback IP, for example `lore://127.0.0.1:41337/team/project`.
  Keep the actual repository path. Make sure the existing native port is
  reachable from the host; a worker outside the forge container cannot use
  the forge container's internal loopback. Do not open an Internet-facing
  port just for the worker. No native TLS migration is required here.
- **Native TLS:** Use the advertised `lores://` clone URL and trust its
  certificate. Do not use a loopback hostname instead of the certificate's
  real name. For a worker on a different machine, use the
  [SourceLab TLS setup](https://github.com/Open-VCS/SourceLab/blob/Dev/Docs/DEPLOYMENT.md).
- Check host resources with `dpkg --print-architecture`, `free -h` and
  `df -h /var/lib`. CPU and memory limits below apply to each build container,
  not the host-side Lore checkout or all Docker data. Keep enough disk headroom
  for the forge; place runner state and rootless Docker data on quota-backed
  storage where possible. Use a separate VM if the host is already stretched.
- If [Docker Engine](https://docs.docker.com/engine/install/ubuntu/) is already
  installed, leave its existing service alone. Use Docker Engine **27+**.
  The examples use Docker's Ubuntu packages and `/usr/bin/docker`. Don't
  replace the running forge's Docker packaging just to follow this guide.

## 2. Install a dedicated rootless Docker service

In your administrator shell, install the rootless prerequisites from your
existing Docker package source and create the dedicated account. If the
rootless extras package is unavailable, check the [upstream rootless
installation instructions](https://docs.docker.com/engine/security/rootless/)
for your installed engine before proceeding.

```sh
sudo apt-get install uidmap dbus-user-session docker-ce-rootless-extras
sudo useradd --create-home --user-group \
  --home-dir /var/lib/sourcelab-runner --shell /bin/bash slrunner
sudo awk -F: '$1=="slrunner" && $3>=65536 {print FILENAME ": " $0}' \
  /etc/subuid /etc/subgid
```

The last command should print an allocated range in **both** files. If a
range is missing, have the host administrator allocate a free range rather
than copying one from another account. Do not add `slrunner` to the
`docker` group or point it at `/var/run/docker.sock`.

Delegate the required cgroup v2 controllers **only for this user**, and start
its own systemd user manager. The other Docker daemon is unaffected.

```sh
runner_uid=$(id -u slrunner)
sudo install -d "/etc/systemd/system/user@$runner_uid.service.d"
printf '[Service]\nDelegate=cpu cpuset io memory pids\n' | sudo tee \
  "/etc/systemd/system/user@$runner_uid.service.d/50-runner-delegation.conf" >/dev/null
sudo systemctl daemon-reload
sudo loginctl enable-linger slrunner
sudo systemctl start "user@$runner_uid.service"
```

If you are adding delegation to an already-running **dedicated** runner
user, stop that user's builds first, then restart its user manager to apply
the drop-in. Don't restart the forge's daemon.

Define this helper in the administrator shell. Run the commands prefixed
with `as_runner` in that same shell, or redefine it in a new session.

```sh
as_runner() {
  sudo -u slrunner -H env \
    XDG_RUNTIME_DIR="/run/user/$runner_uid" \
    DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$runner_uid/bus" "$@"
}
as_runner dockerd-rootless-setuptool.sh install --force
as_runner systemctl --user enable --now docker.service
runner_socket="/run/user/$runner_uid/docker.sock"
as_runner docker --host "unix://$runner_socket" info \
  --format '{{.OSType}} {{.CgroupVersion}} {{.MemoryLimit}} {{.SwapLimit}} {{.CPUCfsQuota}} {{.PidsLimit}}'
```

`--force` lets rootless Docker coexist with the existing rootful service.
The final command must print `linux 2 true true true true`. If it doesn't,
fix cgroup delegation using [Docker's rootless resource-limit
guidance](https://docs.docker.com/engine/security/rootless/tips/#limiting-resources).
Don't bypass the check or switch the worker to the forge's socket.

## 3. Install Runner and the matching official Lore CLI

Build from the Runner checkout as an unprivileged account using the
[Go toolchain](https://go.dev/doc/install) in `go.mod`, then install the
binary and create a private state directory.

```sh
git clone --branch Dev https://github.com/Open-VCS/sourcelab-runner.git
cd sourcelab-runner
go version
git rev-parse HEAD
go build -trimpath -o sourcelab-runner ./cmd/sourcelab-runner
sudo install -d -o root -g slrunner -m 0750 /Services/sourcelab-runner
sudo install -d -m 0755 /Services/sourcelab-runner/bin
sudo install -m 0755 sourcelab-runner /Services/sourcelab-runner/bin/sourcelab-runner
sudo install -d -o slrunner -g slrunner -m 0700 /var/lib/sourcelab-runner/state
sudo install -d -o root -g slrunner -m 0750 /etc/sourcelab-runner
cat internal/runner/lore.version
```

Install only the matching, unmodified [official Epic Lore
CLI](https://github.com/EpicGames/lore/releases) for your architecture.
If the SourceLab checkout pins the same version, its
[archive helper](https://github.com/Open-VCS/SourceLab/blob/Dev/scripts/lore-release-archives.sh)
downloads and verifies the pinned CLI and server digests. Run the following
**from that SourceLab checkout** with its pinned version matching the
previous command's output. Install just the CLI on the worker; it does not
start another Lore server.

```sh
arch=$(dpkg --print-architecture)
stage=$(mktemp -d)
scripts/lore-release-archives.sh download "$arch" "$stage/archives"
scripts/lore-release-archives.sh install "$arch" "$stage/archives" "$stage/bin"
sudo install -m 0755 "$stage/bin/lore" /Services/sourcelab-runner/bin/lore
/Services/sourcelab-runner/bin/lore --version
```

The helper requires `curl` and the standard archive utilities. If the pins
differ, use the matching official archive and confirm its published digest
before extraction. Never rename a different Lore release to pass the check.

## 4. Register a runner and prepare its inputs

1. In SourceLab, open **Repository settings → Revision status → SourceLab
   runners**. Register a trusted branch and a check name (for example
   `ci/smoke`). Leave **Include pull requests** off for now. Record both
   repository IDs and save the displayed runner token when it's shown.
2. Create a separate **read-only repository Lore access token** for checkout.
   Store each token in a separate private file. The following prompts read
   tokens without echoing them or putting them in shell history. These commands
   replace those files, so use them only for this registration.

```sh
for name in runner-token lore-token; do
  secret="/etc/sourcelab-runner/$name"
  sudo test -e "$secret" || sudo install -m 0600 -o slrunner -g slrunner /dev/null "$secret"
  as_runner bash -c 'umask 077; read -rsp "Paste $1: " token; printf "\n" >&2
    test -n "$token" && printf "%s\n" "$token" > "$2" && chmod 0600 "$2"' \
    _ "$name" "$secret"
done
```

3. Preload an image on the **runner's rootless socket**. Below is the
   digest-pinned Debian image used by Runner's real-Docker smoke test.
   It has the tools for a smoke check, not your project's compiler or
   dependencies. Save the printed local image ID for the TOML.

```sh
smoke_image=docker.io/library/debian@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
as_runner docker --host "unix://$runner_socket" pull "$smoke_image"
as_runner docker --host "unix://$runner_socket" image inspect --format '{{.Id}}' "$smoke_image"
printf 'Runner socket: %s\n' "$runner_socket"
```

4. Create the configuration file on first install, then edit it. The
   following guard keeps an existing file intact.

```sh
config=/etc/sourcelab-runner/runner.toml
if ! sudo test -e "$config"; then
  sudo install -o root -g slrunner -m 0640 /dev/null "$config"
fi
sudoedit "$config"
```

Replace the example URLs, IDs, image ID, and socket with your real values.
For a private deployment CA, set `ca_file` to a PEM bundle readable by
`slrunner` that trusts the forge HTTPS endpoint and the native endpoint if it uses TLS.
Keep certificate verification enabled.

```toml
trigger = "server_jobs"
state_directory = "/var/lib/sourcelab-runner/state"
sourcelab_url = "https://forge.example.org"
lore_url = "lore://127.0.0.1:41337/team/project"
# If native Lore uses TLS: lore_url = "lores://forge.example.org:41337/team/project"
# lore_auth_url = "https://auth.example.org"
lore_binary = "/Services/sourcelab-runner/bin/lore"
docker_binary = "/usr/bin/docker"
docker_socket = "/run/user/1001/docker.sock"
repository_id = "dfffa6d8-5cc3-4ff0-8bd1-3e7bd826328c"
lore_repository_id = "9b1bb63bf15042d08d14824c9213e5fd"
runner_token_file = "/etc/sourcelab-runner/runner-token"
lore_token_file = "/etc/sourcelab-runner/lore-token"
# ca_file = "/etc/sourcelab-runner/trusted-ca.pem"
image = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
command = ["/bin/sh", "-ec", "printf '%s\\n' 'Runner smoke check passed'"]
cpus = 1
memory_mib = 512
work_mib = 128
timeout_seconds = 120
```

Omit `lore_auth_url` unless Lore advertises a separate authentication
origin. If a large repository needs more than 128 MiB of build workspace,
use a small disposable repository for this smoke test or size the job for
that repository without starving the forge.

## 5. Start the service and verify the first job

Create `/var/lib/sourcelab-runner/.config/systemd/user/sourcelab-runner.service`
as `slrunner` with these contents:

```sh
unit=/var/lib/sourcelab-runner/.config/systemd/user/sourcelab-runner.service
as_runner install -d -m 0700 "$(dirname "$unit")"
as_runner editor "$unit"
```

```ini
[Unit]
Description=SourceLab Runner
Requires=docker.service
After=docker.service

[Service]
ExecStart=/Services/sourcelab-runner/bin/sourcelab-runner -config /etc/sourcelab-runner/runner.toml
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=default.target
```

```sh
as_runner systemctl --user daemon-reload
as_runner systemctl --user enable --now sourcelab-runner.service
as_runner systemctl --user status sourcelab-runner.service
as_runner journalctl --user -u sourcelab-runner.service -n 50 --no-pager
```

Open **SourceLab runners → View jobs**. A successful `ci/smoke` on the
selected Lore revision proves queue access, native checkout and Docker
execution. Check the runner's private job log under its state directory
for `Runner smoke check passed`. SourceLab checks for new branch tips
roughly once a minute; you can push a small test commit if there is no job.
A success does **not** yet prove that your project builds.

## 6. Switch from the smoke test to your project

Preload a trusted, pinned build image with your project's tools and offline
dependencies. Configure a fixed `command` or remove it and set
`repository_pipeline = true` to use the committed `.sourcelab-ci.yml`.
See the [supported YAML syntax](README.md#opt-in-to-a-repository-pipeline).
Repository YAML cannot select a different image, reach the network or
access host credentials. Stages run in sequence today.

Restart **only the worker** after changing its TOML:

```sh
as_runner systemctl --user restart sourcelab-runner.service
```

Confirm a real test build passes before requiring its revision check. As a
separate decision, enable PR builds only on a worker allowed to run that
contributor code. Don't turn off any existing CI as part of the first trial.

## If something fails

| Symptom | Check |
| --- | --- |
| Runner never starts | Check the user service journal, binary paths, UID-specific socket, immutable image ID and cgroup preflight. |
| Forge HTTPS or native connection fails | Check the advertised origin and trust bundle for HTTPS/TLS. For same-host plaintext Lore, check the literal loopback IP and published port. |
| No job appears | Confirm the target branch has a revision, registration is enabled, the runner token hasn't expired, and the branch is the one selected on registration. |
| Job fails before Docker | Check the separate read-only Lore credential, native repository ID and exact Lore clone URL. |
| Tool or dependency missing during the build | Rebuild the trusted image with the required tools/data; jobs intentionally run offline. |
| Forge feels slow during builds | Stop the runner or reduce build resource limits; move it to a separate worker if the host still lacks headroom. |

To pause, `as_runner systemctl --user stop sourcelab-runner.service`.
To retire the worker, disable its service and revoke both tokens in
SourceLab. Keep state, logs and artifacts until you no longer need them.
