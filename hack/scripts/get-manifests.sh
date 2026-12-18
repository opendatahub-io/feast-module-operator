#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

COMPONENT_NAME="feastoperator"
SOURCE_PATH="infra/feast-operator/config"
DST_MANIFESTS_DIR="${PROJECT_ROOT}/config/manifests/${COMPONENT_NAME}"
MARKER_FILE="${DST_MANIFESTS_DIR}/.manifest-source-commit"
DIGEST_FILE="${DST_MANIFESTS_DIR}/.manifest-content-sha256"

# The commit marker records provenance; the digest detects later edits to the
# bundled files so a stale marker cannot cause an incorrect skip.
manifest_digest() {
    python3 - "$1" <<'PY'
import hashlib
import pathlib
import sys

root = pathlib.Path(sys.argv[1])
digest = hashlib.sha256()
for path in sorted(p for p in root.rglob("*") if p.is_file()):
    relative = path.relative_to(root).as_posix()
    if relative in {".manifest-source-commit", ".manifest-content-sha256"}:
        continue
    digest.update(relative.encode("utf-8"))
    digest.update(b"\0")
    digest.update(hashlib.sha256(path.read_bytes()).digest())
print(digest.hexdigest())
PY
}

# ODH_PLATFORM_TYPE accepts the same friendly names as the Makefile
# (odh | rhoai | managed-rhoai); the legacy value "OpenDataHub" is kept
# for compatibility. An unset or empty value defaults to ODH.
platform_type="${ODH_PLATFORM_TYPE:-odh}"
case "${platform_type}" in
    odh | OpenDataHub)
        echo "Downloading manifests for ODH"
        REPO_URL="https://github.com/opendatahub-io/feast"
        COMMIT_SHA="4bf1a487d4298bc3fc97eff7c39f213be063f634"
        ;;
    rhoai | managed-rhoai)
        echo "Downloading manifests for RHOAI"
        REPO_URL="https://github.com/red-hat-data-services/feast"
        # Tip of rhoai-3.7-ea.1 (Merge upstream/stable into rhoai-3.7-ea.1).
        COMMIT_SHA="1c5a331246cae6fadc0091281746b2928ecbc4bb"
        ;;
    *)
        echo "invalid ODH_PLATFORM_TYPE '${platform_type}' (expected odh, OpenDataHub, rhoai, or managed-rhoai)" >&2
        exit 1
        ;;
esac

if [[ ! "$COMMIT_SHA" =~ ^[0-9a-f]{40}$ ]]; then
    echo "Feast COMMIT_SHA must be a full Git commit SHA: $COMMIT_SHA" >&2
    exit 1
fi

source_branch="${FEAST_SOURCE_BRANCH:-}"
if [[ -z "$source_branch" && "${USE_LOCAL:-}" == "true" ]] && [[ -d "${PROJECT_ROOT}/../feast" ]]; then
    echo "Copying manifests from adjacent feast checkout"
    local_commit="$(git -C "${PROJECT_ROOT}/../feast" rev-parse HEAD 2>/dev/null || echo "local-unknown")"
    if [[ -n "$(git -C "${PROJECT_ROOT}/../feast" status --porcelain --untracked-files=all 2>/dev/null)" ]]; then
        local_commit="${local_commit}-dirty"
    fi
    rm -rf "${DST_MANIFESTS_DIR}"
    mkdir -p "${DST_MANIFESTS_DIR}"
    cp -a "${PROJECT_ROOT}/../feast/${SOURCE_PATH}/." "${DST_MANIFESTS_DIR}/"
    echo "${local_commit}" > "${DST_MANIFESTS_DIR}/.manifest-source-commit"
    manifest_digest "${DST_MANIFESTS_DIR}" > "${DIGEST_FILE}"
    echo "Manifests copied to ${DST_MANIFESTS_DIR} (local commit: ${local_commit})"
    exit 0
fi

