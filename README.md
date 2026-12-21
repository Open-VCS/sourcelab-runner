<p align="center">
  <img src="https://raw.githubusercontent.com/Open-VCS/SourceLab/main/apps/web/static/branding/sourcelab.svg" width="104" height="104" alt="SourceLab logo">
</p>

<h1 align="center">SourceLab Runner</h1>

<p align="center"><strong>Open-source CI workers for SourceLab and Lore.</strong></p>

<p align="center">
  <a href="https://github.com/Open-VCS/sourcelab-runner/actions/workflows/ci.yml"><img src="https://github.com/Open-VCS/sourcelab-runner/actions/workflows/ci.yml/badge.svg?branch=main" alt="Runner main branch CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-GPLv3-blue" alt="GPLv3 licence"></a>
  <a href="https://github.com/Open-VCS/sourcelab-runner/releases"><img src="https://img.shields.io/badge/download-Runner_packages-2496ED" alt="Runner package releases"></a>
</p>

<p align="center">
  <a href="#get-started">Get started</a> ·
  <a href="INSTALL.md">Install Runner</a> ·
  <a href="KUBERNETES-EXECUTOR-SETUP.md">Kubernetes setup</a> ·
  <a href="https://github.com/Open-VCS/SourceLab">SourceLab</a> ·
  <a href="#contribute">Contribute</a>
</p>

