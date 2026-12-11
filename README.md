# feast-module-operator

Module operator for the FeastOperator component, deployed and managed by the
[ODH Operator](https://github.com/opendatahub-io/opendatahub-operator) via
the modular handler framework.

## Overview

This operator watches `FeastOperator` Custom Resources (API version
`components.platform.opendatahub.io/v1alpha1`) and deploys the upstream
[feast-operator](https://github.com/opendatahub-io/feast) using bundled
kustomize manifests.

The ODH Operator:
1. Deploys this module operator via a Helm chart
2. Creates a `FeastOperator` CR with platform configuration (e.g. OIDC settings)
3. This operator reconciles the CR and deploys the feast-operator workload

### Data Connect Hub capability

The same Data module can also install `dc-controller` and its CRDs, but does not
create a `DataConnectService` application CR. DCH is a sibling capability of Feature Store
and Data Registry; it does not introduce another Platform module or module CR.

```yaml
spec:
  capabilities:
    featureStore:
      managementState: Removed
    dataRegistry:
      managementState: Removed
    dataConnectHub:
      managementState: Managed
      namespace: odh-dch-infra
      gateway:
        name: odh-gateway
        namespace: opendatahub
      tokenReviewAudiences:
        - https://kubernetes.default.svc
```

The platform projects the real Gateway and service-account audiences; the values
above are illustrative. Omitting `dataConnectHub` leaves DCH disabled, including
for legacy module CRs. Existing unconditional Feast operator installation remains
unchanged when DCH is the only managed capability.

After enabling the capability, create a `DataConnectService` in the configured
infrastructure namespace when an application is needed. For example:

```yaml
apiVersion: dataconnecthub.opendatahub.io/v1alpha1
kind: DataConnectService
metadata:
  name: my-dataconnectservice
  namespace: odh-dch-infra
spec: {}
```

On RHOAI use `redhat-dch-infra` instead, or the configured namespace override.
The application CR and its spec are user-owned; the module never adopts or edits it.

An administrator must provision PostgreSQL and `dch-database-config` (containing
`secret-config.toml`) in the DCH infrastructure namespace. This module does not create
the database or its credentials. Missing prerequisites keep the application
`DataConnectService` not ready, but do not block Data module or DSC readiness.

The default infrastructure namespace is `odh-dch-infra` on ODH and
`redhat-dch-infra` on RHOAI. `namespace` overrides it. The DCH CR,
application ConfigMap, REST and Flight use this namespace; dc-controller stays in
the platform applications namespace. Its HTTPRoute also stays there, authorized
by per-Service ReferenceGrants in the infrastructure namespace.

Existing installations are not silently moved. Migrate their database/credentials
and application CR explicitly when changing namespaces. Removal finds and deletes
module-owned legacy CRs even in the old namespace; user-owned CRs are never
deleted. Infrastructure namespaces and their user-owned data are retained.

The module forwards `platformVersion` from `odh-data-config` into the owned
`opendatahub-dataconnecthub-config` application adapter. Gateway and audience
defaults are projected into this ConfigMap, which the DCH controller reads for
applications in that namespace. Explicit application spec values take precedence.
Application sizing, tracing, and connector overrides remain entirely user-owned.
Existing unowned ConfigMaps and controller resources cause an ownership conflict
rather than being silently adopted; user-owned application CRs are allowed.

On DCH removal, the module writes explicit `capability.managementState: Removed`
intent and a fresh cleanup-request annotation to its DCH ConfigMap. DCH explicitly
removes application operands and access grants, preserves user application CRs
and credentials, drops its application finalizers, and acknowledges that request.
The module then stops dc-controller with foreground deletion before deleting the
configuration and allowing GC to remove controller RBAC. Keeping the Removed
configuration until all controller pods stop prevents accidental reprovisioning.
The same handshake runs during module deletion. Application CRDs and infrastructure
namespaces are retained. An older/unavailable controller or cleanup failure keeps
the controller/configuration/RBAC in place; there is no automatic timeout that
could orphan finalizers. This protocol requires the matching controller from
[DCH #562](https://github.com/opendatahub-io/data-connect-hub/pull/562); a missing
finalizer or an old acknowledgment is not interpreted as cleanup success.
`FeastOperator` and DSC readiness reflect the DCH
controller rollout, not application or database readiness. Check the
`DataConnectService` status for application health; the module acknowledges a
platform upgrade after its controllers roll out without waiting for the
application to become Ready.

`make get-manifests` fetches only the pinned Feast controller bundle, preserving
Feast-only workflows without requiring DCH source access. Use
`make get-dch-manifests` for DCH only, or `make get-all-manifests` for builds that
bundle both controllers. Set `DCH_SOURCE_DIR` to a local DCH checkout to test local
controller manifests. CI clears that override, forces a fresh DCH fetch and checks
the entire bundle against Git, including CRDs, to detect a stale or mismatched copy.
The platform must supply controller, REST, Flight, and proxy `RELATED_IMAGE_*`
values; enabled DCH fails closed if any is absent rather than using an upstream
image accidentally in a downstream/disconnected installation.

### DCH RBAC ownership

The module installs DCH's controller ClusterRole/binding and DCS admin/editor/viewer
helper roles, following the existing Feast controller and FeatureStore helper-role
installation pattern. Administrators choose which users receive the DCS helper
roles; those roles are not bound to dc-controller. DCH's separate tenant REST/Flight
roles are unchanged.

Kubernetes requires the installer to hold the permissions being granted, or have
explicit delegation permissions. The module uses exact-name `bind`/`escalate` for
`dc-controller-manager-role` and exact-name `escalate` for the three DCS helper roles,
instead of copying DCH's Secret and application-mutation permissions into its own
role. The module manager retains Secret `get/list/watch` and DCS `get/list`, with
no direct Secret or DCS write permissions. We can look into further RBAC refinements
post-Technology Preview, if feasible.

Data Registry follows the next layer of this pattern: the Feast controller, not
the module directly, creates its application roles such as
`feast-data-registry-admin`, `feast-data-registry-editor` and
`feast-data-registry-viewer`. The existing module RBAC covers the Feast operand's
permissions rather than using the same explicit DCH escalation grants.

The upstream DCH manifest pin includes DCH #562's RBAC and memory fixes. The
downstream pin remains a separate delivery gate until those changes are accepted
in the downstream release branch; upstream PR commits are not substituted into the
downstream fetch path.

## Development
## Tesing CI pipeline
### Prerequisites

- Go 1.26+
- Access to a Kubernetes cluster (for integration/e2e tests)
- `podman` or `docker` for container builds

### Build

```bash
make build
```

### Run Unit Tests

```bash
make test
```

### Run Integration Tests (requires cluster)

```bash
make test-integration
```

Or on a throwaway Kind cluster (needs `kind` and `docker` or `podman`). The PR
check `Integration Tests (Kind)` runs the same thing; see
[docs/integration-tests-kind.md](docs/integration-tests-kind.md).

```bash
make test-integration-kind ODH_PLATFORM_TYPE=odh
```

### Operator Chaos Validation

This repository uses [operator-chaos](https://github.com/opendatahub-io/operator-chaos)
for shift-left upgrade validation. On every pull request that modifies `api/`,
`internal/controller/`, `config/`, or `knowledge`, automated checks validate:

- Breaking changes in the knowledge model (`chaos/knowledge/feast.yaml`)
- Breaking changes in the `FeastOperator` CRD schema
- Upgrade simulation (dry-run mode)

The validation runs automatically via GitHub Actions. See `.github/workflows/operator-chaos.yml`
for implementation details.

### Build Container Image

```bash
make container-build IMG=quay.io/opendatahub/feast-module-operator:dev
```

### Generate Helm Chart

```bash
make helm
```

`config/chart` is committed because `opendatahub-operator` consumes it through
`manifests-config.yaml`. It is rendered and applied by the platform; it is not
installed with `helm install`.

If you install it with Helm, prefer a dedicated release namespace. The chart
uses the same object identities as `kustomize build config/default`, so a
namespace populated by Kustomize needs a complete ownership migration rather
than partial deletion. The chart manages these overlapping resources:

```text
Deployment/opendatahub-feast-operator
ConfigMap/odh-data-config
ServiceAccount/opendatahub-feast-operator
Service/opendatahub-feast-metrics-service
Role/opendatahub-feast-leader-election-role
RoleBinding/opendatahub-feast-leader-election-rolebinding
NetworkPolicy/allow-egress
NetworkPolicy/allow-metrics-traffic
ClusterRole/opendatahub-feast-components-feastoperator-admin-role
ClusterRole/opendatahub-feast-components-feastoperator-editor-role
ClusterRole/opendatahub-feast-components-feastoperator-viewer-role
ClusterRole/opendatahub-feast-manager-role
ClusterRole/opendatahub-feast-metrics-auth-role
ClusterRole/opendatahub-feast-metrics-reader
ClusterRoleBinding/opendatahub-feast-manager-rolebinding
ClusterRoleBinding/opendatahub-feast-metrics-auth-rolebinding
```

Helm 4.2 or newer can adopt the existing objects in place with
`--take-ownership`, which keeps `allow-metrics-traffic` active throughout the
migration:

```bash
release=opendatahub-feast-operator
namespace=opendatahub-feast-system
helm upgrade --install "$release" config/chart \
  --namespace "$namespace" \
  --create-namespace \
  --take-ownership \
  --set-string namespace="$namespace"
```

Before adopting, verify every listed object is the Feast operator installation
in that namespace and is not independently managed or shared with another
controller. `--take-ownership` adds Helm ownership metadata to all overlapping
objects, and a later `helm uninstall` deletes them. The namespace and CRD are
not adopted this way: Helm can install into the existing namespace, and an
existing CRD from `config/crd/bases` is reused because the chart declares it
under `crds/`. Do not delete any listed objects first.

## Architecture

### Reconciliation Flow

```
FeastOperator CR (v1) created by ODH Operator
  │
  ├── initialize: resolve manifest path from ODH_MODULE_OPERATOR_MANIFESTS_PATH
  ├── setKustomizedParams: write OIDC_ISSUER_URL into params.env
  ├── migrateDeploymentSelector: handle stale selector migration
  ├── upgradeIfNeeded: handle version transitions
  ├── deploy: render kustomize manifests and apply to cluster
  └── reportStatus: update CR conditions (Ready/Degraded)
```

### Related Images

| Environment Variable | Purpose |
|---------------------|---------|
| `RELATED_IMAGE_FEAST_OPERATOR` | feast-operator controller-manager image |
| `RELATED_IMAGE_FEATURE_SERVER` | feast feature-server sidecar image |
| `RELATED_IMAGE_ODH_KUBE_RBAC_PROXY_IMAGE` | ODH/RHOAI kube-rbac-proxy image for feast-operator workload sidecars |

## License

Apache License 2.0 — see [LICENSE](LICENSE).
