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

   Set SOURCELAB_GATE_IMAGE to the approved registry-qualified image ending
   in @sha256: followed by the exact 64 hexadecimal characters.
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
