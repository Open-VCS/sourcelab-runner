#!/usr/bin/env bash
set -euo pipefail
render=$(dirname -- "${BASH_SOURCE[0]}")/render-managed-policy.sh
export LC_ALL=C
image=registry.example.test/ci/gate@sha256:$(printf '%064d' 1)
rendered=$(bash "$render" build-ci ci-operator ci-build network-off repo-pool "$image" system:serviceaccount:kube-system:job-controller)
for expected in 'namespace: build-ci' 'name: ci-operator' 'name: ci-build' 'failurePolicy: Fail' \
                'serviceaccount:build-ci:ci-operator' 'network-off' 'repo-pool' '"kubernetes.io/arch": "amd64"' \
                'activeDeadlineSeconds == 120' 'ttlSecondsAfterFinished == 300' \
                'quantity("1000m")' 'quantity("768Mi")' 'sizeLimit == "1Mi"' 'sizeLimit == "32Mi"' "$image"; do
    grep -Fq "$expected" <<< "$rendered"
done
[[ ! $rendered =~ sourcelab-proof|registry\.invalid|__ ]]
reject() {
    if bash "$render" "$@" >/dev/null 2>&1; then echo "Accepted invalid policy input" >&2; return 1; fi
}
reject default ci-operator ci-build network-off repo-pool "$image" system:kube-controller-manager
reject kube-system ci-operator ci-build network-off repo-pool "$image" system:kube-controller-manager
reject build-ci ci-build ci-build network-off repo-pool "$image" system:kube-controller-manager
reject build-ci ci-operator ci-build 'runtime|unsafe' repo-pool "$image" system:kube-controller-manager
reject build-ci ci-operator ci-build network-off repo-pool 'registry.example.test/ci/gate:latest' system:kube-controller-manager
reject build-ci ci-operator ci-build network-off repo-pool "$image" 'system:masters'
