# Integration tests on Kind

`.github/workflows/integration-kind.yml` runs the integration suite
(`test/integration`, build tag `integration`) on every pull request. It uses a
throwaway Kind cluster on the GitHub runner, so it needs no shared cluster and
no credentials.

`make test` skips this package. The suite needs a real API server: it starts
the controller manager inside the test process. It also needs a kubelet: it
waits for the operand Deployment to have ready pods.

The suite covers what the e2e suite (`make test-e2e`) does not: changes after
install (selector migration, capability toggles, deletes, finalizers), the Data
Connect Hub lifecycle, and a real FeatureStore. The e2e suite already checks a
fresh Helm install, so the integration suite does not repeat those checks.

The manager in the test runs with the module operator's own RBAC, not the
kubeconfig's cluster-admin rights. The suite copies `config/rbac/role.yaml`
(generated from the `+kubebuilder:rbac` markers) to the ClusterRole
`integration-test-manager-role`, binds it to the ServiceAccount
`integration-test-manager`, and the manager impersonates that ServiceAccount.
If the operator needs a permission the markers do not grant, the reconcile
fails with `Forbidden` and the test fails. This covers the Data Connect Hub
path, which the e2e suite never installs. The test's own client stays cluster
admin, because it creates objects the operator may not create.

`hack/scripts/kind-integration.sh` does all the work. The workflow and the
local commands below call the same script.

## Run it locally

You need: `kind` v0.33.0, `docker` or `podman`, `kubectl`, Go (the version in
`go.mod`), `make`, `curl` and `openssl`.

One command creates the cluster, runs the suite, collects diagnostics if it
fails, and deletes the cluster:

```bash
make test-integration-kind
```

```bash
make test-integration-kind ODH_PLATFORM_TYPE=rhoai
```

The same steps the CI job runs, one at a time:

```bash
./hack/scripts/kind-integration.sh up
```

```bash
./hack/scripts/kind-integration.sh test
```

```bash
./hack/scripts/kind-integration.sh diagnostics
```

```bash
./hack/scripts/kind-integration.sh down
```

Notes:

- The script writes its own kubeconfig to `bin/kind-integration/kubeconfig`. It
  never reads or changes `~/.kube/config`. To look at the cluster yourself, run
  `export KUBECONFIG=bin/kind-integration/kubeconfig`.
- Use `CONTAINER_TOOL=podman` for podman.
- Other settings: `INTEGRATION_TEST_NAMESPACE` (default `integration-test`),
  `KIND_BIN`, `KIND_INTEGRATION_CLUSTER` (default `feast-module-integration`),
  `KIND_INTEGRATION_DIR` (default `bin/kind-integration`) and
  `KIND_INTEGRATION_ARTIFACTS` (default `$KIND_INTEGRATION_DIR/artifacts`).
- `KIND_INTEGRATION_KEEP=1 make test-integration-kind` keeps the cluster after
  the run, so you can inspect it. Delete it later with `down`.
- `up` refuses to reuse a cluster that already exists. Every run starts clean.

## Pinned versions

| What | Version | Where |
| --- | --- | --- |
| kind | v0.33.0, linux-amd64 SHA-256 checked | `IT_KIND_VERSION`, `IT_KIND_SHA256` in the workflow |
| Kind node image | `kindest/node:v1.37.0@sha256:a1ed56cf…` (Kubernetes 1.37.0) | `KIND_INTEGRATION_NODE_IMAGE` in the script |
| prometheus-operator CRDs | v0.80.1 `stripped-down-crds.yaml`, SHA-256 checked | the script (same pin as `scripts/validate-build.sh`) |
| Go | from `go.mod` (`GOTOOLCHAIN=local`) | `actions/setup-go` |
| Runner | `ubuntu-24.04` | the workflow |

Why Kubernetes 1.37: `go.mod` uses `k8s.io/client-go` v0.37, so the API server
matches the client minor version. The node image must come from the release
notes of the same kind version. Bump the kind version, its checksum and the node
image digest together in one reviewed change.

The e2e job in `pr-build-validation.yml` still pins kind 0.31.0 with its default
node image (Kubernetes 1.35). This job does not share that pin.

## What the job does

1. Installs kind and checks its SHA-256.
2. `up`: creates the cluster and waits for the node and CoreDNS to be ready.
   Installs the ServiceMonitor CRD; the controller owns ServiceMonitors, so its
   cache cannot sync without it. Pre-pulls the operand image named in the
   selected overlay's `params.env`, so the suite's 90-second readiness waits do
   not include a cold image pull. When the operand is not an upstream
   `quay.io/feastdev` build (the `rhoai` overlay), it also pre-pulls
   `RELATED_IMAGE_FEATURE_SERVER` for the namespace label test's FeatureStore.
