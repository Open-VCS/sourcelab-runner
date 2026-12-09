# SourceLab Runner

`sourcelab-runner` is an opt-in, standalone Linux worker. SourceLab does not
start it, provision its host or run a build inside the forge. One runner
instance serves one repository and reports one check context. It normally requests exact-revision jobs from the SourceLab queue over
outbound HTTPS, verifies each checkout using stock Lore, and runs the
operator's command in an isolated Docker container. SourceLab owns job
assignment and status; this mode opens no listener and does not scan Lore
branches on the runner.

Shared workers can register at instance, team or repository scope, match
all required job tags, and load the pipeline from the exact verified Lore
revision. Use [the packaged Docker quick start](INSTALL.md) or the
[isolated Kubernetes setup](KUBERNETES-EXECUTOR-SETUP.md). The Kubernetes
controller itself does not need a Docker socket.


The forge must support the runner job API. In **Repository settings →
Revision status → SourceLab runners**, select the branch and check context,
register the runner, then save the token to a private file. Continue to use a
separate read-only Lore token for checkout. Keep both out of the build image.
Queued-job mode requires no status token or webhook secret.

## Before enabling it

- Use a **dedicated runner Linux VM**, not the SourceLab host or a shared
  machine, for code you do not fully trust. Run the worker as a dedicated
  non-root account. Prefer a dedicated rootless Docker
  daemon (Docker Engine 27+). Delegate the cgroup v2 CPU, memory, swap
  accounting and PID controllers: the runner refuses to start if Docker says
  it can't enforce these limits. Access to its socket is operator authority;
  SourceLab and build containers never receive it. Docker alone isn't a
  complete boundary against hostile code. Preload a verified image with
  `/bin/sh` and `cp`, and configure its local image ID or an image digest.
  Image pulls are never performed by the runner. The build has no network;
  vendor the build dependencies or bake them into the trusted image.
- Give the runner checkout and history disk its own quota or volume. Image
  jobs have CPU, memory, PID, workspace and wall-time limits; the native
  checkout runs on that dedicated host before Docker starts and requires
  physical disk space. The runner cannot infer a safe quota for a repository.
- Use the official [stock Lore release pinned by this runner](internal/runner/lore.version). The
  web API must use HTTPS. Use `lores://` across hosts, or `lore://` with a
  literal loopback IP for a worker on the same host. For
  a private CA, provide a PEM bundle trusted both for the forge HTTPS API
  and the Lore connection. Verify the two endpoints are yours before
  provisioning credentials. If the stock Lore environment advertises a
  separate authentication origin, set `lore_auth_url` to that exact origin;
  it defaults to `sourcelab_url`. An HTTP auth origin is permitted only for
  loopback development.
- Create a **read-only repository Lore access token** for every mode. For the
  legacy triggers only, also create a **Revision status** credential for
  e.g. `ci/linux`. Use that
  status credential only for this runner, since the last accepted report for a
  context and revision wins. SourceLab re-verifies the revision against the
  requested native branch before admitting a report. Use `lore --json status`
  on a clone to obtain the native repository ID and active branch ID (the
  `repository` and `branch` fields of the `repositoryStatusRevision` event);
  `lore --json branch list` lists other branches. The SourceLab repository UUID
  is visible in the authenticated repository API response. Copy IDs, not names.
