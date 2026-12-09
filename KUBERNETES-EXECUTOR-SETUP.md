# Managed Kubernetes Runner executor

Use a dedicated Kubernetes 1.35+ namespace and a dedicated **Linux amd64**
worker pool. The cluster operator configures the runtime and admission before
enabling the runner. The Runner is not a Kubernetes administrator.

1. On the dedicated nodes, preload a registry-qualified immutable digest of
   an operator-approved job image. It must contain the matching SourceLab
   `/usr/local/bin/sourcelab-job-gate` and the build tools you approve.
   Keep `imagePullPolicy: Never`; a missing image on any eligible node is an
   operational deployment error, not permission to pull a replacement.
2. Install and verify a dedicated gVisor handler with `network = "none"`
   in containerd's pinned runsc configuration and a RuntimeClass pointing
   only to that handler. Enable NodeRestriction and have a cluster
   administrator label each verified worker with
   `sourcelab.dev.node-restriction.kubernetes.io/runner-pool=<pool>`.
   Require runtime support for Strict supplemental groups and set the
   dedicated kubelet PID limit to no more than 256.
   Containerd must propagate only the three
   `dev.gvisor.empty-dir.{work,artifacts,tmp}.force-shared` Pod annotations for
   that handler, never wildcard network or privilege overrides. Verify
   memory-backed mounts and real egress denial including node/metadata,
   API, DNS and outside-cluster endpoints for every eligible worker. A
   NetworkPolicy does not replace the no-egress runtime; use a
   policy-enforcing CNI as an independent layer.
3. Verify the actual Kubernetes Job creator in your cluster; the usual
   Kubernetes controller service account is shown below. Render the
   resources for your dedicated namespace and review them before applying:

   ```bash
   bash scripts/kubernetes-executor/render-managed-policy.sh \
     sourcelab-builds runner-controller build-workload runsc-off sourcelab \
     "$SOURCELAB_GATE_IMAGE" \
     system:serviceaccount:kube-system:job-controller > managed-executor.yaml
   ```

   Set `SOURCELAB_GATE_IMAGE` to the registry-qualified image with its full SHA-256 digest.
   As a cluster operator, check the target context, apply the manifest to
   the dedicated namespace, then verify the binding, denied hostname/network
   behavior and controller authorization before configuring Runner. The
   manifest does not configure the CRI, label nodes, mount workload secrets,
   grant namespace administration, or mint bearer tokens. Kubernetes
   administrators who can change policy or node runtime remain trusted.
4. Configure Runner with the exact Kubernetes HTTPS origin and CA file, the
   restricted `runner-controller` token file, and the same namespace,
   workload account, RuntimeClass, node pool and image digest used in the
   rendered policy. Use an operator-managed, expiring controller credential
   and rotate it before expiry. Keep token/CA files readable only by root
   and the dedicated Runner service identity, not the interactive user's
   group; the workload gets only its Downward API UID and never receives
   the controller bearer. Run with no host mounts, privileged access,
   or shared ambient cluster credentials.

The manifest admits exactly 1 CPU, 768 MiB memory, 256 MiB source workspace,
128 MiB Kubernetes ephemeral storage budget, 32 MiB tmp, 1 MiB reserved
artifact tmpfs, a 120-second Job deadline and 300-second finished TTL.
Do not advertise a worker from an unverified node. Controller startup
checks should include a positive dry-run plus denial of a Job missing
the RuntimeClass; that check does not replace per-node runtime testing.
Stop claims and wait for active work to finish before changing the pinned
application image, worker set or policy. Disable/rotate credentials
before retiring the namespace; do not reuse it for other workloads.

## Configure the packaged Runner

The controller host needs the Runner DEB or RPM, not Docker or a separate
Lore installation. The cluster and its approved workload image are separate.

1. In SourceLab, register a **Kubernetes** worker and copy the one-time
   Runner token. Instance and team workers also need explicit repository
   opt-in. Use tags to select this worker from a pipeline.
2. Run `sudo sourcelab-runner setup --kubernetes`. Use `sudoedit` to fill
   `/etc/sourcelab-runner/kubernetes.toml` and the separate
   `kubernetes-runner-token`, `kubernetes-controller-token` and
   `kubernetes-ca.pem` files. Do not make the files or their directory
   group-readable. Set the SourceLab HTTPS and Lore origins, with no
   repository path. Use `lores://` remotely or same-host
   `lore://127.0.0.1:41337`; the Lore auth endpoint must be verified HTTPS.
3. Run `sudo systemctl enable --now sourcelab-runner-kubernetes.service`.
   It verifies that the real policy accepts the restricted Job and refuses
   a Job without the RuntimeClass before claiming any work. Queue a tagged
   smoke pipeline and inspect the service journal if it does not run.

To prepare an image in your existing image build process, compile the gate
from the **same Runner release** with
`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o sourcelab-job-gate ./cmd/sourcelab-job-gate`.
Copy it to `/usr/local/bin/sourcelab-job-gate` (mode 0755) in an approved
Linux amd64 toolchain image with `/bin/sh`. Bake dependencies into the image;
job network access is disabled. Pin and distribute that resulting image
digest to the dedicated nodes. The controller never receives registry
credentials on behalf of a build. Supported jobs use the pinned repository
YAML; Kubernetes artifact export and live log streaming are not enabled.

If the controller is interrupted during a job and refuses to start, stop
it and do not delete its queue. First confirm the SourceLab attempt no
longer has a live lease, and that the corresponding Kubernetes Job and
Pod are gone. If they cannot be identified positively, pause intake and
allow all plausible builds in the isolated namespace to pass their
deadline and finish cleanup; verify no candidate is live. Only then
back up and remove the one interrupted receipt, not the entire queue.