3. `test`: runs `make test-integration`. That target cleans up old resources,
   installs the module CRD (`make install`), creates the service-ca stand-ins
   (see below), runs `go test -tags=integration ./test/integration/`, and
   cleans up again after a pass (see [Cleanup](#cleanup)).
4. On failure or cancellation: `diagnostics` collects logs and status, and the
   workflow uploads them as an artifact.
5. Always: `down` deletes the cluster.

Triggers: pull request opened, updated or reopened, plus manual runs. A new
push cancels the older run for the same PR. Each job has a 20-minute limit.
Inside it, `go test` has its own 12-minute limit (`INTEGRATION_TEST_TIMEOUT` in
the Makefile); the job limit does not shorten it. The matrix runs the `odh` and `rhoai` overlays in parallel. The job runs only in
`opendatahub-io/feast-module-operator`. Downstream overlays can pin images a
Kind node cannot pull without credentials.

## Failure artifacts

The artifact `integration-kind-<platform>-diagnostics` holds:

- `test-output.log`: full `make test-integration` output. The controller runs
  inside the test process, so its logs are here too.
- `kind-logs/`: `kind export logs` (node, kubelet, containerd and container logs).
- `events.txt`, `all-resources.txt`, `nodes.txt`, `crds.txt`, `namespaces.yaml`.
- `feastoperators.yaml`, `featurestores.yaml`, `cluster-rbac.yaml`: resource
  status.
- `namespaces/<ns>/`: resources, events, `describe pods`, and current and
  previous pod logs. This covers the test namespace, `rhoai-data-registry` and
  any `dch-lifecycle-*` namespace. Secrets are listed by name only.

## Cleanup

`hack/scripts/cleanup-integration.sh` (`make test-integration-cleanup`) brings
the cluster back to a clean state. `make test-integration` runs it before the
suite, and again after the suite passes. After a failure the resources stay,
so you (or the `diagnostics` step) can look at them; the next run removes them
first.

After a pass, the suite deletes the FeastOperator itself and waits up to 2
minutes while its manager still runs. The module's finalizer then removes the
operand and its cluster RBAC, the same way an uninstall does.

Only a running controller releases a finalizer. The manager runs inside the
`go test` process, so after a crash, a `go test` timeout or Ctrl-C nothing
releases the module's finalizers. A `go test` timeout also skips every test's
cleanup. So the script:

- deletes with `--wait=false` and waits at most 60 seconds per kind, so it never
  hangs on a stuck finalizer;
- removes the finalizers of whatever is still terminating after that wait: the
  FeastOperator, the capabilities ConfigMap, the FeatureStore, and the objects
  in `dch-lifecycle-*` namespaces;
- deletes the FeatureStore first, while the feast-operator workload can still
  release its finalizer; a leftover one would make the next create fail;
- deletes the `dch-lifecycle-*` namespaces;
- removes the `opendatahub.io/feast` label from the test namespace and the
  `dataregistry.opendatahub.io/enabled` label from `rhoai-data-registry`, so a
  label left by an earlier run cannot make a check pass;
- deletes the test RBAC and the module CRD, and fails if the CRD is still
  terminating, because a terminating CRD rejects new CRs.

On Kind, `down` deletes the whole cluster anyway. The cleanup matters when you
reuse a cluster: `KIND_INTEGRATION_KEEP=1`, `up` then `test` more than once, or
`make test-integration` on your own cluster.

## What runs on Kind

| Test | On Kind |
| --- | --- |
| `TestFeastOperator/foundation`: legacy selector migration and Ready, operand kept on equal update | Full. Real reconciliation, and the operand Deployment must have ready pods. |
| `TestFeastOperator/capabilities`: capabilities ConfigMap, recreate after delete, data registry namespace | Full. |
| `TestFeastOperator/capabilities/...DCH...`: Data Connect Hub lifecycle | Full. The test sets the DCH images to `example.invalid` on purpose, so DCH pods never run. This is the same on OpenShift. |
| `TestNamespaceLabelAfterReconciliation`: workload ClusterRole can update namespaces | Full. |
| `TestNamespaceLabelAfterReconciliation`: namespace gets `opendatahub.io/feast=true` | Full on `rhoai`. Skipped on `odh`, see below. |

## OpenShift-only dependencies

- **service-ca serving certs.** The `rhoai` overlay mounts the
  `controller-manager-metrics-tls` Secret, and the ServiceMonitor reads the
  `openshift-service-ca.crt` ConfigMap. OpenShift's service-ca controller
  creates both. On Kind, `hack/scripts/setup-e2e.sh` creates self-signed
  stand-ins (it does nothing on OpenShift). Only a real OpenShift cluster can
  test the injection itself.
- **Data Connect Hub `overlays/openshift`.** The module uses it on every
  platform except XKS. It adds service-ca annotations, a CA-bundle ConfigMap and
  a ServiceMonitor. All of these apply on Kind once the ServiceMonitor CRD is
  installed. The XKS overlay is not covered: the Makefile has no `xks` platform
  value.
- **OpenShift API server TLS profile.** The operator binary reads
  `config.openshift.io` `APIServer` in `pkg/manager`. The suite builds its own
  manager, so this code does not run here. The e2e and the Konflux HyperShift
  test cover it.
- **Routes and `config.openshift.io` RBAC.** The manifests grant these
  permissions. RBAC rules for missing API groups apply fine on Kind, and the
  suite creates no Route.
- **Metrics scraping.** ServiceMonitors are created, but nothing scrapes them.

## Namespace label subtest

The Feast operator adds `opendatahub.io/feast=true` to a namespace only after a
FeatureStore in that namespace reports Ready (`access.EnsureNamespaceLabel` in
`infra/feast-operator/internal/controller/featurestore_controller.go`). The
subtest creates a minimal FeatureStore (`feastProject` only) in the test
namespace, waits up to 3 minutes for its `FeatureStore` condition to be True,
then checks the label. It deletes the FeatureStore before the module is
deleted, so the workload can release its finalizer.

The label is an opendatahub-io/feast change. Upstream feast-dev builds never
set it. The `odh` overlay defaults to `quay.io/feastdev/feast-operator`, so the
subtest skips itself when the workload runs a `quay.io/feastdev/` image. With
any other image, such as the `rhoai` overlay's opendatahub-io build, it runs.

## Runtime

| Platform | Observed CI runtime |
| --- | --- |
| odh | not recorded yet: fill in from the first CI run |
| rhoai | not recorded yet: fill in from the first CI run |
