#!/usr/bin/env bash
# Web UI end-to-end test: a real `pitlane serve` (serving the embedded web/dist) and a real
# `pitlane agent` on the local Docker engine, then Playwright drives the UI in Chromium.
#
#   web/e2e/run.sh [ARGS]       run the Playwright tests (web/e2e/*.spec.ts; ARGS go to playwright test, e.g. work)
#   WEB_E2E_HOLD=1 web/e2e/run.sh   boot the server and agent, print how to reach them, and wait
#
# Needs: go, node (npm ci done in web/), docker, git, python3, curl. Env:
#   E2E_IMAGE               base/helper image (default pitlane-base:e2e); built unless
#   E2E_SKIP_IMAGE_BUILD=1  is set
#   PW_CHROMIUM             a Chromium binary to use instead of Playwright's own download
#   DOCKER_HOST             the Docker daemon to use (the docker CLI and the agent both honour it); required
#   E2E_ALLOW_DEFAULT_DOCKER  1 to use the default daemon instead (CI runners only)
#   TMPDIR                  as for test/e2e/e2e.sh: the agent bind-mounts job dirs from it
set -euo pipefail

if [[ -z ${DOCKER_HOST:-} && ${E2E_ALLOW_DEFAULT_DOCKER:-} != 1 ]]; then
  echo "web e2e: set DOCKER_HOST to a dedicated daemon, or E2E_ALLOW_DEFAULT_DOCKER=1 on a throwaway machine such as CI" >&2
  exit 2
fi

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
WEB=$ROOT/web
FIXTURE=$WEB/e2e/fixture
IMAGE=${E2E_IMAGE:-pitlane-base:e2e}
# Everything the agent creates is labelled dev.pitlane.agent=$MACHINE; cleanup removes exactly
# that label, so the name is unique per run (two runs on one Docker engine never touch each other).
MACHINE=${WEB_E2E_MACHINE:-web-e2e-$$-$RANDOM}
# The project too: its mirror and cache volumes are named after it, not after the machine.
PROJECT=web-e2e-$$-$RANDOM
# The binaries run version $VERSION, whose default base image is pitlane-base:$VERSION: the image
# under that exact tag (only a machine on its release's default base builds images). The fixture
# project pulls the same image under a name of its own (pitlane-base is reserved).
VERSION=$(od -An -N6 -tx1 /dev/urandom | tr -d ' \n') # like a commit: machines report a release, dev or a commit
HELPER=pitlane-base:$VERSION
PROJECT_IMAGE=pitlane-web-e2e-project:$VERSION

