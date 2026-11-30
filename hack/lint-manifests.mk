# Manifest lint profile registry for kube-linter.
#
# Included from the root Makefile (GNU Make). One explicit target per
# deployment context calls the generic engine (hack/lint-manifests.sh),
# which lints exactly one profile per invocation and never changes when
# profiles change. Targets are enumerated — not a pattern rule — so a
# mistyped profile name fails with "No rule to make target" instead of
# linting nothing.
#
# Per-profile failure level: findings fail by default. To make one
# profile advisory (findings warn; operational errors still fail), set a
# target-specific variable next to its target, with the rationale and
# re-arm path (delete the override line; tracking issue) in a comment:
#
#     # Vendored manifests; fixes are upstream (tracked in ISSUE-1).
#     # Re-arm: delete the override line.
#     # lint-manifests/vendored-rhai: export KUBE_LINTER_FAIL_ON_FINDINGS = false

LINT_PROFILES := chart

.PHONY: lint-manifests print-lint-profiles $(addprefix lint-manifests/,$(LINT_PROFILES))

# Chart the ODH operator applies for the module controller
# (opendatahub-operator manifests-config.yaml sourcePath config/chart),
# rendered with the documented `make deploy-helm` invocation (release
# opendatahub-feast-operator, namespace opendatahub-feast-system). The
# image reference is resolved at deploy time; the chart's shipped default
# (quay.io/opendatahub/odh-feast-module-operator:odh-stable) stands in.
#
# The vendored operand-operator manifests (config/manifests/feastoperator)
# are deliberately not linted: they are byte-for-byte vendored from the
# pinned upstream Feast forks and validated upstream; this repository only
# enforces fidelity to the pinned source (make get-manifests digest check
# + the "Verify Bundled Manifests & RBAC" CI job).
lint-manifests/chart:
	bash ./hack/lint-manifests.sh chart config/chart/Chart.yaml \
	  helm.sh/helm/v4/cmd/helm@v4.3.2 template opendatahub-feast-operator config/chart \
	  --namespace opendatahub-feast-system \
	  --set-string namespace=opendatahub-feast-system \
	  --set-string image.fullRef=quay.io/opendatahub/odh-feast-module-operator:odh-stable \
	  --include-crds

lint-manifests: ## Lint every manifest profile (all run; fails afterwards)
	@failed=0; for profile in $(LINT_PROFILES); do \
	  $(MAKE) --no-print-directory lint-manifests/$$profile || failed=1; done; exit $$failed

print-lint-profiles: ## Print the lint profile list, one per line
	@printf '%s\n' $(LINT_PROFILES)
