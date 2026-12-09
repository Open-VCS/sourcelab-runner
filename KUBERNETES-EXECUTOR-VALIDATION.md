# Kubernetes executor: isolated integration gate

This prototype builds Job and default-deny NetworkPolicy requests. It does not
register an executor, accept jobs, talk to Kubernetes, or ship a workload image.
The fixed entrypoint in the prototype names the controller-owned staging gate
contract, not an executable currently distributed by SourceLab.

## Disposable cluster

Use an ephemeral Ubuntu VM or a scoped GitHub-hosted Linux runner with a real
container runtime and cgroup v2. Use a fresh cluster and an explicit, temporary
KUBECONFIG (never inherit a user or production context). Pin the kind node
image, CNI and runsc/shim releases by digest or verified checksum. Use Kubernetes
1.35+ and a CRI implementation that advertises Strict supplemental groups. Use
a worker pool that is dedicated to CI, protected against kubelet modification
by NodeRestriction, and configured with a kubelet PodPidsLimit of 256. Verify
the limit on the workload, not just in a kubelet YAML file.

Use kind with its default CNI disabled and install a CNI which enforces both
NetworkPolicy directions. Create a dedicated namespace with restricted Pod
Security admission, the default-deny policy, and a tokenless workload service
account. Use a deny-external-traffic RuntimeClass, such as a dedicated gVisor
handler with containerd ConfigPath pointing to a pinned runsc configuration
setting network=none. The runtime must be verified on every eligible node; there
is no fallback to the default handler. NetworkPolicy alone does not block all
node-local/metadata traffic or guarantee CNI enforcement.

Namespace-scoped controller RBAC should only allow its Jobs (create/get/list/watch/delete)
and Pods (get/list/watch and narrowly needed logs/exec subresources). The controller
does not need Secrets, service account token minting, RBAC, policy updates,
Pod create/delete, or access to other namespaces. Kubernetes RBAC alone cannot
constrain a Job template. Use enforced admission for Jobs, resulting Pods, and
applicable Pod subresources. Reject unexpected images, overrides and annotations,
injected sidecars, projected or host volumes, host namespaces, alternate accounts,
unbounded resources, changes to RuntimeClass, and unsafe node placement. Use
immutable operator setup for namespace policy, runtime config and node eligibility.

## Required verification (none of these are local unit tests)

1. Server-side strict schema validation; controller credential passes for the
   exact Job and fails on each forbidden mutation. Verify actual admitted Pod,
   not the original request. Verify effective identity, groups, caps, read-only
   root, no projected token, no shared process namespace, and no usable host mounts.
2. Place controlled listening canaries at cluster Service and Pod IPs, on the
   worker-node address, and outside the cluster. First demonstrate that an
   appropriate positive-control Pod can reach each listener. Test the executor
   cannot reach these same targets using direct IPs and DNS, including
   Kubernetes API and controlled IPv4/IPv6 and link-local endpoints where
   supported. Verify a loopback control inside the workload still works.
   Demonstrate failure when runtime isolation is absent or eligibility drifts.
3. Load a pinned trusted fixture image into each eligible runtime. Its fixed
   entrypoint must hold execution until controller-side source streaming succeeds.
   Before source staging, use the stock Lore client to verify the immutable
   revision and strip Lore metadata and credentials. Send bounded source bytes
   over an operator-controlled API stream, not a job-accessible broker or
   Kubernetes Secret/ConfigMap. Verify immutable provenance, no execution before
   staging, and that a failed or interrupted handoff cannot start a job.
4. Verify runtime CPU/memory/PID limits and writable-byte limits empirically.
   Independently cap log bytes and kubelet log retention; tmpfs volume sizes
   and cgroup memory must bound working data while disk reservation/eviction is
   an operational backstop, not represented as a hard write quota. Stage only
   allowlisted artifact paths and validate bounded artifacts on the controller
   without following links or admitting special files.
5. Persist Job name, UID and fenced lease before publishing outputs. Test
   successful completion, failed staging, process/PID exhaustion, cancellation,
   deadline, lease loss/takeover, and controller crash/restart. Delete by
   immutable UID with foreground propagation. Verify stale attempts cannot
   publish status, log offsets or artifacts; verify absence of workload Pods
   after cleanup and that finished TTL is only a fallback.

A future CI job should run on an ephemeral VM without repository write access,
shared runner credentials, access to the release workflow, or write permissions
to other repositories. Its default test image must be pinned and controlled by
the test infrastructure. Do not expose a UI or advertise a scheduling
capability until the cluster gates above pass on supported infrastructure.

