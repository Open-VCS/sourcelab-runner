# Sourced by kubernetes-isolation-proof.sh only on an opt-in trusted
# hosted scope after the fixture-only checks have succeeded.
verify_staged_source() {
    local dir=$temp/staged-image tag=registry.invalid/proof/staged:v1 staged_digest staged_image
    mkdir "$dir"
    if [[ -n ${SOURCELAB_PROOF_GATE_BINARY:-} || -n ${SOURCELAB_PROOF_GATE_SHA256:-} ]]; then
        local path=${SOURCELAB_PROOF_GATE_BINARY:-} sha=${SOURCELAB_PROOF_GATE_SHA256:-}
        if [[ $path != /* || ! -f $path || -L $path || $(realpath -e -- "$path") != "$path" ||
              ! $sha =~ ^[a-f0-9]{64}$ ]]; then
            echo "Prebuilt gate proof requires a canonical absolute regular file and its SHA-256" >&2
            return 1
        fi
        local size
        size=$(stat -c %s -- "$path")
        if (( size < 1024 || size > 67108864 )); then
            echo "Prebuilt gate proof image outside accepted binary size" >&2
            return 1
        fi
        cp -- "$path" "$dir/sourcelab-job-gate"
        printf '%s  %s\n' "$sha" "$dir/sourcelab-job-gate" | sha256sum --check --strict
        if ! readelf -hW "$dir/sourcelab-job-gate" | grep -Eq 'Machine:.*Advanced Micro Devices X86-64' ||
            ! readelf -hW "$dir/sourcelab-job-gate" | grep -Eq 'Class:.*ELF64' ||
            readelf -lW "$dir/sourcelab-job-gate" | grep -Eq '(^|[[:space:]])INTERP([[:space:]]|$)' ||
            readelf -dW "$dir/sourcelab-job-gate" | grep -q NEEDED; then
            echo "Prebuilt gate must be a static Linux amd64 ELF" >&2
            return 1
        fi
    else
        CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
            -o "$dir/sourcelab-job-gate" ./cmd/sourcelab-job-gate
    fi
    cp scripts/kubernetes-executor/Dockerfile.gate-proof "$dir/Dockerfile"
    docker build --network=none -t "$tag" "$dir"
    kind load docker-image --name "$cluster" "$tag"
    staged_digest=$(docker exec "$cluster-worker" ctr -n k8s.io images ls | awk -v ref="$tag" '$1 == ref {print $3}')
    [[ $staged_digest =~ ^sha256:[0-9a-f]{64}$ ]]
    staged_image="registry.invalid/proof/staged@$staged_digest"
    docker exec "$cluster-worker" ctr -n k8s.io images tag "$tag" "$staged_image"

    [[ $staged_image =~ ^registry\.invalid/proof/staged@sha256:[0-9a-f]{64}$ ]]
    # Activate the product renderer while the old policy still denies the
    # new image, then remove the fixture policy. No unguarded transition.
    bash scripts/kubernetes-executor/render-managed-policy.sh \
        "$ns" ci-controller ci-workload proof-isolated isolated "$staged_image" \
        system:serviceaccount:kube-system:job-controller |
        kubectl apply --validate=strict -f -
    kubectl delete validatingadmissionpolicybinding sourcelab-proof-immutable-workloads
    kubectl delete validatingadmissionpolicy sourcelab-proof-immutable-workloads
    (
        umask 077
        kubectl config view --minify --flatten --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' |
            base64 --decode > "$temp/staged-ca.pem"
        kubectl -n "$ns" create token ci-controller --duration=900s > "$temp/staged-token"
    )
    run_staged_cluster_command() {
        SOURCELAB_STAGED_PROOF=1 \
        SOURCELAB_PROOF_KUBECONFIG="$KUBECONFIG" \
        SOURCELAB_PROOF_CONTEXT="kind-$cluster" \
        SOURCELAB_PROOF_ORIGIN="$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')" \
        SOURCELAB_PROOF_NAMESPACE="$ns" \
        SOURCELAB_PROOF_RUNTIMECLASS=proof-isolated \
        SOURCELAB_PROOF_NODE_POOL=isolated \
        SOURCELAB_PROOF_IMAGE="$staged_image" \
        SOURCELAB_PROOF_CA_FILE="$temp/staged-ca.pem" \
        SOURCELAB_PROOF_TOKEN_FILE="$temp/staged-token" \
        SOURCELAB_PROOF_MANIFEST="$temp/staged-proof.json" \
            "$@"
    }
    run_staged_cluster_command python3 - <<'PYTHON'
import json, os
keys = ("KUBECONFIG", "CONTEXT", "ORIGIN", "NAMESPACE", "RUNTIMECLASS",
        "NODE_POOL", "IMAGE", "CA_FILE", "TOKEN_FILE")
fd = os.open(os.environ["SOURCELAB_PROOF_MANIFEST"], os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
with os.fdopen(fd, "w", encoding="utf-8") as f:
    result = {key.lower(): os.environ["SOURCELAB_PROOF_" + key] for key in keys}
    result.update(service_account="ci-workload", milli_cpu=1000, memory_mib=768,
                  work_mib=256, ephemeral_mib=128, temp_mib=32, artifacts_mib=1,
                  deadline_seconds=120, finished_ttl_seconds=300)
    json.dump(result, f)
    f.write("\n")
PYTHON
    run_staged_cluster_command go test -count=1 -v -run '^TestDisposableStagedCluster$' ./internal/kubernetesexecutor
    if (( $# != 0 )); then run_staged_cluster_command "$@"; fi
}
