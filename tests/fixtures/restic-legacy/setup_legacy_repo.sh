#!/usr/bin/env bash
# P0 0.02: Create an external standalone Restic repository with two historical snapshots
# and verify read-only listing/restore produces zero writes to the repository.
set -euo pipefail

WORK_DIR="${1:-/tmp/duobei-p0-legacy}"
REPO_DIR="${WORK_DIR}/repo"
SRC_DIR="${WORK_DIR}/source"
RESTORE_DIR="${WORK_DIR}/restored-v1"
CACHE_DIR="${WORK_DIR}/cache"
PASS_FILE="${WORK_DIR}/repo.pass"

rm -rf "${WORK_DIR}"
mkdir -p "${REPO_DIR}" "${SRC_DIR}" "${RESTORE_DIR}" "${CACHE_DIR}"
printf '%s\n' "duobei-legacy-test-passphrase" > "${PASS_FILE}"
chmod 600 "${PASS_FILE}"

export RESTIC_REPOSITORY="${REPO_DIR}"
export RESTIC_PASSWORD_FILE="${PASS_FILE}"
export RESTIC_CACHE_DIR="${CACHE_DIR}"

restic init

# Snapshot v1
mkdir -p "${SRC_DIR}/文档"
printf 'version-1-data\n' > "${SRC_DIR}/app.txt"
printf '第一版历史数据\n' > "${SRC_DIR}/文档/说明.txt"
restic backup --tag legacy-v1 "${SRC_DIR}"

# Snapshot v2
printf 'version-2-data-updated\n' > "${SRC_DIR}/app.txt"
printf 'added-in-v2\n' > "${SRC_DIR}/v2.txt"
restic backup --tag legacy-v2 "${SRC_DIR}"

# Freeze repository checksums and make repository read-only
BEFORE_HASH="$(find "${REPO_DIR}" -type f -printf '%P %s %T@\n' | sort | sha256sum | awk '{print $1}')"
chmod -R a-w "${REPO_DIR}"

# Verify read-only listing and restore of v1 using --no-lock and external cache
SNAP_V1="$(restic --no-lock snapshots --tag legacy-v1 --json | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["id"])')"
restic --no-lock restore "${SNAP_V1}" --target "${RESTORE_DIR}"

AFTER_HASH="$(find "${REPO_DIR}" -type f -printf '%P %s %T@\n' | sort | sha256sum | awk '{print $1}')"
chmod -R u+w "${REPO_DIR}"

if [ "${BEFORE_HASH}" != "${AFTER_HASH}" ]; then
  echo "FAIL: repository modified during read-only inspection/restore" >&2
  exit 1
fi

echo "OK: legacy repo verified at ${REPO_DIR}, v1=${SNAP_V1}, zero writes confirmed."
