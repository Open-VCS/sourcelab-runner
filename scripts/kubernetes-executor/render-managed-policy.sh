#!/usr/bin/env bash
# Prints administrator-owned resources; never calls kubectl or reads credentials.
set -euo pipefail
if (( $# != 7 )); then
    echo "Usage: bash $0 NAMESPACE CONTROLLER_SA WORKLOAD_SA RUNTIME_CLASS NODE_POOL IMAGE_AT_SHA256 JOB_CONTROLLER_PRINCIPAL" >&2
    exit 2
fi
namespace=$1 controller=$2 workload=$3 runtime=$4 pool=$5 image=$6 job_controller=$7
dns='^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'
for value in "$namespace" "$controller" "$workload" "$runtime" "$pool"; do
    if [[ ! $value =~ $dns ]]; then echo "Expected an ASCII Kubernetes DNS label" >&2; exit 2; fi
done
if [[ $namespace == default || $namespace == kube-* || $controller == "$workload" ||
      $controller == default || $workload == default ]]; then
    echo "Dedicated namespace and distinct non-default service accounts are required" >&2
    exit 2
fi
if [[ ${#image} -gt 512 ||
      ! $image =~ ^[a-z0-9][a-z0-9.-]*(:[1-9][0-9]{0,4})?/[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*@sha256:[a-f0-9]{64}$ ]]; then
    echo "A registry-qualified immutable image digest is required" >&2
    exit 2
fi
case $job_controller in
    system:serviceaccount:kube-system:job-controller|system:kube-controller-manager) ;;
    *) echo "Unapproved Kubernetes Job controller identity" >&2; exit 2 ;;
esac
template=$(dirname -- "${BASH_SOURCE[0]}")/managed-policy.yaml.template
rendered=$(sed -e "s|__NAMESPACE__|$namespace|g" -e "s|__CONTROLLER_SA__|$controller|g" \
    -e "s|__WORKLOAD_SA__|$workload|g" -e "s|__RUNTIME_CLASS__|$runtime|g" \
    -e "s|__NODE_POOL__|$pool|g" -e "s|__IMAGE_DIGEST__|$image|g" \
    -e "s|__JOB_CONTROLLER__|$job_controller|g" \
    -e 's|__CPU__|1000m|g' -e 's|__MEMORY__|768Mi|g' -e 's|__ARTIFACTS_SIZE__|1Mi|g' \
    -e 's|__TEMP_SIZE__|32Mi|g' -e 's|__TIMEOUT_SECONDS__|120|g' -e 's|__TTL_SECONDS__|300|g' "$template")
if [[ $rendered =~ __[A-Z_]+__ ]]; then
    echo "Policy has an unresolved parameter" >&2
    exit 1
fi
printf '%s\n' "$rendered"
