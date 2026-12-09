#!/usr/bin/env bash
set -Eeuo pipefail
readonly node_image=kindest/node:v1.35.0@sha256:452d707d4862f52530247495d180205e029056831160e22870e37e3f6c1ac31f
readonly fixture_tag=registry.invalid/proof/fixture:v1
readonly cluster=sourcelab-kube-proof-$(openssl rand -hex 6)
readonly temp=$(mktemp -d)
export KUBECONFIG="$temp/kubeconfig"
export PATH="$temp:$PATH"
cleanup() {
    local rc=$?
    trap - EXIT
    if (( rc != 0 )); then
        kubectl get pods,jobs -A -o wide || :
        kubectl get events -A --sort-by=.lastTimestamp | tail -60 || :
        docker exec "$cluster-worker" journalctl -u containerd -u kubelet --no-pager -n 80 || :
    fi
    docker rm -f "$cluster-external" >/dev/null 2>&1 || :
    if command -v kind >/dev/null; then kind delete cluster --name "$cluster" || :; fi
    rm -rf "$temp"
    exit "$rc"
}
trap cleanup EXIT

download() {
    local url=$1 hash=$2 dest=$3
    curl --retry 2 --connect-timeout 10 --max-time 150 --proto '=https' -fsSL "$url" -o "$dest"
    printf '%s  %s\n' "$hash" "$dest" | sha256sum --check --strict
}
download 'https://github.com/kubernetes-sigs/kind/releases/download/v0.31.0/kind-linux-amd64' eb244cbafcc157dff60cf68693c14c9a75c4e6e6fedaf9cd71c58117cb93e3fa "$temp/kind"
download 'https://dl.k8s.io/release/v1.35.0/bin/linux/amd64/kubectl' a2e984a18a0c063279d692533031c1eff93a262afcc0afdc517375432d060989 "$temp/kubectl"
download 'https://github.com/google/gvisor/releases/download/release-20261207.2/gvisor-x86_64.tar.bz2' 9c3e6a9192bb0e4b50ab2573cd56180c2c0f7fa5213d4cf5f0c48711dbd5575f "$temp/gvisor.tar.bz2"
chmod 0755 "$temp/kind" "$temp/kubectl"
mkdir -p "$temp/gvisor" "$temp/fixture"
tar -xjf "$temp/gvisor.tar.bz2" -C "$temp/gvisor"
runsc=$(find "$temp/gvisor" -type f -name runsc)
shim=$(find "$temp/gvisor" -type f -name containerd-shim-runsc-v1)
[[ -x $runsc && -x $shim && -d $(dirname "$runsc")/gvisor-bin ]]

cat > "$temp/kind.yaml" <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  apiServerAddress: "127.0.0.1"
nodes:
  - role: control-plane
  - role: worker
kubeadmConfigPatches:
  - |
    kind: KubeletConfiguration
    podPidsLimit: 256
containerdConfigPatches:
  - |
    [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.proof-runsc]
      runtime_type = "io.containerd.runsc.v1"
      pod_annotations = ["dev.gvisor.empty-dir.work.force-shared", "dev.gvisor.empty-dir.artifacts.force-shared", "dev.gvisor.empty-dir.tmp.force-shared"]
      [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.proof-runsc.options]
        TypeUrl = "io.containerd.runsc.v1.options"
        ConfigPath = "/etc/containerd/proof-runsc.toml"
YAML
kind create cluster --name "$cluster" --image "$node_image" --config "$temp/kind.yaml" --wait 90s