TMP=$(mktemp -d "${TMPDIR:-/tmp}/pitlane-web-e2e.XXXXXX")
PL=$TMP/bin/pitlane
HOME_DIR=$TMP/home
DATA=$TMP/data
LOGS=$TMP/logs
REPO=$TMP/repo
SERVER_PID=
AGENT_PID=
GITHUB_PID=
mkdir -p "$TMP/bin" "$HOME_DIR" "$LOGS"
PLENV=(env -u PITLANE_SERVER -u PITLANE_TOKEN HOME="$HOME_DIR" XDG_CONFIG_HOME="$HOME_DIR/.config")
pl() { "${PLENV[@]}" "$PL" "$@"; }
log() { printf '\n==> %s\n' "$*"; }
die() {
  printf '\nFAIL: %s\n' "$*" >&2
  exit 1
}
alive() { [[ -n $1 ]] && kill -0 "$1" 2>/dev/null; }
stop() {
  local pid=$1 i
  alive "$pid" || return 0
  kill -TERM "$pid" 2>/dev/null || true
  for ((i = 0; i < 20; i++)); do
    alive "$pid" || return 0
    sleep 1
  done
  kill -KILL "$pid" 2>/dev/null || true
}
wait_for() {
  local desc=$1 end=$((SECONDS + $2))
  shift 2
  until "$@"; do
    ((SECONDS < end)) || die "timed out waiting for $desc"
    sleep 1
  done
}
cleanup() {
  local status=$?
  set +e
  if ((status != 0)); then
    for f in server agent github; do
      [[ -f $LOGS/$f.log ]] && { printf '\n----- %s.log -----\n' "$f" >&2; tail -n 60 "$LOGS/$f.log" >&2; }
    done
  fi
  stop "$AGENT_PID"
  stop "$SERVER_PID"
  stop "$GITHUB_PID"
  # Only what this run's agent created: selected by its exact label.
  local label=label=dev.pitlane.agent=$MACHINE
  docker ps -aq --filter "$label" | xargs -r docker rm -f >/dev/null
  docker network ls -q --filter "$label" | xargs -r docker network rm >/dev/null
  docker volume ls -q --filter "$label" | xargs -r docker volume rm -f >/dev/null
  # Images the agent built (labelled the same), and the pitlane-base:latest tag it gave the base
  # image for `FROM pitlane-base`, only while that tag is still this run's image.
  docker images -q --filter "$label" | sort -u | xargs -r docker rmi -f >/dev/null 2>&1
  [[ $(docker image inspect -f '{{.Id}}' pitlane-base:latest 2>/dev/null) == $(docker image inspect -f '{{.Id}}' "$IMAGE" 2>/dev/null) ]] &&
    docker rmi pitlane-base:latest >/dev/null 2>&1
  docker rmi "$HELPER" "$PROJECT_IMAGE" >/dev/null 2>&1 # this run's exact tags; the image stays under $IMAGE
  rm -rf "$TMP" 2>/dev/null || docker run --rm -v "$TMP:/t" "$IMAGE" sh -c 'rm -rf /t/* /t/.[!.]*' >/dev/null 2>&1
  rm -rf "$TMP" 2>/dev/null
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

log "build"
(cd "$ROOT" && go build -ldflags "-X github.com/sunamity/pitlane/internal/cli.Version=$VERSION" -o "$PL" ./cmd/pitlane)
if [[ ${E2E_SKIP_IMAGE_BUILD:-} != 1 ]]; then
  docker build -q -t "$IMAGE" --build-arg VERSION=e2e "$ROOT" >/dev/null
fi
docker image inspect "$IMAGE" >/dev/null || die "image $IMAGE is missing"
docker tag "$IMAGE" "$HELPER"
docker tag "$IMAGE" "$PROJECT_IMAGE"

log "server"
free_port() { python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])'; }
PORT=${WEB_E2E_PORT:-$(free_port)}
URL=http://127.0.0.1:$PORT
# ui_listen behind a stand-in for Cloudflare Access: the spec serves the team's keys (JWKS) on
# JWKS_PORT and signs assertions with them; the server fetches the keys on first use.
UI_PORT=$(free_port)
JWKS_PORT=$(free_port)
ACCESS_AUD=pitlane-web-e2e
# The Work view reads a stand-in GitHub (e2e/fake-github.mjs) with a throwaway token; the spec sets
# the repository's pull requests, checks and tags through it.
GITHUB_PORT=$(free_port)
GITHUB_REPO=example-org/web-e2e
GITHUB_TOKEN=e2e-not-a-real-token-$RANDOM
(umask 077 && printf '%s\n' "$GITHUB_TOKEN" >"$TMP/github.token") # the server refuses a token others can read
node "$WEB/e2e/fake-github.mjs" "$GITHUB_PORT" "$GITHUB_REPO" "$GITHUB_TOKEN" >"$LOGS/github.log" 2>&1 &
GITHUB_PID=$!
wait_for "fake GitHub" 10 curl -sS "http://127.0.0.1:$GITHUB_PORT/" -o /dev/null
cat >"$TMP/serve.yaml" <<EOF
listen: 127.0.0.1
port: $PORT
data_dir: $DATA
ui_listen: 127.0.0.1:$UI_PORT
auth:
  cloudflare_access:
    team_domain: example.cloudflareaccess.com
    audience: $ACCESS_AUD
    certs_url: http://127.0.0.1:$JWKS_PORT/cdn-cgi/access/certs
    default_scope: read
    scopes:
      operate:
        emails: [operator@example.com]
github_token_file: $TMP/github.token
github_api_url: http://127.0.0.1:$GITHUB_PORT
EOF
"${PLENV[@]}" "$PL" serve --config "$TMP/serve.yaml" >"$LOGS/server.log" 2>&1 &
SERVER_PID=$!
wait_for "server" 30 curl -fsS "$URL/healthz" -o /dev/null 2>/dev/null
wait_for "admin token" 10 test -s "$DATA/admin.token"
ADMIN=$(cat "$DATA/admin.token")
pl login --server "$URL" --token "$ADMIN" >/dev/null
pl settings set --min-free-disk 0 >/dev/null # a CI runner's disk may have less free than the default floor

