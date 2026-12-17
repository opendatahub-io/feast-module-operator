#!/usr/bin/env bash
set -euo pipefail

# Run the integration suite (test/integration, build tag `integration`) on a
# throwaway Kind cluster.
#
# The suite starts the controller manager in the test process, so it needs a
# real API server, and its readiness checks need a kubelet that runs the
# operand pods. Kind provides both without shared cluster credentials.
#
# Usage:
#   hack/scripts/kind-integration.sh up           # create and prepare the cluster
#   hack/scripts/kind-integration.sh test         # make test-integration against it
#   hack/scripts/kind-integration.sh diagnostics  # collect logs, events and status
#   hack/scripts/kind-integration.sh down         # delete the cluster
#   hack/scripts/kind-integration.sh run          # up + test; diagnostics on failure; always down
#
# Environment:
#   ODH_PLATFORM_TYPE            odh | rhoai | managed-rhoai (default odh)
#   INTEGRATION_TEST_NAMESPACE   Namespace the suite uses (default integration-test)
#   CONTAINER_TOOL               docker or podman (default docker)
#   KIND_BIN                     kind binary (default kind)
#   KIND_INTEGRATION_CLUSTER     Kind cluster name (default feast-module-integration)
#   KIND_INTEGRATION_NODE_IMAGE  Kind node image, pinned by digest
#   KIND_INTEGRATION_DIR         Work directory: kubeconfig and artifacts
#                                (default bin/kind-integration)
#   KIND_INTEGRATION_ARTIFACTS   Where test output and diagnostics go
#                                (default $KIND_INTEGRATION_DIR/artifacts)
#   KIND_INTEGRATION_KEEP=1      `run` keeps the cluster after it finishes
#
# Versions are pinned here and in .github/workflows/integration-kind.yml.
# docs/integration-tests-kind.md lists them and explains each choice.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
cd "$PROJECT_ROOT"

MODE="${1:-}"

# Kind v0.33.0 builds this image. Kubernetes 1.37 matches the k8s.io/client-go
# minor version in go.mod. Bump both together, by reviewed change.
KIND_EXPECTED_VERSION="v0.33.0"
KIND_INTEGRATION_NODE_IMAGE="${KIND_INTEGRATION_NODE_IMAGE:-kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5}"

# Same pinned bundle as the e2e in scripts/validate-build.sh. The controller
# owns ServiceMonitors, so its manager cannot sync its cache without this CRD.
SERVICEMONITOR_CRDS_URL="${SERVICEMONITOR_CRDS_URL:-https://github.com/prometheus-operator/prometheus-operator/releases/download/v0.80.1/stripped-down-crds.yaml}"
SERVICEMONITOR_CRDS_SHA256="${SERVICEMONITOR_CRDS_SHA256:-2948db44666044f0f5639649dc21b13bd403545562797c3a4d9bd76efab9e8dd}"

ODH_PLATFORM_TYPE="${ODH_PLATFORM_TYPE:-odh}"
INTEGRATION_TEST_NAMESPACE="${INTEGRATION_TEST_NAMESPACE:-integration-test}"
CONTAINER_TOOL="${CONTAINER_TOOL:-docker}"
KIND_BIN="${KIND_BIN:-kind}"
KIND_INTEGRATION_CLUSTER="${KIND_INTEGRATION_CLUSTER:-feast-module-integration}"
KIND_INTEGRATION_DIR="${KIND_INTEGRATION_DIR:-${PROJECT_ROOT}/bin/kind-integration}"
KIND_INTEGRATION_ARTIFACTS="${KIND_INTEGRATION_ARTIFACTS:-${KIND_INTEGRATION_DIR}/artifacts}"

# Never read or change the caller's kubeconfig. Every kubectl, make and go test
# call below talks to this cluster only.
export KUBECONFIG="${KIND_INTEGRATION_DIR}/kubeconfig"

info() { printf 'ℹ️  %s\n' "$*"; }
pass() { printf '✅ %s\n' "$*"; }
warn() { printf '⚠️  %s\n' "$*"; }
err()  { printf '❌ %s\n' "$*" >&2; }

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    err "required command not found: $1"
    exit 1
  fi
}

kind_cmd() {
  KIND_EXPERIMENTAL_PROVIDER="$CONTAINER_TOOL" "$KIND_BIN" "$@"
}

verify_sha256() {
  local expected="$1" file="$2" actual
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$file" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "$file" | awk '{print $1}')"
  else
    err "no SHA-256 tool available (need sha256sum or shasum)"
    return 1
  fi
  if [ "$actual" != "$expected" ]; then
    err "SHA-256 mismatch for $(basename "$file"): expected $expected, got $actual"
    return 1
  fi
}

cluster_exists() {
  kind_cmd get clusters 2>/dev/null | grep -Fxq "$KIND_INTEGRATION_CLUSTER"
}

# The feastoperator overlay the module selects for ODH_PLATFORM_TYPE. Mirrors
# OverlayFor in internal/controller/feastoperator/feastoperator.go.
feast_overlay() {
  case "$ODH_PLATFORM_TYPE" in
    rhoai | managed-rhoai) echo rhoai ;;
    *) echo odh ;;
  esac
}

