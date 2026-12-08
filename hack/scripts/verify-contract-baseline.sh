#!/usr/bin/env bash
# Verify that the API contract baseline commit referenced by
# .github/workflows/api-contract.yml (baseline-refs) matches the commit of this
# repository that opendatahub-operator pins on its main branch
# (manifests-config.yaml, the file its `make get-manifests` consumes).
#
# Usage: verify-contract-baseline.sh [odh|rhoai]
#
# The platform argument selects which pin to compare against, following the
# hosting of this checkout: `odh` for the midstream repo (opendatahub-io,
# pinned under the `odh:` key) and `rhoai` for the downstream repo
# (red-hat-data-services, pinned under the `rhoai:` key).
#
# The baseline only protects compatibility if it is the commit our consumers
# actually ship. When opendatahub-operator moves its pin forward, this check
# fails until the baseline-refs in api-contract.yml are updated to match.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

WORKFLOW_FILE="${PROJECT_ROOT}/.github/workflows/api-contract.yml"
OPERATOR_REPO="opendatahub-io/opendatahub-operator"
OPERATOR_BRANCH="main"
MANIFESTS_CONFIG_URL="https://raw.githubusercontent.com/${OPERATOR_REPO}/${OPERATOR_BRANCH}/manifests-config.yaml"

platform="${1:-odh}"
case "${platform}" in
    odh)
        THIS_REPO="opendatahub-io/feast-module-operator"
        ;;
    rhoai)
        THIS_REPO="red-hat-data-services/feast-module-operator"
        ;;
    *)
        echo "usage: $0 [odh|rhoai]" >&2
        exit 2
        ;;
esac

fail() {
    echo "::error::$1"
    exit 1
}

# Every baseline-refs entry in the workflow must name the same 40-char commit.
# (Portable loop: macOS ships bash 3.2 without mapfile.)
baseline=""
while IFS= read -r b; do
    if [[ -z "${baseline}" ]]; then
        baseline="${b}"
    elif [[ "${b}" != "${baseline}" ]]; then
        fail "baseline-refs values differ within ${WORKFLOW_FILE} (${baseline} vs ${b}); they must all point at the same commit"
    fi
done < <(sed -n 's/^[[:space:]]*baseline-refs:[[:space:]]*\([0-9a-f]\{40\}\).*/\1/p' "${WORKFLOW_FILE}")
[[ -n "${baseline}" ]] || fail "no baseline-refs found in ${WORKFLOW_FILE}"

# Fetch the config first: awk exits early on a match, which would otherwise
# SIGPIPE curl and trip pipefail.
manifests_config="$(curl -sfL --retry 3 "${MANIFESTS_CONFIG_URL}")" || fail "could not fetch ${MANIFESTS_CONFIG_URL}"

# Extract the ${platform} pin for this repository from opendatahub-operator's
# manifests-config.yaml: the 40-char SHA in `ref: <branch-or-tag>@<sha>`
# directly following our `repo:` line.
pinned="$(printf '%s\n' "${manifests_config}" | awk -v repo="repo: ${THIS_REPO}" '
    $0 ~ repo { in_block = 1; next }
    in_block && /ref:/ {
        sub(/^[[:space:]]*ref:[[:space:]]*/, "")
        n = split($0, parts, "@")
        if (n == 2 && parts[2] ~ /^[0-9a-f]{40}$/) { print parts[2]; exit }
    }
')"

[[ -n "${pinned}" ]] || fail "no ${platform} pin for ${THIS_REPO} found in ${OPERATOR_REPO}@${OPERATOR_BRANCH} manifests-config.yaml"

echo "Platform:                 ${platform} (${THIS_REPO})"
echo "API contract baseline:    ${baseline}"
echo "Pinned by ${OPERATOR_REPO}@${OPERATOR_BRANCH}: ${pinned}"

if [[ "${baseline}" != "${pinned}" ]]; then
    fail "API contract baseline ${baseline} does not match the ${platform} commit pinned by ${OPERATOR_REPO}@${OPERATOR_BRANCH} (${pinned}). Update baseline-refs in .github/workflows/api-contract.yml (all jobs) and the provenance comments to ${pinned}. Moving the baseline needs approval from someone other than the author of the change."
fi

echo "OK: API contract baseline matches the ${OPERATOR_REPO}@${OPERATOR_BRANCH} ${platform} pin"