docker cp "$runsc" "$cluster-worker:/usr/local/bin/runsc"
docker cp "$shim" "$cluster-worker:/usr/local/bin/containerd-shim-runsc-v1"
docker cp "$(dirname "$runsc")/gvisor-bin" "$cluster-worker:/usr/local/bin/gvisor-bin"
cat > "$temp/proof-runsc.toml" <<'TOML'
[runsc_config]
network = "none"
platform = "systrap"
TOML
docker cp "$temp/proof-runsc.toml" "$cluster-worker:/etc/containerd/proof-runsc.toml"
docker exec "$cluster-worker" /usr/local/bin/runsc --version
docker exec "$cluster-worker" systemctl restart containerd kubelet
kubectl wait "node/$cluster-worker" --for=condition=Ready --timeout=60s
kubectl label "node/$cluster-worker" sourcelab.dev.node-restriction.kubernetes.io/runner-pool=isolated --overwrite

CGO_ENABLED=0 go build -trimpath -o "$temp/fixture/sourcelab-job-gate" ./internal/kubernetesexecutor/testfixture
cp internal/kubernetesexecutor/testfixture/Dockerfile "$temp/fixture/"
touch "$temp/fixture/rootfs-canary"
docker build --network=none -t "$fixture_tag" "$temp/fixture/"
kind load docker-image --name "$cluster" "$fixture_tag"
digest=$(docker exec "$cluster-worker" ctr -n k8s.io images ls | awk -v ref="$fixture_tag" '$1 == ref {print $3}')
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]]
image="registry.invalid/proof/fixture@$digest"
docker exec "$cluster-worker" ctr -n k8s.io images tag "$fixture_tag" "$image"

# Two local positive-control listeners, neither published nor on the internet.
docker cp "$temp/fixture/sourcelab-job-gate" "$cluster-worker:/usr/local/bin/sourcelab-proof-listener"
docker exec -d "$cluster-worker" /usr/local/bin/sourcelab-proof-listener listen
docker run --rm -d --name "$cluster-external" --network kind --read-only \
    --cap-drop ALL --security-opt no-new-privileges --pids-limit 64 --memory 64m \
    "$fixture_tag" listen
node_ip=$(docker inspect --format '{{.NetworkSettings.Networks.kind.IPAddress}}' "$cluster-worker")
external_ip=$(docker inspect --format '{{.NetworkSettings.Networks.kind.IPAddress}}' "$cluster-external")
api_target=$(kubectl get svc kubernetes -n default -o jsonpath='{.spec.clusterIP}')

cat <<YAML | kubectl apply --validate=strict -f -
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: proof-isolated
handler: proof-runsc
---
apiVersion: v1
kind: Namespace
metadata:
  name: sourcelab-proof-workload
  labels:
    pod-security.kubernetes.io/enforce: restricted
    pod-security.kubernetes.io/enforce-version: v1.35
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: ci-workload
  namespace: sourcelab-proof-workload
automountServiceAccountToken: false
---
apiVersion: v1
kind: Namespace
metadata:
  name: sourcelab-proof-control
---
apiVersion: v1
kind: Pod
metadata:
  name: control
  namespace: sourcelab-proof-control
spec:
  nodeName: $cluster-worker
  automountServiceAccountToken: false
  containers:
    - name: control
      image: $image
      imagePullPolicy: Never
      args: ["listen"]
YAML
kubectl wait -n sourcelab-proof-control pod/control --for=condition=Ready --timeout=45s

