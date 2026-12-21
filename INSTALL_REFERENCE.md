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

For a system install, install the verified binaries in a root-owned
directory first, then copy the included `sourcelab-runner.service` to
`/etc/systemd/system/` and adjust `ExecStart` and `lore_binary`. Follow the
[quick start](INSTALL.md) after installing. Don't run an unpacked binary
from a user-writable directory as root.

## Service credentials and Docker access

The packaged service uses its own non-root identity and a private state
directory managed by systemd. Config and tokens are root-owned at rest.
The service does not read the originals directly: systemd supplies
read-only credential copies. Setup and package upgrades do not change
account memberships or grant access to any Docker socket.

For an existing standard rootful Docker socket, first confirm the group
that owns the socket. If it is `docker` and you explicitly trust this
runner with host-level Docker authority, edit its unit with
`sudo systemctl edit sourcelab-runner-shared.service` for a shared worker or
`sudo systemctl edit sourcelab-runner.service` for a legacy worker, and add:

```ini
[Service]
SupplementaryGroups=docker
```

This applies to the service alone. Rootful Docker socket access is
equivalent to host administrator access; use a separate worker for
untrusted code. With a dedicated rootless Docker daemon, set the service's
`User` to that daemon's dedicated account with `DynamicUser=no`, and point
`docker_socket` to that daemon's socket. Use that socket to preload the
job image. Never mount the socket in a build container.

For a private forge CA, place a PEM bundle in
`/etc/sourcelab-runner/forge-ca.pem`, set `ca_file` to that path, and add
`LoadCredential=forge-ca.pem:/etc/sourcelab-runner/forge-ca.pem` in the unit
override. Restart the service to reload the credential copies.

If a prior manual install already uses those paths with different
permissions, setup refuses to overwrite or reassign them. Stop the old
runner and back up the existing files as root before moving to this
service. Review alternate config paths and migrate them explicitly;
package upgrades never move files.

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
  [SourceLab TLS setup](https://github.com/Open-VCS/SourceLab/blob/main/Docs/DEPLOYMENT.md).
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
sudo /Services/sourcelab-runner/bin/sourcelab-runner setup -user slrunner
cat internal/runner/lore.version
```

Install only the matching, unmodified [official Epic Lore
CLI](https://github.com/EpicGames/lore/releases) for your architecture.
If the SourceLab checkout pins the same version, its
[archive helper](https://github.com/Open-VCS/SourceLab/blob/main/scripts/lore-release-archives.sh)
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

## 4. Run the installed service

If building from source, use the repo's `packaging/sourcelab-runner.service`
as above and point its `ExecStart` at your installed binary. For an
existing dedicated rootless service account, configure the unit override
before starting it. Follow the [quick start](INSTALL.md) for registration,
root-only files and first job verification.

## If something fails

| Symptom | Check |
| --- | --- |
| Runner never starts | Check the user service journal, binary paths, UID-specific socket, immutable image ID and cgroup preflight. |
| Forge HTTPS or native connection fails | Check the advertised origin and trust bundle for HTTPS/TLS. For same-host plaintext Lore, check the literal loopback IP and published port. |
| No job appears | Confirm the target branch has a revision, registration is enabled, the runner token hasn't expired, and the branch is the one selected on registration. |
| Job fails before Docker | Check the separate read-only Lore credential, native repository ID and exact Lore clone URL. |
| Tool or dependency missing during the build | Rebuild the trusted image with the required tools/data; jobs intentionally run offline. |
| Forge feels slow during builds | Stop the runner or reduce build resource limits; move it to a separate worker if the host still lacks headroom. |

To pause, `sudo systemctl stop sourcelab-runner.service`.
To retire the worker, disable its service and revoke both tokens in
SourceLab. Keep state, logs and artifacts until you no longer need them.

### Repository CI variables

Linux shared Docker workers can claim variable-bearing manual pipelines when
the configured digest-pinned build image passes its startup probe for
`/bin/sh`, `base64`, `mktemp` and `cat`. A worker whose probe fails can still
claim jobs without variables. Kubernetes and Windows workers do not advertise
this capability. Upgrade SourceLab before the Runner. If an older SourceLab
rejects variable negotiation, the worker keeps claiming legacy jobs; restart
it after updating SourceLab to re-enable the probe.

The server applies repository visibility, branch protection and expansion
rules before issuing the variables to the current job lease. The runner does
not interpret shell expressions in the values. A normal variable becomes an
environment string for the build process. A File variable contains a path to
a private file in that disposable container's tmpfs. Its parent directory is
private to the build identity, and neither values nor file contents go into
runner receipts, Docker command arguments, or Docker container environment
configuration. The runner deletes the disposable container on completion or
cancellation, including its tmpfs.

Masking replaces an exact masked value (and intact nonempty lines of multiline
values) before any job log bytes are retained. It is not a permission boundary:
every script running in the job can access its variables, and can deliberately
transform or export them. Only run secret-bearing pipelines on code and
workers you trust.

### Trusted Windows repository actions (opt-in)

Use this mode only with a dedicated, repository-scoped Windows registration
that explicitly supports `windows-dedicated-v1`. Only manually queued,
protected branch revisions are eligible; existing operator-command workers
and shared pools are not converted. Use a distinct state directory when
changing modes so an older job cannot be mistaken for a negotiated lease.
Keep the native worker's separate restricted account, tool ACLs and dedicated
bounded workspace volume. The Runner bounds checkout bytes, CPU, memory and
elapsed time; it does not impose an NTFS disk quota on tool output.

In the Windows dedicated configuration, set `repository_pipeline = true` at
top level and remove `command`. Map each action to an absolute, locally
installed executable plus **fixed operator-supplied arguments**. The example
assumes your studio provides its own `StudioBuild.exe` wrapper: neither this
wrapper nor Unreal Engine is included in the Runner ZIP.

```toml
[windows_native.actions]
build = ['C:\Tools\StudioBuild.exe', 'build']
cook = ['C:\Tools\StudioBuild.exe', 'cook']
test = ['C:\Tools\StudioBuild.exe', 'test']
package = ['C:\Tools\StudioBuild.exe', 'package']
```

Commit a repository-root `.sourcelab-ci.yml`:

```yaml
version: 1
steps: [[build], [cook], [test], [package]]
```

Register the worker as a repository administrator with
`POST /api/v1/repos/{repo}/ci-runners`, passing your exact Lore
`branch_id`, a check `context`, `expires_in_days`, `pull_requests: false`,
and `pipeline_protocol: "windows-dedicated-v1"`. Store the response token in
the supervisor-private runner token file. Protect the branch and manually
queue `{ "branch_id": "<32 hex>", "revision": "<64 hex>" }` at
`POST /api/v1/repos/{repo}/ci-runners/{runner}/jobs`. A stale or unprotected
revision is refused; this opt-in does not create push- or PR-triggered jobs.

The server pins the plan digest. Before running any step the Runner verifies
it against the exact Lore checkout and resolves every action in the local
map. Repository-supplied arguments and paths are rejected. Actions run in
order in one workspace, under the same overall timeout, each in a separate
Windows Job Object. Failure or cancellation stops the sequence. Choose tools
appropriate for **trusted** repository content: this is not a tenant sandbox.
No shell, untrusted PR execution, managed variables, live log upload, hosted
artifacts, DAG jobs, or caches are provided by this protocol. Output is local.
