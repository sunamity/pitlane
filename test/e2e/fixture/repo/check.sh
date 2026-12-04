#!/bin/sh
# Fixture check: proves setup, env merge, the dirty-tree snapshot, caches and outputs all reached
# the job container. Usage: ./check.sh [exit-code]
set -eu
echo "[check] job=${PITLANE_JOB_ID:-?} project=${PITLANE_PROJECT:-?} scope=${PITLANE_SCOPE:-?}"
echo "[check] E2E_FROM_PROJECT=${E2E_FROM_PROJECT:-unset} E2E_FROM_SCOPE=${E2E_FROM_SCOPE:-unset}"
echo "[check] image: $(cat /etc/e2e-image-note)"
test -f .setup-ran
# snapshot-marker.txt is untracked in the fixture repo: it only gets here through the snapshot.
echo "PITLANE_E2E_MARKER=$(cat snapshot-marker.txt)"
mkdir -p /cache/e2e && date > /cache/e2e/last-run
echo "result of ${PITLANE_JOB_ID:-?}" > "$PITLANE_OUT/result.txt"
exit "${1:-0}"
