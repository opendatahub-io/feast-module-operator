# PR build validation

`.github/workflows/pr-build-validation.yml` simulates the Konflux pull-request
build defined by `.tekton/odh-feast-module-operator-pull-request.yaml` and checks
the contracts that a `go build` cannot see.

Run the same checks locally with `scripts/validate-build.sh`.

```bash
./scripts/validate-build.sh static      # PipelineRun inputs, Containerfile, manifest path contract
./scripts/validate-build.sh hermetic    # go.mod builds with GOPROXY=off
./scripts/validate-build.sh manifests   # kustomize entry points, schemas, RBAC subjects
./scripts/validate-build.sh chart       # helm render + regenerate-and-diff against `make helm`
./scripts/validate-build.sh image       # build the image, run it, assert the manifests ship
./scripts/validate-build.sh e2e         # build/push the PR image, deploy it to Kind, run the e2e suite
./scripts/validate-build.sh all
./scripts/validate-build.sh target      # dockerfile + build context from the PipelineRun
./scripts/validate-build.sh builder-go  # Go version the Containerfile's builder pins
```

The dockerfile and build context always come from the PipelineRun params, so a
PR that points Konflux at a different containerfile cannot pass here by
validating `Containerfile` instead.

The workflow installs Python dependencies from the hash-locked
`scripts/requirements-validation.txt`; there is no unpinned package-manager
fallback. The file is committed on purpose: `pip install --require-hashes`
needs it, and it keeps every job on the same verified PyYAML artifact instead
of five separate floating installs.

## Tool pins

The workflow installs Helm, kustomize, kubeconform, and kind at the exact
versions in its `SIM_*` environment variables, and verifies each download
against a SHA-256 from the project's published checksum file. The pins are
deliberate: a CI run must not change because upstream published a release, and
the install step fails closed when a version and its checksum disagree.

To bump a tool, change its version and checksum together in one reviewed
change. The checksum sources are:

| Tool | Version | Checksum |
| --- | --- | --- |
| Helm | `SIM_HELM_VERSION` | `https://get.helm.sh/helm-v<version>-linux-amd64.tar.gz.sha256sum` |
| kustomize | `SIM_KUSTOMIZE_VERSION` | `checksums.txt` on the `kustomize/v<version>` GitHub release |
| kubeconform | `SIM_KUBECONFORM_VERSION` | `CHECKSUMS` on the `v<version>` GitHub release |
| kind | `SIM_KIND_VERSION` | `kind-linux-amd64.sha256sum` on the `v<version>` GitHub release |

`SIM_KUBERNETES_VERSION` is the Kubernetes schema version kubeconform
validates against; it is not a downloaded artifact. Keep it on the same minor
version as the `k8s.io/api` module in `go.mod`. Dependency bots do not manage
these: they are not package-manager dependencies, so the bump is a reviewed
change.

## What each job covers

| Job | Catches |
|-----|---------|
| Static Validation Checks | A PipelineRun that points at a missing Containerfile or path, a `COPY` whose source is not in the build context, an image that stops shipping `config/manifests/`, a chart and image that disagree about where manifests live, duplicate env var names |
| Hermetic Build Preflight | A module set that only resolves with the network up, a `go.mod` that needs a newer toolchain than the builder image provides |
| Validate Manifests | A kustomize entry point that no longer builds, a built-in `kind`/`apiVersion` typo, an RBAC binding that names a ServiceAccount the manifests never create |
| Validate Helm Chart | A chart that renders the wrong resources, and `config/chart` drifting from `make helm` |
| Build Container Image | A Containerfile that builds a binary the runtime image cannot start, or an image that ships no `manifests/feastoperator/` |
| Operator e2e | A PR-built image that deploys but cannot run the operator, a live Deployment that runs a different image than the one this PR pushed, or a platform overlay whose operands never become Ready |

## Testing the gate

The static job runs `scripts/validate-build_test.sh`,
`scripts/pr-validation-summary_test.sh`, and
`scripts/manifest_contract_test.py`. They take a few seconds, run in parallel
with the e2e jobs, and cover the parts that decide whether the gate itself can
be trusted: the summary's pass/fail aggregation, the exact-image assertion, and
teardown only touching resources the run created.

## Why the chart check exists

`config/chart` is generated (`make helm`) from `config/default` and is the path
`opendatahub-operator` consumes through `manifests-config.yaml`. The repository
CI regenerates CRDs and deepcopy code, but nothing regenerates or verifies the
chart, so a kustomize change can ship a chart that does not contain it. That is
the failure class behind RHOAIENG-96436 (odh-feast-operator manifests out of
sync, an RC blocker).