log "project and machine"
sed -e "s|__IMAGE__|$PROJECT_IMAGE|" -e "s|^project: web-e2e$|project: $PROJECT|" "$FIXTURE/project.yaml" >"$TMP/project.yaml"
pl project apply "$TMP/project.yaml" >/dev/null
CODE=$(pl machine invite --json | python3 -c 'import json, sys; d = json.load(sys.stdin); print(d.get("invite", d)["code"])')
pl machine join --server "$URL" --code "$CODE" --name "$MACHINE" --cpus 2 --memory 2GiB --no-service >/dev/null
AGENT_CFG=$HOME_DIR/.config/pitlane/agent.yaml
sed -i.bak '/^helper_image:/d' "$AGENT_CFG"
printf 'helper_image: %s\nallow_unbounded_builds: true\n' "$HELPER" >>"$AGENT_CFG" # no cgroup slice to bound builds here
"${PLENV[@]}" "$PL" agent --config "$AGENT_CFG" >"$LOGS/agent.log" 2>&1 &
AGENT_PID=$!
machine_online() { pl machines --json | python3 -c 'import json, sys; sys.exit(0 if any(m["name"] == sys.argv[1] and m["online"] for m in json.load(sys.stdin)) else 1)' "$MACHINE"; }
wait_for "machine online" 60 machine_online

mkdir -p "$REPO"
cp -R "$FIXTURE/repo/." "$REPO/"
git -C "$REPO" init -q -b main
git -C "$REPO" -c user.name=e2e -c user.email=e2e@example.invalid add -A
git -C "$REPO" -c user.name=e2e -c user.email=e2e@example.invalid commit -qm fixture

export PITLANE_E2E_URL=$URL PITLANE_E2E_ADMIN=$ADMIN PITLANE_E2E_BIN=$PL PITLANE_E2E_REPO=$REPO
export PITLANE_E2E_HOME=$HOME_DIR PITLANE_E2E_MACHINE=$MACHINE PITLANE_E2E_IMAGE=$IMAGE PITLANE_E2E_PROJECT=$PROJECT
export PITLANE_E2E_UI_URL=http://127.0.0.1:$UI_PORT PITLANE_E2E_JWKS_PORT=$JWKS_PORT PITLANE_E2E_ACCESS_AUD=$ACCESS_AUD
export PITLANE_E2E_ACCESS_KEY=$TMP/access-key.pem # the stand-in Access team's key, for the whole run
export PITLANE_E2E_GITHUB_URL=http://127.0.0.1:$GITHUB_PORT PITLANE_E2E_GITHUB_TOKEN=$GITHUB_TOKEN
if [[ ${WEB_E2E_HOLD:-} == 1 ]]; then
  log "holding: $URL (admin token in $DATA/admin.token); Ctrl-C to stop"
  printf 'export PITLANE_E2E_URL=%q PITLANE_E2E_ADMIN=%q PITLANE_E2E_BIN=%q PITLANE_E2E_REPO=%q PITLANE_E2E_HOME=%q PITLANE_E2E_MACHINE=%q PITLANE_E2E_PROJECT=%q PITLANE_E2E_UI_URL=%q PITLANE_E2E_JWKS_PORT=%q PITLANE_E2E_ACCESS_AUD=%q PITLANE_E2E_ACCESS_KEY=%q PITLANE_E2E_GITHUB_URL=%q PITLANE_E2E_GITHUB_TOKEN=%q\n' \
    "$URL" "$ADMIN" "$PL" "$REPO" "$HOME_DIR" "$MACHINE" "$PROJECT" "http://127.0.0.1:$UI_PORT" "$JWKS_PORT" "$ACCESS_AUD" "$PITLANE_E2E_ACCESS_KEY" "$PITLANE_E2E_GITHUB_URL" "$GITHUB_TOKEN" >"${WEB_E2E_ENV_FILE:-/dev/stdout}"
  while alive "$SERVER_PID" && alive "$AGENT_PID" && alive "$GITHUB_PID"; do sleep 2; done
  die "server, agent or fake GitHub exited"
fi

log "playwright"
cd "$WEB"
npx playwright test "$@"
echo "web e2e: PASS"