overlay_param() {
  sed -n "s/^$1=//p" "config/manifests/feastoperator/overlays/$(feast_overlay)/params.env"
}

operand_image() {
  overlay_param RELATED_IMAGE_FEAST_OPERATOR
}

check_prerequisites() {
  require_cmd "$KIND_BIN"
  require_cmd "$CONTAINER_TOOL"
  require_cmd kubectl
  case "$CONTAINER_TOOL" in
    docker | podman) ;;
    *)
      err "CONTAINER_TOOL must be docker or podman for Kind; got ${CONTAINER_TOOL}"
      exit 1
      ;;
  esac
}

wait_crd_established() {
  local crd="$1" status=""
  # `kubectl wait --for=condition` fails on a CRD whose status the API server
  # has not written yet, so poll the condition instead.
  for _ in $(seq 1 60); do
    status="$(kubectl get crd "$crd" \
      -o jsonpath='{.status.conditions[?(@.type=="Established")].status}' 2>/dev/null || true)"
    if [ "$status" = "True" ]; then
      return 0
    fi
    sleep 2
  done
  err "CRD ${crd} did not become Established"
  return 1
}

cmd_up() {
  check_prerequisites
  require_cmd curl
  require_cmd openssl

  local version
  version="$(kind_cmd version 2>/dev/null | awk '{print $2}')"
  if [ "$version" != "$KIND_EXPECTED_VERSION" ]; then
    warn "kind ${version:-<unknown>} found; ${KIND_INTEGRATION_NODE_IMAGE%%@*} is built for kind ${KIND_EXPECTED_VERSION}"
  fi

  if cluster_exists; then
    err "Kind cluster ${KIND_INTEGRATION_CLUSTER} already exists; run '$0 down' or set KIND_INTEGRATION_CLUSTER"
    exit 1
  fi

  mkdir -p "$KIND_INTEGRATION_DIR" "$KIND_INTEGRATION_ARTIFACTS"

  info "Creating Kind cluster ${KIND_INTEGRATION_CLUSTER} (${KIND_INTEGRATION_NODE_IMAGE%%@*})..."
  kind_cmd create cluster \
    --name "$KIND_INTEGRATION_CLUSTER" \
    --image "$KIND_INTEGRATION_NODE_IMAGE" \
    --kubeconfig "$KUBECONFIG" \
    --wait 180s

  kubectl wait --for=condition=Ready nodes --all --timeout=180s
  kubectl -n kube-system rollout status deployment/coredns --timeout=180s
  pass "cluster ${KIND_INTEGRATION_CLUSTER} is ready"

  info "Installing the prometheus-operator CRDs (the controller owns ServiceMonitors)..."
  local bundle
  bundle="${KIND_INTEGRATION_DIR}/servicemonitor-crds.yaml"
  curl -fsSL -o "$bundle" "$SERVICEMONITOR_CRDS_URL"
  verify_sha256 "$SERVICEMONITOR_CRDS_SHA256" "$bundle"
  # Server-side apply: these CRDs exceed the client-side apply annotation limit.
  kubectl apply --server-side -f "$bundle" >/dev/null
  wait_crd_established servicemonitors.monitoring.coreos.com
  pass "ServiceMonitor CRD is established"

  # Pull images before the suite starts. Its readiness checks wait 90 seconds
  # (3 minutes for the FeatureStore), and a cold pull on a shared runner should
  # not use them up.
  local images=() image node nodes
  image="$(operand_image)"
  if [ -z "$image" ]; then
    err "no RELATED_IMAGE_FEAST_OPERATOR in the $(feast_overlay) overlay params.env"
    exit 1
  fi
  images+=("$image")
  # TestNamespaceLabelAfterReconciliation creates a FeatureStore, which runs
  # the feature-server image. It skips that step for upstream feast-dev
  # operator builds, which never set the namespace label.
  if [[ "$image" != quay.io/feastdev/* ]]; then
    image="$(overlay_param RELATED_IMAGE_FEATURE_SERVER)"
    if [ -z "$image" ]; then
      err "no RELATED_IMAGE_FEATURE_SERVER in the $(feast_overlay) overlay params.env"
      exit 1
    fi
    images+=("$image")
  fi
  nodes="$(kind_cmd get nodes --name "$KIND_INTEGRATION_CLUSTER")"
  for image in "${images[@]}"; do
    info "Pre-pulling ${image}..."
    while IFS= read -r node; do
      [ -n "$node" ] || continue
      "$CONTAINER_TOOL" exec "$node" crictl pull "$image" >/dev/null
    done <<< "$nodes"
  done
  pass "test images are present on every node"
}

cmd_test() {
  require_cmd kubectl
  require_cmd make
  require_cmd go
  require_cmd openssl

  if ! kubectl cluster-info >/dev/null 2>&1; then
    err "no reachable cluster at ${KUBECONFIG}; run '$0 up' first"
    exit 1
  fi

  mkdir -p "$KIND_INTEGRATION_ARTIFACTS"
  info "Running make test-integration (ODH_PLATFORM_TYPE=${ODH_PLATFORM_TYPE})..."
  make test-integration \
    ODH_PLATFORM_TYPE="$ODH_PLATFORM_TYPE" \
    INTEGRATION_TEST_NAMESPACE="$INTEGRATION_TEST_NAMESPACE" \
    2>&1 | tee "${KIND_INTEGRATION_ARTIFACTS}/test-output.log"
  pass "integration suite passed (ODH_PLATFORM_TYPE=${ODH_PLATFORM_TYPE})"
}

# Best effort: every command runs even when an earlier one fails.
cmd_diagnostics() {
  local out="$KIND_INTEGRATION_ARTIFACTS"
  mkdir -p "$out/namespaces"
  info "Collecting diagnostics into ${out}..."
  (
    set +e +o pipefail

    kind_cmd export logs "$out/kind-logs" --name "$KIND_INTEGRATION_CLUSTER" >/dev/null 2>&1

    kubectl get nodes -o wide > "$out/nodes.txt" 2>&1
    kubectl get all -A -o wide > "$out/all-resources.txt" 2>&1
    kubectl get events -A --sort-by=.lastTimestamp > "$out/events.txt" 2>&1
    kubectl get crd > "$out/crds.txt" 2>&1
    kubectl get namespaces -o yaml > "$out/namespaces.yaml" 2>&1
    kubectl get feastoperators.components.platform.opendatahub.io -A -o yaml > "$out/feastoperators.yaml" 2>&1
    kubectl get featurestores.feast.dev -A -o yaml > "$out/featurestores.yaml" 2>&1
    kubectl get clusterroles,clusterrolebindings -l platform.opendatahub.io/part-of=feastoperator -o yaml \
      > "$out/cluster-rbac.yaml" 2>&1

    local ns pod
    for ns in "$INTEGRATION_TEST_NAMESPACE" rhoai-data-registry \
      $(kubectl get namespaces -o name 2>/dev/null | sed -n 's|^namespace/\(dch-lifecycle-.*\)|\1|p'); do
      kubectl get namespace "$ns" >/dev/null 2>&1 || continue
      mkdir -p "$out/namespaces/$ns"
      kubectl -n "$ns" get deploy,rs,pod,svc,cm,sa,role,rolebinding,networkpolicy,servicemonitor,job -o yaml \
        > "$out/namespaces/$ns/resources.yaml" 2>&1
      # Names only: Secret data stays out of the artifacts.
      kubectl -n "$ns" get secrets > "$out/namespaces/$ns/secrets.txt" 2>&1
      kubectl -n "$ns" get events --sort-by=.lastTimestamp > "$out/namespaces/$ns/events.txt" 2>&1
      kubectl -n "$ns" describe pods > "$out/namespaces/$ns/pods-describe.txt" 2>&1
      for pod in $(kubectl -n "$ns" get pods -o name 2>/dev/null); do
        kubectl -n "$ns" logs "$pod" --all-containers --prefix \
          > "$out/namespaces/$ns/${pod#pod/}.log" 2>&1
        kubectl -n "$ns" logs "$pod" --all-containers --prefix --previous \
          > "$out/namespaces/$ns/${pod#pod/}.previous.log" 2>&1
      done
    done
  ) || true
  pass "diagnostics written to ${out}"
}

cmd_down() {
  require_cmd "$KIND_BIN"
  if cluster_exists; then
    info "Deleting Kind cluster ${KIND_INTEGRATION_CLUSTER}..."
    kind_cmd delete cluster --name "$KIND_INTEGRATION_CLUSTER" --kubeconfig "$KUBECONFIG"
  else
    info "Kind cluster ${KIND_INTEGRATION_CLUSTER} does not exist; nothing to delete"
  fi
  rm -f "$KUBECONFIG"
}

run_finish() {
  local status=$?
  trap - EXIT
  if [ "$status" -ne 0 ]; then
    err "integration run failed (exit ${status})"
    cmd_diagnostics || true
  fi
  if [ "${KIND_INTEGRATION_KEEP:-0}" = "1" ]; then
    warn "KIND_INTEGRATION_KEEP=1: leaving cluster ${KIND_INTEGRATION_CLUSTER}; KUBECONFIG=${KUBECONFIG}"
  else
    cmd_down || true
  fi
  exit "$status"
}

cmd_run() {
  check_prerequisites
  # Refuse before the trap is set, so a name clash never deletes a cluster
  # this run did not create.
  if cluster_exists; then
    err "Kind cluster ${KIND_INTEGRATION_CLUSTER} already exists; run '$0 down' or set KIND_INTEGRATION_CLUSTER"
    exit 1
  fi
  trap run_finish EXIT
  trap 'exit 130' INT TERM
  cmd_up
  cmd_test
}

case "$MODE" in
  up)          cmd_up ;;
  test)        cmd_test ;;
  diagnostics) cmd_diagnostics ;;
  down)        cmd_down ;;
  run)         cmd_run ;;
  *)
    echo "Usage: $0 <up|test|diagnostics|down|run>" >&2
    exit 2
    ;;
esac
