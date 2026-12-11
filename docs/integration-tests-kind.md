# Integration tests on Kind

`.github/workflows/integration-kind.yml` runs the integration suite
(`test/integration`, build tag `integration`) on every pull request. It uses a
throwaway Kind cluster on the GitHub runner, so it needs no shared cluster and
no credentials.

`make test` skips this package. The suite needs a real API server: it starts
the controller manager inside the test process. It also needs a kubelet: it
waits for the operand Deployment to have ready pods.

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
   not include a cold image pull.
3. `test`: runs `make test-integration`. That target cleans up old resources,
   installs the module CRD (`make install`), creates the service-ca stand-ins
   (see below), and runs `go test -tags=integration ./test/integration/`.
4. On failure or cancellation: `diagnostics` collects logs and status, and the
   workflow uploads them as an artifact.
5. Always: `down` deletes the cluster.

Triggers: pull request opened, updated or reopened, plus manual runs. A new
push cancels the older run for the same PR. Each job has a 20-minute limit. The
matrix runs the `odh` and `rhoai` overlays in parallel. The job runs only in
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

## What runs on Kind

| Test | On Kind |
| --- | --- |
| `TestFeastOperator/foundation`: CRD installed, legacy selector migration and Ready, overlay matches platform, release status, platform labels, owner references, operand kept on equal update | Full. Real reconciliation, and the operand Deployment must have ready pods. |
| `TestFeastOperator/capabilities`: capabilities ConfigMap, recreate after delete, data registry namespace | Full. |
| `TestFeastOperator/capabilities/...DCH...`: Data Connect Hub lifecycle | Full. The test sets the DCH images to `example.invalid` on purpose, so DCH pods never run. This is the same on OpenShift. |
| `TestNamespaceLabelAfterReconciliation`: workload ClusterRole can update namespaces | Full. |
| `TestNamespaceLabelAfterReconciliation`: namespace gets `opendatahub.io/feast=true` | Known gap, see below. |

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

## Known gap: namespace label subtest

The Feast operator adds `opendatahub.io/feast=true` to a namespace only after a
FeatureStore in that namespace reports Ready
(`infra/feast-operator/internal/controller/featurestore_controller.go` in
feast-dev/feast). The test creates no FeatureStore. On a clean cluster the
label never appears, and the subtest fails after 90 seconds. On a long-lived
cluster it passes only if an earlier FeatureStore already set the label.

Fixing it means changing the test to create a FeatureStore and wait for it to be
Ready. That also needs the feature-server image on the node.

## Runtime

| Platform | Observed CI runtime |
| --- | --- |
| odh | not recorded yet: fill in from the first CI run |
| rhoai | not recorded yet: fill in from the first CI run |