# No sed interpolation is allowed unless the locally loaded image is exactly
# the repository and SHA-256 reference constructed and validated above.
[[ $image =~ ^registry\.invalid/proof/fixture@sha256:[0-9a-f]{64}$ ]]
# Trusted, enumerated profiles only; no variable can supply arbitrary CEL.
apply_proof_policy() {
    local pin=$1 profile=$2 cpu mem artifacts tmp deadline ttl
    [[ $pin =~ ^registry\.invalid/proof/(fixture|staged)@sha256:[0-9a-f]{64}$ ]]
    case $profile in
        fixture) cpu=500m; mem=1Gi; artifacts=64Mi; tmp=16Mi; deadline=90; ttl=60 ;;
        managed) cpu=1000m; mem=768Mi; artifacts=1Mi; tmp=32Mi; deadline=120; ttl=300 ;;
        *) echo "invalid proof policy profile" >&2; return 1 ;;
    esac
    sed -e "s|__IMAGE_DIGEST__|$pin|g" -e "s|__CPU__|$cpu|g" -e "s|__MEMORY__|$mem|g" \
        -e "s|__ARTIFACTS_SIZE__|$artifacts|g" -e "s|__TEMP_SIZE__|$tmp|g" \
        -e "s|__TIMEOUT_SECONDS__|$deadline|g" -e "s|__TTL_SECONDS__|$ttl|g" \
        scripts/kubernetes-executor/policy.yaml.template | kubectl apply --validate=strict -f -
}
apply_proof_policy "$image" fixture
controller=system:serviceaccount:sourcelab-proof-workload:ci-controller
workload=system:serviceaccount:sourcelab-proof-workload:ci-workload
unrelated=system:serviceaccount:sourcelab-proof-control:default
ns=sourcelab-proof-workload
can() { kubectl auth can-i --quiet --as "$1" -n "$ns" "${@:2}"; }
can "$controller" create jobs
can "$controller" create pods --subresource=exec
can "$controller" get pods --subresource=exec
can "$controller" get pods --subresource=log
for principal in "$controller" "$workload" "$unrelated"; do
    for resource in secrets roles rolebindings networkpolicies serviceaccounts; do
        if can "$principal" create "$resource" || can "$principal" get "$resource"; then
            echo "unexpected permissions: $principal on $resource" >&2; exit 1
        fi
    done
    for sub in token; do
        if can "$principal" create serviceaccounts --subresource="$sub"; then
            echo "unexpected token minting permission for $principal" >&2; exit 1
        fi
    done
    if can "$principal" create pods || can "$principal" update pods --subresource=ephemeralcontainers ||
        can "$principal" create pods --subresource=attach || can "$principal" create pods --subresource=portforward; then
        echo "unexpected Pod control permission for $principal" >&2; exit 1
    fi
done
for principal in "$workload" "$unrelated"; do
    if can "$principal" create jobs || can "$principal" get pods || can "$principal" create pods --subresource=exec; then
        echo "unexpected runner workload permission for $principal" >&2; exit 1
    fi
done
if kubectl auth can-i --quiet --as "$controller" get pods -n sourcelab-proof-control ||
    kubectl auth can-i --quiet --as "$controller" update runtimeclasses ||
    kubectl auth can-i --quiet --as "$controller" update validatingadmissionpolicies; then
    echo "controller was granted out-of-scope access" >&2; exit 1
fi

SOURCELAB_PROOF_CONTROLLER="$controller" \
SOURCELAB_PROOF_KUBECONFIG="$KUBECONFIG" \
SOURCELAB_PROOF_CONTEXT="kind-$cluster" \
SOURCELAB_PROOF_NAMESPACE=sourcelab-proof-workload \
SOURCELAB_PROOF_RUNTIMECLASS=proof-isolated \
SOURCELAB_PROOF_NODE_POOL=isolated \
SOURCELAB_PROOF_IMAGE="$image" \
SOURCELAB_PROOF_POSITIVE_POD=control \
SOURCELAB_PROOF_POSITIVE_NAMESPACE=sourcelab-proof-control \
SOURCELAB_PROOF_DNS_NAME=kubernetes.default.svc.cluster.local \
SOURCELAB_PROOF_API_TARGET="$api_target:443" \
SOURCELAB_PROOF_NODE_TARGET="$node_ip:8080" \
SOURCELAB_PROOF_EXTERNAL_TARGET="$external_ip:8080" \
go test -count=1 -v -run '^TestDisposableCluster$' ./internal/kubernetesexecutor

if [[ ${SOURCELAB_TEST_ACTUAL_KUBE_GATE:-0} == 1 ]]; then
    # shellcheck source=scripts/kubernetes-executor/verify-staged-source.sh
    source scripts/kubernetes-executor/verify-staged-source.sh
    verify_staged_source "$@"
fi