SourceLab Runner runs builds on infrastructure you control, separate from the
[SourceLab forge](https://github.com/Open-VCS/SourceLab). It polls for jobs
over outbound HTTPS, checks out the exact revision with the official Lore CLI,
runs the committed pipeline in Docker or Kubernetes, and reports the result
back to SourceLab. No inbound port or webhook is needed for shared workers.

## Supported features

| Feature | What it does |
| --- | --- |
| **Runner scopes and tags** | Register an instance, team or repository worker. Repositories opt in to instance and team runners. An eligible worker must match every requested tag. |
| **Pinned Lore checkout** | A shared worker gets a short-lived, read-only credential for its assigned repository. The worker verifies the exact revision, even if the branch advances. Build workloads never receive that credential. |
| **Repository pipelines** | Commit `.sourcelab-ci.yml` for ordered steps or named jobs with stages and dependencies. Jobs in a pipeline run serially in one isolated workload. |
| **Docker** | Linux x86-64 and ARM64. Runs a preloaded, operator-pinned image without build network access. Supports optional local artifacts. |
| **Kubernetes** | Linux x86-64 workload nodes on Kubernetes 1.35+. Requires a dedicated namespace and an operator-configured gVisor runtime with network access disabled. The controller does not need Docker. |
| **Linux packages** | DEB, RPM and tarball for x86-64 and ARM64, with the [pinned official Lore CLI](internal/runner/lore.version). Packages install files without automatically starting a service. |

## How it works

![Runner build flow: poll SourceLab, check out the exact Lore revision, build in isolated Docker or Kubernetes, and report the result.](docs/assets/runner-build-flow.svg)

The operator controls the build image, resource limits and sandbox. Repository
YAML supplies commands, not credentials, images, host mounts or network access.
Use a dedicated worker for code you do not fully trust. See the executor setup
guides before allowing contributor builds.

## Get started

1. **Install.** Download the package and its checksum from [Runner Releases](https://github.com/Open-VCS/sourcelab-runner/releases).
   Use the [Linux package guide](INSTALL.md) for Docker, the
   [Kubernetes setup](KUBERNETES-EXECUTOR-SETUP.md) for a Linux controller,
   or the [Windows AMD64 ZIP guide](Docs/WINDOWS_RUNNER.md) for a dedicated Windows worker. See the [installation reference](INSTALL_REFERENCE.md)
   for rootless Docker, private CAs and alternate installs.
2. **Register.** In SourceLab, open **Administration → Runners**, the team's
   **Runners** panel, or **Repository settings → Runners**. Choose the
   executor and tags; grant repository access for an instance or team worker.
   Store the one-time registration token in the private Runner config as
   directed by the install guide. No personal Lore token is needed in shared mode.
3. **Run.** Commit the [pipeline example](#opt-in-to-a-repository-pipeline),
   open **Repository → Pipelines**, and select the Lore revision and matching
   tags. The worker picks up the queued run.

## Opt in to a repository pipeline

Shared and pooled runners use committed `.sourcelab-ci.yml`. A legacy
`server_jobs` worker can opt in by setting `repository_pipeline = true`
and removing its operator `command`. Use a dedicated worker prepared to
run contributor code. Every run loads YAML from the exact verified Lore
revision. For a smoke run, commit this as `.sourcelab-ci.yml` at the repository
root. It uses only `/bin/sh`, which the approved image must provide:

```yaml
version: 1
steps:
  - [/bin/sh, -ec, 'printf "%s\n" "SourceLab Runner is working"']
```

Steps run in order in one isolated workload and stop on the first nonzero exit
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
runner validates the entire plan before running any step; unknown or duplicate
jobs, dependencies on later stages, cycles, or empty stages fail the build
without executing user code. Stage and job names start with an ASCII letter and
contain at most 32 ASCII letters, digits, underscores or hyphens. Limits are
8 stages, 16 jobs, 16 steps per job, 32 steps total, and the same 32 KiB file
limit and literal argument handling as version 1.

By default this runs serially in **one isolated container**, with a shared workspace,
the existing build timeout, and one aggregate revision check. The first
failed step prevents any further job from starting; stage and job boundaries
appear in the build log. With a compatible SourceLab server, repository
administrators can explicitly select **Run jobs in parallel**. Registered
repository-scoped Linux Docker runners then take separate job leases and use
fresh pinned checkouts; they do not share workspace files. Pipeline
configuration format and serial behavior are unchanged.
Keep version 1 YAML for revisions still assigned to older runner binaries;
they reject version 2 rather than silently running a different command.

The approval-aware protocol is negotiated only by compatible repository
pipeline workers. A gated version 2 job must carry the same approval receipt
at assignment and checkout and still match the exact pinned YAML. A legacy
server can continue using the earlier protocol but cannot dispatch a gated job.
Approval-aware jobs do not receive managed CI/CD variables, log upload or
artifact upload capability. SourceLab must also support deployment approvals;
upgrading the Runner alone does not make a deployment approval control available.

## Logs, failures, and updates

- SourceLab displays the result for the exact revision, not the moving branch.
  The runner keeps bounded logs and receipts in its private state directory.
  [Forge-managed logs and artifacts](MANAGED_OUTPUTS.md) are opt-in and available
  for compatible `server_jobs` deployments and opted-in repository-scoped
  Linux Docker parallel jobs without managed CI/CD variables. Kubernetes
  artifact export is not supported. A separate opt-in can show a bounded
  live text tail for a supported parallel Docker job.
- Use `lores://` across hosts, or `lore://` with a literal loopback IP on the
  same host. Shared mode requires verified HTTPS for the forge and Lore
  authentication. See the [installation reference](INSTALL_REFERENCE.md) for
  certificate trust and [Kubernetes recovery](KUBERNETES-EXECUTOR-SETUP.md#configure-the-packaged-runner)
  if a job was interrupted.
- Keep build state on a dedicated quota-controlled volume. Restart the Runner
  service after editing its config or rotating a systemd credential; there is no
  need to restart SourceLab.

<details>
<summary>Advanced operations: Docker artifacts, legacy triggers and credentials</summary>

## Optional local build artifacts

For Docker workers, set `artifact_mib` to 1–256 to enable local artifacts; the default is 0.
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

These files stay local by default. Compatible `server_jobs` workers can
[opt in to bounded uploads](MANAGED_OUTPUTS.md). Treat the contents as untrusted build output.

## Optional legacy triggers

Legacy webhook and Lore polling modes remain available. Use a separate state directory when upgrading from either legacy trigger to
`server_jobs`. Legacy modes still need a separate read-only repository Lore token,
`status_token_file`, and a non-empty `branches` list of native branch IDs. For signed webhook delivery set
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

</details>

## Contribute

Open an [issue](https://github.com/Open-VCS/sourcelab-runner/issues) for a bug or
proposal, or send a focused pull request against `main`. To build and test locally, use the Go version in [`go.mod`](go.mod):

```sh
go build ./cmd/sourcelab-runner
go test -race ./...
```

The [Kubernetes validation guide](KUBERNETES-EXECUTOR-VALIDATION.md) describes
the disposable-cluster test. CI also covers DEB/RPM packaging and Windows
state locking. Windows AMD64 also has a dedicated repository worker; see
[Windows setup](Docs/WINDOWS_RUNNER.md). macOS job execution is not supported.

Versioned releases require validated Linux AMD64 and ARM64 DEB, RPM, and tar
bundles and a Windows AMD64 ZIP with matching checksums. The Windows candidate
is built and installed on Windows, then must complete the branch and pinned
pull-request jobs against SourceLab and official Lore before it can be
published. The publication check applies to stable releases and prerelease tags.

**Maintainers:** every new commit promoted to `stable` needs a new version.
A promotion reusing a version already assigned to another commit cannot publish.
Choose the next Runner version in [VERSION](VERSION) (one line,
`MAJOR.MINOR.PATCH`) and merge the reviewed release candidate into `stable`.
Runner CI builds that exact commit, runs the Linux and installed Windows gates,
then creates the tag, generated release notes, packages and checksums in the same
run. No local checkout, manual tag push or separate publish workflow is needed.
`main` builds are development previews. Existing `vX.Y.Z[-prerelease]` tag
builds are also supported; prereleases are not stable promotions. Each version
belongs to exactly one commit. For a failed upload, re-run the failed release
job to resume its draft with the same qualified artifacts; CI never overwrites
a published release or moves a tag. Stable releases publish in a serialized queue;
only a higher numeric stable version becomes **Latest**, never a prerelease.

**Incomplete draft upload:** GitHub can leave a zero-byte attachment in the
`starter` state after an upload error. In the **unpublished draft only**, remove
only the failed zero-byte attachment identified by CI, then re-run **failed jobs**
to reuse the original verified bytes. Do not delete a tag, a published asset,
or a successfully uploaded file. CI deliberately never deletes remote assets.

### Validate pipeline definitions in Go

The [`pipeline`](pipeline) package parses the same v1 and v2 YAML that
the runner accepts. `pipeline.Parse` returns literal command arguments
and jobs in deterministic execution order, without reading the checkout
or running any command. Version 2 plans retain explicit dependencies and
stage boundaries. Version 1 remains a single unnamed job.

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

## License

SourceLab Runner is open-source software under the [GNU General Public License,
version 3](LICENSE). The official Lore CLI is distributed under its own license;
see the bundled Lore license and third-party notices.

### Repository pipeline cache

Set `pipeline_cache = true` together with `repository_pipeline = true`
on a repository-scoped shared Linux Docker runner without managed output.
A SourceLab version 3 named pipeline can set a literal `cache_key` per job.
The job receives a fresh checkout and can store up to a 1 MiB cache archive
from `SOURCELAB_CACHE_DIR`. Verified cache input is read-only host data copied
into a bounded container tmpfs, not a writable host mount. Cache transport is
bound to the job lease and never offers managed variables or uploaded logs and
artifacts on those attempts. Older servers continue to use their ordinary
supported pipeline modes.

### Optional hosted outputs for protected Windows pipelines

This opt-in requires a matching SourceLab version on the forge. A repository administrator must register the manually queued dedicated runner with both `pipeline_protocol: windows-dedicated-v1` and `pipeline_output: windows-attachments-v1`. In that runner's TOML, set `publish_logs = true`, `publish_artifacts = true`, `artifact_mib = 1` (up to 4), and `artifact_retained_mib = 16`. Use a new private state directory when switching protocols. Standard Windows runners keep local-only diagnostics.

The operator's final action writes a nonempty, uncompressed tar archive to the already-created `.sourcelab-output.tar` in its working directory. This name is reserved; do not commit it, delete it, or rename a file over it. Open and write the existing file. The forge accepts a bounded final text log (64 KiB) and canonical artifact tar (4 MiB total, including archive framing). Both must be accepted on the same lease for success. Failed jobs may expose their final log, never their artifact; cancelled attempts publish neither. Repository administrators can download eligible files from the job history. Operator commands must not print secrets: supervisor credentials and managed variables are excluded from the worker, but logs cannot redact arbitrary information printed by your tools. No live log streaming, shared runners, managed variables or arbitrary artifact file patterns are enabled. Large Unreal packages require a separately qualified large-object channel.