Official references: [kind configuration](https://kind.sigs.k8s.io/docs/user/configuration/),
[Kubernetes NetworkPolicy](https://kubernetes.io/docs/concepts/services-networking/network-policies/),
[PID limits](https://kubernetes.io/docs/concepts/policy/pid-limiting/),
[Jobs](https://kubernetes.io/docs/concepts/workloads/controllers/job/),
[ephemeral storage](https://kubernetes.io/docs/concepts/storage/ephemeral-storage/),
[gVisor networking](https://gvisor.dev/docs/user_guide/networking/),
[gVisor containerd options](https://gvisor.dev/docs/user_guide/containerd/configuration/).

## Opt-in smoke test for a provisioned cluster

The disposable cluster smoke test does not create a cluster or install a CNI.
Build the Linux fixture with CGO disabled, place the binary named
`sourcelab-job-gate` in a temporary build context with the scratch Dockerfile
from `internal/kubernetesexecutor/testfixture`, build it and preload the
registry-qualified digest into the kind container runtime. Do not use a mutable
tag or substitute the published Runner binary. The fixture exits after its
probe, not after running any repository code.

Pass these environment variables to the opt-in test:

| Variable suffix (prefix is `SOURCELAB_PROOF_`) | Value |
| --- | --- |
| `KUBECONFIG` | Explicit temporary kubeconfig path for this cluster only |
| `CONTEXT` | `kind-sourcelab-kube-proof-<random hex>`, with HTTPS API on an IP literal loopback |
| `NAMESPACE` | Dedicated `sourcelab-proof-*` sandbox namespace with the `ci-workload` tokenless service account |
| `RUNTIMECLASS`, `NODE_POOL` | Isolated runtime class and value of the protected runner node label |
| `IMAGE` | Preloaded registry-qualified fixture digest |
| `POSITIVE_NAMESPACE`, `POSITIVE_POD` | Separate `sourcelab-proof-*` namespace and running control Pod with the same fixture under a normally networked runtime |
| `API_TARGET`, `NODE_TARGET`, `EXTERNAL_TARGET` | Distinct non-loopback IP:port pairs in the disposable setup with a real listener; use owned fixtures, not production hosts |
| `DNS_NAME` | Controlled resolvable Service name ending in `.svc.cluster.local` |

Run `go test -count=1 -v -run '^TestDisposableCluster$' ./internal/kubernetesexecutor`.
Copy its stdout/stderr with cluster runtime version, CNI, per-node scope and
the proof topology. A skip is not a pass. Missing settings or missing positive
controls fail the test; nothing creates the namespace or applies policy for you.
The smoke probes are not a production credential/lease test or a comprehensive
proof of every network path, multiple nodes, PID limits, memory or cancellation.

### Hosted managed-namespace proof

The hosted draft invokes `scripts/kubernetes-executor/policy.yaml.template` only
after provisioning a throwaway cluster. The template is a test-specific,
fail-closed policy, not a production installer. It fixes the namespace,
controller and workload identities, image digest, RuntimeClass, CPU and memory
budgets, writable volumes and time limits, and denies spec updates. The
controller is given only Jobs create/get/list/watch/delete, Pods get/list/watch,
Pods/log get and Pods/exec get/create in its own namespace. The extra exec GET
is for a Kubernetes WebSocket upgrade; there are no attach or port-forward
permissions. The Job and Pod create admission paths verify the actor
independently of RBAC. The Pod only sees an immutable UID through the Downward
API and receives no Kubernetes API credential.

On a real deploy, operators remain responsible for protecting namespace labels,
admission registration, service account role bindings and the dedicated worker
configuration. A compromised Kubernetes control plane or namespace
administration authority is outside the runner workload trust boundary. This
test does not authorize accepting repository content, staging private Lore
sources, or releasing a workload before lease validation.

### Managed gate and external stock Lore integration callback

Set `SOURCELAB_TEST_ACTUAL_KUBE_GATE=1` when running the provisioning script.
The second phase builds the real fixed gate and uses the production policy renderer to pin its digest in a distinct
managed resource policy (1 CPU, 768 MiB memory, 256 MiB work, 128 MiB ephemeral
storage, 32 MiB temp, 1 MiB artifacts, 120s deadline, 300s finished TTL), then
tests staged synthetic source and lease refusal on the disposable cluster.
It uses a short-lived TokenRequest for the namespace-scoped controller; the
token and CA are never passed to the workload.

A trusted sibling CI job may call:

```sh
SOURCELAB_TEST_ACTUAL_KUBE_GATE=1 bash scripts/kubernetes-isolation-proof.sh /path/to/test [arg...]
```

The callback runs only after the real gate smoke passes. Its environment has
`SOURCELAB_PROOF_MANIFEST` (mode 0600 JSON; contains names, digests, budgets and
credential file paths, not credential values), and matching
`SOURCELAB_PROOF_ORIGIN`, `SOURCELAB_PROOF_CA_FILE`,
`SOURCELAB_PROOF_TOKEN_FILE`, `SOURCELAB_PROOF_NAMESPACE`,
`SOURCELAB_PROOF_RUNTIMECLASS`, `SOURCELAB_PROOF_NODE_POOL`,
`SOURCELAB_PROOF_IMAGE`, `SOURCELAB_PROOF_KUBECONFIG`, and
`SOURCELAB_PROOF_CONTEXT` environment variables. Workload service account is
`ci-workload`. The callback executes the given argv directly, not via eval.
The trap removes the cluster and files when the callback exits. Never run
this with production credentials or in a context derived from untrusted code.

For a cross-repository test of the exact product binary, provide both
`SOURCELAB_PROOF_GATE_BINARY` (canonical absolute path to a fixture-owned
regular, static Linux amd64 ELF, 1 KiB to 64 MiB) and
`SOURCELAB_PROOF_GATE_SHA256` (lowercase SHA-256 of that binary). The proof
verifies the copied binary before building the immutable OCI image. This is an
operator/test-side override, not a repository job or user-facing option.
