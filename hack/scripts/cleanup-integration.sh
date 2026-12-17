#!/usr/bin/env bash
set -euo pipefail

NAMESPACE="${1:-integration-test}"
CR_RESOURCE="feastoperators.components.platform.opendatahub.io"
WAIT_POLLS="${CLEANUP_WAIT_POLLS:-30}"

terminating() {
  kubectl get "$1" -n "$2" \
    -o jsonpath='{range .items[?(@.metadata.deletionTimestamp)]}{.metadata.name}{"\n"}{end}' 2>/dev/null || true
}

delete_all() {
  local resource="$1" namespace="$2" name
  kubectl delete "$resource" --all -n "$namespace" --ignore-not-found --wait=false >/dev/null 2>&1 || true
  for _ in $(seq 1 "$WAIT_POLLS"); do
    [ -z "$(terminating "$resource" "$namespace")" ] && return 0
    sleep 2
  done
  for name in $(terminating "$resource" "$namespace"); do
    echo "Removing the finalizers of ${resource} ${name}: no controller released them"
    kubectl patch "$resource" "$name" -n "$namespace" --type=merge \
      -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1 || true
  done
}

echo "Cleaning up integration test resources..."

delete_all featurestores.feast.dev "${NAMESPACE}"

delete_all "${CR_RESOURCE}" "${NAMESPACE}"

for ns in $(kubectl get namespaces -o name 2>/dev/null | sed -n 's|^namespace/\(dch-lifecycle-.*\)|\1|p'); do
  delete_all dataconnectservices.dataconnecthub.opendatahub.io "$ns"
  delete_all configmaps "$ns"
  kubectl delete namespace "$ns" --ignore-not-found --wait=false >/dev/null 2>&1 || true
done

# Delete workload resources in test namespace
for resource in deployments services configmaps secrets serviceaccounts roles rolebindings; do
  delete_all "$resource" "${NAMESPACE}"
done

kubectl label namespace "${NAMESPACE}" opendatahub.io/feast- >/dev/null 2>&1 || true
kubectl label namespace rhoai-data-registry dataregistry.opendatahub.io/enabled- >/dev/null 2>&1 || true

# Delete cluster-scoped resources created by the controller
kubectl delete clusterroles -l platform.opendatahub.io/part-of=feastoperator --ignore-not-found 2>/dev/null || true
kubectl delete clusterrolebindings -l platform.opendatahub.io/part-of=feastoperator --ignore-not-found 2>/dev/null || true

# Delete test RBAC
kubectl delete clusterrole integration-test-role --ignore-not-found 2>/dev/null || true
kubectl delete clusterrolebinding integration-test-binding --ignore-not-found 2>/dev/null || true
kubectl delete clusterrole integration-test-manager-role --ignore-not-found 2>/dev/null || true
kubectl delete clusterrolebinding integration-test-manager-rolebinding --ignore-not-found 2>/dev/null || true

# Delete CRD (so next run installs fresh)
kubectl delete crd "${CR_RESOURCE}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
crd_terminating() {
  [ -n "$(kubectl get crd "${CR_RESOURCE}" -o jsonpath='{.metadata.deletionTimestamp}' 2>/dev/null || true)" ]
}
for _ in $(seq 1 "$WAIT_POLLS"); do
  crd_terminating || break
  sleep 2
done
if crd_terminating; then
  echo "CRD ${CR_RESOURCE} is still terminating; the next run cannot install it" >&2
  exit 1
fi

echo "Integration test cleanup complete."