- For the legacy webhook trigger, set a distinct high-entropy webhook
  secret and save all three values in readable-by-runner-only files (mode
  0600). Do not share this webhook secret
  across endpoints. Use **Webhooks → Observed branch tip changed**. Use a
  public HTTPS endpoint as required by [Repository webhooks](https://github.com/Open-VCS/SourceLab/blob/Dev/Docs/REPOSITORY_WEBHOOKS.md)
  and reverse proxy only `POST /webhook` to this runner's loopback listener.
  Forward the body and SourceLab headers unchanged; apply a matching 16 KiB
  body limit. Do not proxy the state directory. SourceLab's ping can confirm
  authentication without running a job. A private LAN installation can
  instead use the local Lore trigger below and skip this entire webhook setup.

## Configure and start

Start with the [Runner package quick start](INSTALL.md). For a systemd service,
rootless Docker setup, or source build, see the [installation reference](INSTALL_REFERENCE.md).

From this repository's checkout (Go 1.27.4): `go build -o sourcelab-runner ./cmd/sourcelab-runner`.
The Linux package includes a systemd service. Run
`sudo /usr/bin/sourcelab-runner setup` to prepare root-only config and
tokens; systemd supplies private copies to the non-root worker. Use
`-config /path/to/runner.toml` only for an explicitly managed standalone
setup that grants its own worker appropriate access.

Example `runner.toml` (replace IDs, paths, and the digest with your own):

```toml
trigger = "server_jobs"
state_directory = "/var/lib/sourcelab-runner/project"
sourcelab_url = "https://forge.example.org"
lore_url = "lores://forge.example.org:41337/team/project"
# Same host with plaintext Lore: lore_url = "lore://127.0.0.1:41337/team/project"
# lore_auth_url = "https://forge.example.org"
lore_binary = "/opt/lore/lore"
docker_binary = "/usr/bin/docker"
docker_socket = "/run/user/1000/docker.sock"
repository_id = "dfffa6d8-5cc3-4ff0-8bd1-3e7bd826328c"
lore_repository_id = "9b1bb63bf15042d08d14824c9213e5fd"
runner_token_file = "/etc/sourcelab-runner/project/runner"
lore_token_file = "/etc/sourcelab-runner/project/lore-token"
# ca_file = "/etc/sourcelab-runner/trusted-ca.pem"
image = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
command = ["make", "test"]
timeout_seconds = 900
memory_mib = 2048
work_mib = 1024
cpus = 2
# artifact_mib = 16
# artifact_retained_mib = 512
```

The configured command is an argument list. For a compound command use an
explicit shell, e.g. `["/bin/sh", "-ec", "make && make test"]`. The runner never takes these arguments from a webhook. With repository pipelines
enabled it accepts commands from the verified pinned YAML, but never an image,
URL, credential, or host mount. The container receives only a read-only
source mount without `.lore`, makes a writable copy in its private tmpfs,
runs as a non-root UID without added capabilities, and is disconnected from
external networks. It cannot receive host tokens, host config, or the daemon's
socket from the runner. Do not bake production credentials into an image.

## Optional legacy triggers

Use a separate state directory when upgrading from either legacy trigger to
`server_jobs`. Legacy mode still needs `status_token_file` and a non-empty
`branches` list of native branch IDs. For signed webhook delivery set
`trigger = "webhook"`, a loopback `listen` address, and
`webhook_secret_file`. The legacy modes use the status API rather than the
forge-owned queue.

### Legacy local Lore trigger without an inbound listener

If the runner can reach the forge over its private network, set
`trigger = "lore_poll"` and **remove `webhook_secret_file`** from its
configuration. It won't bind an HTTP listener or require a webhook, reverse
proxy, public hostname, inbound firewall rule, or public HTTPS receiver.
The separate read-only Lore and revision status credentials are still
required; the worker still verifies TLS for the native and web endpoints.
For LAN TLS, use the matching private CA bundle and the configured
`lores://` endpoint. This setting does not open any ports.

Set `poll_interval_seconds` from 15 to 1,800 (default 60). The runner checks
each configured immutable branch ID using stock Lore's remote branch
information, not cached branch-list tips. It creates a private bare
workspace, verifies the native repository ID, and doesn't materialize source
files while watching. Each scan has a time budget and rotates which branch it
checks first if multiple branches are slow. Temporary auth files are removed
after the scan; the build receives neither that workspace nor those files.

The first successful observation of each branch is quiet and stored across
restarts. Subsequent observations can coalesce several pushes, trigger only
the observed pin and never backfill old history. Temporary errors and queue
backpressure do not advance the saved observation. A verified empty or
archived branch doesn't run a build. The next valid observation after that
is treated as a new baseline. Disable unwanted branch IDs in the runner
configuration and restart it; pending builds still use the existing
branch-scope check before starting. A saved receipt prevents rerunning the
same pin within retained history.

See [optional forge-managed job outputs](MANAGED_OUTPUTS.md) for opt-in uploads on compatible servers.

## Optional local build artifacts

Set `artifact_mib` to 1–256 to enable local artifacts; the default is 0.
Set `artifact_retained_mib` to bound retained archives (default 512, maximum
16,384 MiB; at least `artifact_mib + 4` when enabled). Include a compatible
`tar` alongside `/bin/sh` and `cp` in the pinned image. The build may copy
its chosen outputs to `$SOURCELAB_ARTIFACT_DIR`. E.g., after testing, copy a
report with `cp test-results.txt "$SOURCELAB_ARTIFACT_DIR/"`.

The output directory is a separate non-executable container tmpfs with a
byte and inode limit, not a writable mount from the runner host. It shares
the build's overall memory budget. No credential or Docker socket is made
available. The runner collects only ordinary files and directories (up to
2,048 entries, within the configured expanded byte limit) using its own
normalized, private tar. Path traversal, duplicate/conflicting paths,
symlinks, hard links, special files and extended tar metadata are rejected.
Use short relative UTF-8 names supported by POSIX USTAR. Empty output
produces no archive. An otherwise passing job is reported as failed if
configured output cannot be safely retained.

After a completed successful **or failed** build, look for the archive in
`state_directory`. Its name is branch ID and revision, with a lease ID
appended in server-job mode, followed by `.artifacts.tar`. Its byte length
and SHA-256 are recorded in the adjacent JSON, alongside the exact branch,
revision and delivery ID. No archive is attached to an interrupted build.
At the retained archive limit, only finished artifacts at least 24 hours
old are eligible for removal, starting with the oldest. Their receipts stay
and indicate that the artifact was evicted. Removing a finished receipt at
the normal history limit also removes its artifact. Budget host disk for
the checkout and for temporary capture/repacking in addition to retained
archives. Keep this directory on a dedicated, quota-controlled volume.

These are **operator-local files**, never published by the listener or
SourceLab. Open or transfer them only through your existing, authorized
operator workflow. Treat the contents as untrusted build output.

## Logs, failures, and updates

- The status is attached to the **exact** Lore revision and does not move
  with the branch. See checkout and command output in
  the `.log` beside the job receipt in `state_directory`; the adjacent JSON shows
  runner state, result, and report outcome. These private local files are not
  uploaded. Treat build output as untrusted text. Output is capped at 2 MiB
  per build. A rejected status can be diagnosed from the recorded HTTP status
  (for example, a revoked credential or a revision too far back in history).
- In legacy observation modes the first observation establishes a baseline
  rather than building history. Several pushes between scans can coalesce. This worker
  accepts 16 pending jobs, runs one at a time, and keeps up to 256 local
  records. At capacity it evicts finished records at least 24 hours old or
  rejects intake so SourceLab can retry. Within retained history, retries
  don't re-run the same pin. A new event does not cancel an older pinned job.
- The runner acknowledges only after persisting the job. It retries transient
  status submission errors separately, without rebuilding. If interrupted
  mid-build it cleans up that container on restart, then reports the result
  as cancelled rather than guessing or automatically re-executing it.
- Rotate file-based credentials in place with an atomic rename. Configuration
  changes require restarting this standalone runner, not SourceLab. Do not
  reuse the state directory with a different repository or endpoint. To
  revoke access, disable the webhook if used and revoke both credentials in
  SourceLab; a build that has already cloned may finish locally.
- This is not a repository-controlled workflow engine, a runner fleet, or a hosted
  artifact store. It does not add live build logs, schedules,
  enforcement for direct native pushes, or a shared runner fleet.

## Opt in to a repository pipeline

In `server_jobs` mode only, set `repository_pipeline = true` in the runner's
TOML and remove the operator `command`. Keep the operator-pinned image and all
existing isolation limits. Opt in only on a dedicated runner prepared to run
the repository contributors' code. The runner loads exactly the committed
`.sourcelab-ci.yml` from the verified checkout for each leased revision:

```yaml
version: 1
steps:
  - [make, lint]
  - [make, test]
  - [make, build]
```

Steps run in order in one isolated container and stop on the first nonzero exit
status. Arguments are literal strings; quote numeric/boolean-looking values and
use an explicit `["/bin/sh", "-ec", "…"]` when a step intentionally needs a shell.
A missing or invalid file fails the job rather than falling back to a host
command. Version 1 accepts up to 16 nonempty steps (32 arguments per step)
in a single YAML document up to 32 KiB. The file cannot set images, permissions,
secrets, mounts, resource limits, networking or the Docker socket. Build logs
and optional output continue to follow the runner's normal retention policy.
### Version 2: stages and job dependencies

```yaml
version: 2
stages: [verify, package]
jobs:
  - name: unit
    stage: verify
    needs: [lint]
    steps:
      - [make, test]
  - name: lint
    stage: verify
    steps:
      - [make, lint]
  - name: archive
    stage: package
    needs: [unit]
    steps:
      - [make, package]
```

Stages are barriers: every job in an earlier stage must finish successfully.
Within a stage the first declared job whose `needs` are all satisfied runs
next. Dependencies may point to jobs in the same or an earlier stage. The
runner validates the entire plan before launching Docker; unknown or duplicate
jobs, dependencies on later stages, cycles, or empty stages fail the build
without running any step. Stage and job names start with an ASCII letter and
contain at most 32 ASCII letters, digits, underscores or hyphens. Limits are
8 stages, 16 jobs, 16 steps per job, 32 steps total, and the same 32 KiB file
limit and literal argument handling as version 1.

This runs serially in **one isolated container**, with a shared workspace,
the existing build timeout, and one aggregate revision check. The first
failed step prevents any further job from starting; stage and job boundaries
appear in the normal build log. There are no separate job leases, parallel
execution, cross-runner scheduling or per-job permissions in this version.
Keep version 1 YAML for revisions still assigned to older runner binaries;
they reject version 2 rather than silently running a different command.

## Test the real Docker execution path

Runner CI also tests the actual Docker executor with disposable source and
artifacts. The test needs a local Docker daemon satisfying the same cgroup v2
requirements as real builds and a preloaded Linux image with `/bin/sh`, `cp`,
`tar` and standard core utilities. Point it at the image's immutable local
`sha256:…` ID:

```sh
SOURCELAB_TEST_DOCKER_IMAGE_ID=sha256:<image-id> \
  go test -count=1 -v -run '^TestDockerIntegrationBuild$' ./internal/runner
```

Set `SOURCELAB_TEST_DOCKER_SOCKET` to use a different local Unix socket. This
checks the execution path only, not Lore checkout or forge queue integration.