The check fails when a pull request introduces drift on a generated file that
is clean on the base ref. Because `main` itself can be behind on regeneration,
the base ref is regenerated as well and the two sets of drifted files are
compared:

| Situation | Result |
| --- | --- |
| `config/chart` matches `make helm` | pass |
| Drift exists, and this PR leaves both sides of a file the base ref already drifts unchanged | warning, pass |
| Drift exists, and this PR changes a file that is still stale | fail |
| Drift exists and the base ref does not drift the same files | fail |
| No base ref supplied (for example a local run) | fail |

The tolerated case is narrow: a file already stale on the base ref passes only
when this PR leaves both its committed content and its generated content
unchanged. Changing a file that is still stale fails, even if the file name is
already in the base drift set, because that can hide a chart regression behind
pre-existing drift. Regenerating the file so it matches `make helm` removes it
from the drift set and passes. After the base branch is regenerated and this
branch rebases, a previously tolerated file becomes new drift here and must be
regenerated and committed.

## Operator e2e

The `operator-e2e-odh` and `operator-e2e-rhoai` jobs are the only CI checks
that run the operator. Each builds the image this pull request produces,
deploys it to a throwaway Kind cluster with its platform overlay, applies a
`FeatureStore` and runs the repository's own suite against it, so a
container-level break that leaves every static check green still fails here.
The suite also reads the live operator Deployment's
`.spec.template.spec.containers` entry and requires the `manager` image to
equal the exact image the setup pushed. Readiness alone is not enough to prove
the PR image was exercised.

`ODH_PLATFORM_TYPE` selects the overlay, so `scripts/validate-build.sh e2e`
runs both `odh` and `rhoai` by default. Set `E2E_PLATFORMS=odh` or
`E2E_PLATFORMS=rhoai` to select one locally.

When `E2E_FAILURE_EVIDENCE` is set, the suite writes the failed leaf, current
and previous operand pod logs, and the operand Deployment spec there before its
cleanup deletes the `FeastOperator` CR. Log responses are streamed and
byte-bounded. That ordering matters: the operand ServiceAccount is
owner-referenced by the CR, so post-test diagnostics can show a missing
ServiceAccount or mount failure after teardown. Those messages are cleanup
artifacts, not evidence of the actual failure.

Kind and registry names are unique per run by default. Teardown deletes only
resources created by that run, and `CONTAINER_TOOL` also selects Kind's
container provider.

RHOAI e2e is blocking. The bundled RHOAI overlay currently passes
`--metrics-cert-path` to the pinned `quay.io/feastdev/feast-operator:0.68.0`
image, which does not define the flag, so the operand crash-loops.
[opendatahub-io/feast#312](https://github.com/opendatahub-io/feast/pull/312)
changes the overlay to use a downstream operator build that supports the flag.
Once that PR merges and this repository moves its vendored manifest pin, the
RHOAI job should pass.

The durable upstream fix is
[feast-dev/feast#7243](https://github.com/feast-dev/feast/pull/7243), which
adds the metrics certificate flags to `feast-operator`. Once a Feast release
contains that change and the release-managed operator image moves, the
midstream digest pin can be removed.

## Why the RBAC subject check exists

A kustomize `namePrefix` rewrites the ServiceAccount name but not the subjects
of a RoleBinding or ClusterRoleBinding. The operator then starts with an
identity that has no permissions and crash-loops. That is RHOAIENG-100514 and
RHOAIENG-100515 (Data module NotReady, DSC never Ready) and RHOAIENG-99631
(DSC never Ready because rhods-operator renders the feast chart).

## What this does not cover

- **Cross-repository drift.** The image here is consumed by
  `opendatahub-operator` through `manifests-config.yaml`. A change in this
  repository that requires a consumer update is not visible from here.
- **Downstream fork sync.** The workflow only runs in
  `opendatahub-io/feast-module-operator`. The `red-hat-data-services` fork
  inherits the file, but every run there short-circuits to a skip because the
  PipelineRun and image sources are repository-specific.
- **Reconcile behaviour beyond what the suite asserts.** RHOAIENG-101993 (the
  reconciler crashing with `is not a WithReleases` after an
  `odh-platform-utilities` bump) is covered by `operator-e2e-odh` above.
  `make test-integration` still has no workflow.
- **Multi-architecture images.** The PipelineRun does not set
  `build-platforms`, so the shared pipeline produces `linux/x86_64` only.
  RHOAIENG-79767 was an `ImagePullBackOff` on ppc64le for exactly this reason.
  The static job warns instead of failing because the fix is a PipelineRun
  change, not something a PR can infer.

## Skipping

Add `[skip konflux-sim]` to the PR title, or the `skip-konflux-sim` label, to
skip the run. The summary job reports a skip explicitly; it never reports
success for checks that did not run.
