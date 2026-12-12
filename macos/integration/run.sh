#!/usr/bin/env bash
# Integration test of the menu bar app's core against a real `pitlane serve`: builds the server
# from this checkout, starts it on loopback with a temporary data directory, creates the app's
# operate token, an agent's submit token and a queued job, then runs the Swift integration test
# (macos/Tests/PitlaneCoreTests/IntegrationTests.swift), which lists, follows the event stream,
# is notified of the approval an agent requests (with the web UI link it opens) and cancels the job.
#
#   macos/integration/run.sh                    # on macOS, with Go and Swift
#   IT_SKIP_SWIFT=1 macos/integration/run.sh    # anywhere: start and seed the server, check it with curl
#
# Needs: go, git, curl, python3 (and swift unless IT_SKIP_SWIFT=1). IT_KEEP=1 keeps the temp dir.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
TMP=$(mktemp -d "${TMPDIR:-/tmp}/pitlane-macos-it.XXXXXX")
PL=$TMP/bin/pitlane
DATA=$TMP/data
LOGS=$TMP/logs
IT_HOME=$TMP/home
SERVER_PID=
mkdir -p "$TMP/bin" "$LOGS" "$IT_HOME"

cleanup() {
  local rc=$?
  if [[ -n $SERVER_PID ]]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  if [[ $rc != 0 ]]; then
    echo "--- server log (tail)" >&2
    tail -n 50 "$LOGS/server.log" >&2 || true
  fi
  if [[ ${IT_KEEP:-} == 1 ]]; then echo "kept $TMP"; else rm -rf "$TMP"; fi
}
trap cleanup EXIT

die() {
  echo "FAIL: $*" >&2
  exit 1
}
# Every pitlane call sees only the temp HOME, never the caller's login.
pl() { env -u PITLANE_SERVER -u PITLANE_TOKEN HOME="$IT_HOME" XDG_CONFIG_HOME="$IT_HOME/.config" "$PL" "$@"; }

echo "==> build"
(cd "$ROOT" && go build -o "$PL" ./cmd/pitlane)

echo "==> server"
PORT=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
URL=http://127.0.0.1:$PORT
cat >"$TMP/serve.yaml" <<YAML
listen: 127.0.0.1
port: $PORT
data_dir: $DATA
YAML
pl serve --config "$TMP/serve.yaml" >"$LOGS/server.log" 2>&1 &
SERVER_PID=$!
for _ in $(seq 1 150); do
  if curl -fsS "$URL/healthz" >/dev/null 2>&1 && [[ -s $DATA/admin.token ]]; then break; fi
  kill -0 "$SERVER_PID" 2>/dev/null || die "pitlane serve exited"
  sleep 0.2
done
[[ -s $DATA/admin.token ]] || die "the server wrote no admin token"
ADMIN=$(cat "$DATA/admin.token")

# token NAME SCOPE: prints the new token's secret.
token() {
  pl token create "$1" --scope "$2" --server "$URL" --token "$ADMIN" --json |
    python3 -c 'import json, sys; d = json.load(sys.stdin); print(d.get("secret") or d.get("token") or "")'
}
APP_TOKEN=$(token menubar operate)
AGENT_TOKEN=$(token coder-agent submit)
DEV_TOKEN=$(token dev-laptop submit)
[[ -n $APP_TOKEN && -n $AGENT_TOKEN && -n $DEV_TOKEN ]] || die "token create printed no secret"

echo "==> project and a queued job"
cat >"$TMP/project.yaml" <<YAML
project: demo
image: alpine:3
scopes:
  unit:
    command: "true"
    cost: { cpus: 1, memory: 1GiB }
YAML
pl project apply "$TMP/project.yaml" --server "$URL" --token "$ADMIN" >/dev/null
REPO=$TMP/repo
git init -q "$REPO"
git -C "$REPO" -c user.name=dev -c user.email=dev@example.com commit -q --allow-empty -m first
git -C "$REPO" checkout -q -b feature/login
JOB=$(cd "$REPO" && pl submit --project demo --scope unit --detach --json --server "$URL" --token "$DEV_TOKEN" |
  python3 -c 'import json, sys; d = json.load(sys.stdin); print((d.get("job") or d)["id"])')
[[ -n $JOB ]] || die "no job id"
echo "queued job $JOB (no machine runs it)"

export PITLANE_IT_SERVER=$URL PITLANE_IT_TOKEN=$APP_TOKEN PITLANE_IT_AGENT_TOKEN=$AGENT_TOKEN PITLANE_IT_JOB=$JOB
if [[ ${IT_SKIP_SWIFT:-} == 1 ]]; then
  echo "==> curl check"
  curl -fsS -H "Authorization: Bearer $APP_TOKEN" "$URL/v1/me"
  echo
  curl -fsS -H "Authorization: Bearer $APP_TOKEN" "$URL/v1/jobs?state=queued" |
    python3 -c 'import json, sys; print("queued:", [j["id"] for j in json.load(sys.stdin)])'
  curl -fsS -X POST -H "Authorization: Bearer $AGENT_TOKEN" -H "Content-Type: application/json" \
    -d '{"summary":"curl check","title":"Login form","labels":{"agent":"coder"}}' \
    "$URL/v1/projects/demo/approvals/branch:feature%2Flogin/request" |
    python3 -c 'import json, sys; d = json.load(sys.stdin); print("approval:", d["id"], d["state"], d["subject"])'
  curl -fsS -H "Authorization: Bearer $APP_TOKEN" "$URL/v1/approvals?state=pending" |
    python3 -c 'import json, sys
a, = json.load(sys.stdin)
assert a["subject"] == "branch:feature/login" and a["request_sha"] == a["head_sha"], a
print("pending:", a["subject"], a["request_sha"])'
  exit 0
fi

echo "==> swift test (integration)"
cd "$ROOT/macos"
swift test --filter IntegrationTests