if [[ -z "$source_branch" && "${FORCE_GET_MANIFESTS:-}" != "true" && -f "${MARKER_FILE}" ]]; then
    if [[ "$(tr -d '[:space:]' < "${MARKER_FILE}")" == "${COMMIT_SHA}" ]]; then
        if [[ -f "${DIGEST_FILE}" && -f "${DST_MANIFESTS_DIR}/manager/manager.yaml" \
            && "$(tr -d '[:space:]' < "${DIGEST_FILE}")" == "$(manifest_digest "${DST_MANIFESTS_DIR}")" ]]; then
            echo "Manifests already at ${COMMIT_SHA} with verified content, skipping download"
            exit 0
        fi
        echo "WARNING: bundled manifest content does not match its recorded digest; re-fetching" >&2
    else
        echo "WARNING: bundled manifests were fetched at $(cat "${MARKER_FILE}"), expected ${COMMIT_SHA}" >&2
        echo "Re-fetching to match expected commit (set FORCE_GET_MANIFESTS=true to always refresh)"
    fi
elif [[ -z "$source_branch" && "${FORCE_GET_MANIFESTS:-}" != "true" && -f "${DST_MANIFESTS_DIR}/manager/manager.yaml" ]]; then
    echo "WARNING: manifests present but no provenance marker; re-fetching to ensure correct version" >&2
fi

TMP_DIR=$(mktemp -d -t "odh-feast-manifests.XXXXXXXXXX")
trap 'rm -rf -- "${TMP_DIR}"' EXIT

git_fetch_with_retry() {
    local attempt=1 max_attempts=3
    while [[ "${attempt}" -le "${max_attempts}" ]]; do
        if git -C "$TMP_DIR" fetch "$@"; then
            return 0
        fi
        echo "git fetch failed (attempt ${attempt}/${max_attempts})" >&2
        if [[ "${attempt}" -lt "${max_attempts}" ]]; then
            sleep $((attempt * 5))
        fi
        attempt=$((attempt + 1))
    done
    return 1
}

fetch_args=(--no-tags --depth 1 origin "$COMMIT_SHA")
if [[ -n "$source_branch" ]]; then
    if ! git check-ref-format "refs/heads/$source_branch"; then
        echo "Invalid Feast source branch: $source_branch" >&2
        exit 1
    fi
    fetch_args=(--no-tags --filter=blob:none origin "refs/heads/$source_branch")
    echo "Checking whether $COMMIT_SHA is on $REPO_URL@$source_branch"
else
    echo "Fetching $REPO_URL@$COMMIT_SHA ..."
fi

git -C "$TMP_DIR" init -q
git -C "$TMP_DIR" remote add origin "$REPO_URL"
if ! git_fetch_with_retry "${fetch_args[@]}"; then
    echo "ERROR: could not fetch Feast provenance from $REPO_URL@${source_branch:-$COMMIT_SHA} after 3 attempts." >&2
    echo "  - Bundled manifests already in repo? Run: SKIP_GET_MANIFESTS=1 make deploy-openshift" >&2
    echo "  - Or use local feast checkout: USE_LOCAL=true ./hack/scripts/get-manifests.sh" >&2
    exit 1
fi

if [[ -n "$source_branch" ]]; then
    if ! git -C "$TMP_DIR" merge-base --is-ancestor "$COMMIT_SHA" FETCH_HEAD 2>/dev/null; then
        echo "Feast manifest pin $COMMIT_SHA is not on $REPO_URL@$source_branch." >&2
        echo "Set COMMIT_SHA to a commit on that branch and rerun get-manifests and verify-rbac." >&2
        exit 1
    fi
    git -C "$TMP_DIR" sparse-checkout set "$SOURCE_PATH"
fi
git -C "$TMP_DIR" reset -q --hard "$COMMIT_SHA"
if [[ ! -d "$TMP_DIR/$SOURCE_PATH" ]]; then
    echo "Feast commit $COMMIT_SHA does not contain $SOURCE_PATH." >&2
    exit 1
fi

rm -rf "${DST_MANIFESTS_DIR}"
mkdir -p "${DST_MANIFESTS_DIR}"
cp -a "${TMP_DIR}/${SOURCE_PATH}/." "${DST_MANIFESTS_DIR}/"
echo "${COMMIT_SHA}" > "${MARKER_FILE}"
manifest_digest "${DST_MANIFESTS_DIR}" > "${DIGEST_FILE}"

echo "Manifests downloaded to ${DST_MANIFESTS_DIR}"
