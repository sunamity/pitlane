#!/usr/bin/env bash
# End-to-end test: one `pitlane serve`, one `pitlane agent` on the local Docker engine, and a fixture
# git repository with a dirty work tree. Exercises the CLI exactly as a user or an agent would.
#
#   test/e2e/e2e.sh
#
# Needs: go, docker (with BuildKit), git, python3, curl, GNU timeout. Runs on GitHub's ubuntu-latest.
# Env:
#   E2E_KEEP=1              keep the temp dir (logs, data dir, fixture repo) after the run
#   E2E_SKIP_IMAGE_BUILD=1  reuse an existing $E2E_IMAGE instead of building it
#   E2E_IMAGE               base/helper image tag to build and use (default pitlane-base:e2e)
#   E2E_STEP_TIMEOUT        seconds any single CLI call may take (default 300)
#   DOCKER_HOST             the Docker daemon to use (the docker CLI and the agent both honour it); required
#   E2E_ALLOW_DEFAULT_DOCKER  1 to use the default daemon instead (CI runners only)
#   TMPDIR                  where the temp dir goes. The agent bind-mounts job directories from it,
#                           so with a daemon in a VM or container it must be a path the daemon sees
#                           at the same location.
set -euo pipefail

if [[ -z ${DOCKER_HOST:-} && ${E2E_ALLOW_DEFAULT_DOCKER:-} != 1 ]]; then
  echo "e2e: set DOCKER_HOST to a dedicated daemon, or E2E_ALLOW_DEFAULT_DOCKER=1 on a throwaway machine such as CI" >&2
  exit 2
fi
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
FIXTURE=$ROOT/test/e2e/fixture
IMAGE=${E2E_IMAGE:-pitlane-base:e2e}
STEP_TIMEOUT=${E2E_STEP_TIMEOUT:-300}
# The agent's name and the project are unique per run: everything the agent creates is labelled
# dev.pitlane.agent=$MACHINE (cleanup selects exactly that), and mirror and cache volumes are named
# after the project, so two runs on one Docker engine never touch each other's objects.
RUN_ID=${E2E_RUN_ID:-$$-$RANDOM}
MACHINE=e2e-$RUN_ID
PROJECT=e2e-$RUN_ID
# The binaries run a version of their own, whose default base image is pitlane-base:$VERSION: the
# image above under that exact tag (only a machine on its release's default base builds images).
VERSION=$(od -An -N6 -tx1 /dev/urandom | tr -d ' \n') # like a commit: machines report a release, dev or a commit
HELPER=pitlane-base:$VERSION

TMP=$(mktemp -d "${TMPDIR:-/tmp}/pitlane-e2e.XXXXXX")
PL=$TMP/bin/pitlane
E2E_HOME=$TMP/home # pitlane's config (~/.config/pitlane) and agent work dir live here, not in $HOME
DATA=$TMP/data
REPO=$TMP/repo
LOGS=$TMP/logs
AGENT_CFG=$E2E_HOME/.config/pitlane/agent.yaml
MARKER=snap-$RANDOM-$$
SERVER_PID=
AGENT_PID=
TERM_PID=
REQ_PID=
mkdir -p "$TMP/bin" "$E2E_HOME" "$LOGS"

# Every pitlane call sees only the temp HOME and never the caller's PITLANE_SERVER/PITLANE_TOKEN.
PLENV=(env -u PITLANE_SERVER -u PITLANE_TOKEN HOME="$E2E_HOME" XDG_CONFIG_HOME="$E2E_HOME/.config")

# Python snippet prefix: reads a JSON list of jobs (or an object wrapping one) from stdin into `jobs`.
JOBS_PY='import json, sys
d = json.load(sys.stdin)
jobs = d if isinstance(d, list) else (d.get("jobs") or d.get("items") or [])
'

log() { printf '\n==> %s\n' "$*"; }
ok() { printf '  ok  %s\n' "$*"; }
die() {
  printf '\nFAIL: %s\n' "$*" >&2
  exit 1
}

pl() { "${PLENV[@]}" timeout "$STEP_TIMEOUT" "$PL" "$@"; }
in_repo() { (cd "$REPO" && "$@"); }

# expect WANT NAME CMD...: run CMD (stdout in $LOGS/NAME.out, stderr in $LOGS/NAME.err) and check
# its exit code.
expect() {
  local want=$1 name=$2 got=0
  shift 2
  "$@" >"$LOGS/$name.out" 2>"$LOGS/$name.err" || got=$?
  if [[ $got != "$want" ]]; then
    cat "$LOGS/$name.out" "$LOGS/$name.err" >&2
    die "$name: exit code $got, want $want"
  fi
  ok "$name: exit $got"
}

# contains NAME TEXT: the output (stdout or stderr) of step NAME contains TEXT.
contains() {
  # grep the files directly: `cat | grep -q` fails under pipefail when grep exits early (SIGPIPE)
  grep -qsF -- "$2" "$LOGS/$1.out" "$LOGS/$1.err" || {
    cat "$LOGS/$1.out" "$LOGS/$1.err" >&2
    die "$1: output lacks '$2'"
  }
  ok "$1: output has '$2'"
}

# wait_for DESC SECONDS CMD...: poll CMD every second until it succeeds.
wait_for() {
  local desc=$1 end=$((SECONDS + $2))
  shift 2
  until "$@"; do
    ((SECONDS < end)) || die "timed out waiting for $desc"
    sleep 1
  done
  ok "$desc"
}

# job_field CASE FIELD: FIELD of the newest job labelled e2e-case=CASE ("none" if there is none).
job_field() {
  pl jobs --label "e2e-case=$1" --json |
    python3 -c "$JOBS_PY"'print(jobs[0].get(sys.argv[1], "") if jobs else "none")' "$2"
}
job_is() { [[ $(job_field "$1" state) == "$2" ]]; }

alive() { [[ -n $1 ]] && kill -0 "$1" 2>/dev/null; }

server_up() {
  alive "$SERVER_PID" || die "pitlane serve exited; see $LOGS/server.log"
  curl -fsS "$URL/healthz" >/dev/null 2>&1
}

machine_online() {
  alive "$AGENT_PID" || die "pitlane agent exited; see $LOGS/agent.log"
  pl machines --json | python3 -c 'import json, sys
d = json.load(sys.stdin)
ms = d if isinstance(d, list) else (d.get("machines") or [])
sys.exit(0 if any(m.get("name") == sys.argv[1] and m.get("online") for m in ms) else 1)' "$MACHINE"
}

no_job_leftovers() {
  [[ -z $(docker ps -aq --filter "label=dev.pitlane.agent=$MACHINE" --filter label=dev.pitlane.job) ]] &&
    [[ -z $(docker network ls -q --filter "label=dev.pitlane.agent=$MACHINE") ]] &&
    [[ -z $(docker volume ls -q --filter "label=dev.pitlane.agent=$MACHINE" | grep '^pitlane-ws-' || true) ]]
}

stop() { # stop PID: SIGTERM, then SIGKILL after 20 s
  local pid=$1 i
  alive "$pid" || return 0
  kill -TERM "$pid" 2>/dev/null || true
  for ((i = 0; i < 20; i++)); do
    alive "$pid" || return 0
    sleep 1
  done
  kill -KILL "$pid" 2>/dev/null || true
}

cleanup() {
  local status=$?
  set +e
  if ((status != 0)); then
    for f in server agent; do
      [[ -f $LOGS/$f.log ]] || continue
      printf '\n----- last 100 lines of %s.log -----\n' "$f" >&2
      tail -n 100 "$LOGS/$f.log" >&2
    done
  fi
  stop "$TERM_PID"
  stop "$REQ_PID"
  stop "$AGENT_PID"
  stop "$SERVER_PID"
  local label=label=dev.pitlane.agent=$MACHINE
  docker ps -aq --filter "$label" | xargs -r docker rm -f >/dev/null
  docker network ls -q --filter "$label" | xargs -r docker network rm >/dev/null
  docker volume ls -q --filter "$label" | xargs -r docker volume rm -f >/dev/null
  # Images the agent built (labelled the same), and the pitlane-base:latest tag it gave the base
  # image for `FROM pitlane-base`, only while that tag is still this run's image.
  docker images -q --filter "$label" | sort -u | xargs -r docker rmi -f >/dev/null 2>&1
  [[ $(docker image inspect -f '{{.Id}}' pitlane-base:latest 2>/dev/null) == $(docker image inspect -f '{{.Id}}' "$IMAGE" 2>/dev/null) ]] &&
    docker rmi pitlane-base:latest >/dev/null 2>&1
  docker rmi "$HELPER" >/dev/null 2>&1 # this run's exact tag; the image stays under $IMAGE
  if [[ ${E2E_KEEP:-} == 1 ]]; then
    echo "kept $TMP"
  elif ! rm -rf "$TMP" 2>/dev/null; then
    # job outputs are written by root inside containers; remove them the same way
    docker run --rm -v "$TMP:/e2e" "$IMAGE" sh -c 'rm -rf /e2e/* /e2e/.[!.]*' >/dev/null 2>&1
    rm -rf "$TMP" 2>/dev/null || echo "could not fully remove $TMP" >&2
  fi
  if ((status == 0)); then echo "e2e: PASS"; else echo "e2e: FAIL (exit $status)" >&2; fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

for tool in go docker git python3 curl timeout; do
  command -v "$tool" >/dev/null || die "$tool is required"
done

log "build"
(cd "$ROOT" && go build -ldflags "-X github.com/sunamity/pitlane/internal/cli.Version=$VERSION" -o "$PL" ./cmd/pitlane)
expect 0 version pl version
if [[ ${E2E_SKIP_IMAGE_BUILD:-} != 1 ]]; then
  docker build -t "$IMAGE" --build-arg VERSION=e2e "$ROOT"
fi
docker image inspect "$IMAGE" >/dev/null || die "image $IMAGE is missing"
docker tag "$IMAGE" "$HELPER"
ok "image $IMAGE (as $HELPER)"

log "server"
PORT=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
URL=http://127.0.0.1:$PORT
cat >"$TMP/serve.yaml" <<EOF
listen: 127.0.0.1
port: $PORT
data_dir: $DATA
EOF
"${PLENV[@]}" "$PL" serve --config "$TMP/serve.yaml" >"$LOGS/server.log" 2>&1 &
SERVER_PID=$!
wait_for "server answers /healthz" 30 server_up
wait_for "admin token written" 10 test -s "$DATA/admin.token"
expect 0 login pl login --server "$URL" --token "$(cat "$DATA/admin.token")"
expect 0 min-free-disk pl settings set --min-free-disk 0 # a CI runner's disk may have less free than the default floor

expect 0 schema pl schema
python3 -c 'import json, sys; json.load(open(sys.argv[1]))' "$LOGS/schema.out" || die "pitlane schema: not JSON"
contains schema jobs.submit

log "project"
sed -e "s|^project: e2e$|project: $PROJECT|" "$FIXTURE/project.yaml" >"$TMP/project.yaml"
expect 0 apply-dry-run pl project apply "$TMP/project.yaml" --dry-run
expect 0 apply pl project apply "$TMP/project.yaml"
expect 0 project-get pl project get "$PROJECT" --json
contains project-get '"allow_command"'

log "machine"
pl machine invite --json >"$LOGS/invite.out"
CODE=$(python3 -c 'import json, sys
d = json.load(open(sys.argv[1]))
print(d.get("invite", d)["code"])' "$LOGS/invite.out") || die "machine invite: no code in output"
ok "invite code issued"
# The image built above, not the published one: join pulls nothing, the agent uses it.
# The code in the environment, as `pitlane machine invite` prints it (never on argv).
PITLANE_JOIN_CODE="$CODE" expect 0 join pl machine join --server "$URL" --name "$MACHINE" --cpus 2 --memory 2GiB --no-service --helper-image "$HELPER"
[[ -s $AGENT_CFG ]] || die "machine join did not write $AGENT_CFG"
grep -qF "helper_image: $HELPER" "$AGENT_CFG" || die "machine join did not keep --helper-image"
# This throwaway runtime has no cgroup slice to bound image builds with.
echo "allow_unbounded_builds: true" >>"$AGENT_CFG"
"${PLENV[@]}" "$PL" agent --config "$AGENT_CFG" >"$LOGS/agent.log" 2>&1 &
AGENT_PID=$!
wait_for "machine $MACHINE online" 60 machine_online

log "machine (join request, approved by an admin)"
# A second machine with its own HOME joins without a code; no agent runs for it.
REQ_HOME=$TMP/home-req
REQ_MACHINE=e2e-req
mkdir -p "$REQ_HOME"
env -u PITLANE_SERVER -u PITLANE_TOKEN -u PITLANE_JOIN_CODE HOME="$REQ_HOME" XDG_CONFIG_HOME="$REQ_HOME/.config" \
  timeout "$STEP_TIMEOUT" "$PL" machine join --server "$URL" --name "$REQ_MACHINE" --cpus 1 --memory 1GiB \
  --label asked --no-service --helper-image "$IMAGE" --wait 3m >"$LOGS/join-req.out" 2>"$LOGS/join-req.err" &
REQ_PID=$!
request_listed() {
  pl machine requests --json | python3 -c 'import json, sys
sys.exit(0 if any(r["name"] == sys.argv[1] and r["verify"].endswith("-····") for r in json.load(sys.stdin)) else 1)' "$REQ_MACHINE"
}
wait_for "join request listed, its code without the digits" 60 request_listed
# The admin gets the whole code from the machine itself, as a person would read it off its screen.
shown_code() { grep -o 'verification code [A-Z]*-[0-9]\{4\}' "$LOGS/join-req.out" | head -n 1 | cut -d' ' -f3; }
code_shown() { [[ -n $(shown_code) ]]; }
wait_for "the machine shows its verification code" 30 code_shown
VERIFY=$(shown_code)
expect 0 approve pl machine approve "$VERIFY" --label approved
contains approve "Approved $VERIFY"
got=0
wait "$REQ_PID" || got=$?
REQ_PID=
[[ $got == 0 ]] || {
  cat "$LOGS/join-req.out" "$LOGS/join-req.err" >&2
  die "join with approval: exit $got"
}
ok "join with approval: exit 0"
REQ_CFG=$REQ_HOME/.config/pitlane/agent.yaml
grep -qF "name: $REQ_MACHINE" "$REQ_CFG" || die "join with approval: $REQ_CFG lacks the machine name"
grep -qF -- "- approved" "$REQ_CFG" || die "join with approval: $REQ_CFG lacks the label the admin set"
expect 0 machines-req pl machines --json
contains machines-req "\"$REQ_MACHINE\""
expect 0 requests-empty pl machine requests
contains requests-empty "No pending join requests."
expect 0 events-req pl events --json
contains events-req machine.approved
expect 0 remove-req pl machine remove "$REQ_MACHINE"

log "fixture repo (dirty work tree)"
mkdir -p "$REPO"
cp -R "$FIXTURE/repo/." "$REPO/"
git -C "$REPO" init -q
git -C "$REPO" config user.name e2e
git -C "$REPO" config user.email e2e@example.invalid
git -C "$REPO" add -A
git -C "$REPO" commit -qm fixture
echo "$MARKER" >"$REPO/snapshot-marker.txt" # untracked
echo "dirty" >>"$REPO/README.md"            # modified
ok "repo at $(git -C "$REPO" rev-parse --short HEAD), dirty"

log "jobs"
expect 0 run-light in_repo pl run --project "$PROJECT" --scope light --label e2e-case=light
contains run-light "PITLANE_E2E_MARKER=$MARKER"
contains run-light "[setup] ran"
contains run-light "E2E_FROM_PROJECT=yes E2E_FROM_SCOPE=light"
# The project image is built by this machine from ci/ (FROM ${PITLANE_BASE}), and uploaded.
contains run-light "[pitlane] build: Step 1/"
contains run-light "image: built by pitlane from ci/"
contains run-light "[pitlane] uploaded pitlane.local/"
[[ $(job_field light image | python3 -c 'import ast, sys; print(ast.literal_eval(sys.stdin.read())["source"])') == built ]] ||
  die "the light job's image was not built on the machine"
ok "light job: image built on the machine"
expect 0 images pl images --project "$PROJECT" --json
python3 -c 'import json, sys
ims = json.load(sys.stdin)
sys.exit(0 if any(i["state"] == "built" and i["size"] > 0 for i in ims) else "images: none built: %r" % ims)' <"$LOGS/images.out"
ok "images: the built image is stored on the server"

expect 7 run-fail in_repo pl run --project "$PROJECT" --scope fail --label e2e-case=fail
expect 5 run-command in_repo pl run --project "$PROJECT" --label e2e-case=command -- sh -c 'exit 5'

rm -rf "$TMP/handoff-out"
expect 0 submit-handoff pl submit --project "$PROJECT" --scope light --snapshot --repo "$REPO" --handoff --no-cache \
  --label e2e-case=handoff --log "$TMP/handoff.log" --out-dir "$TMP/handoff-out" --result-file "$TMP/handoff.result"
[[ $(cat "$TMP/handoff.result") == "exit 0" ]] || die "result file: '$(cat "$TMP/handoff.result")', want 'exit 0'"
ok "result file says 'exit 0'"
[[ -s $TMP/handoff-out/result.txt ]] || die "outputs: result.txt missing from --out-dir"
ok "outputs written to --out-dir"
grep -qF "PITLANE_E2E_MARKER=$MARKER" "$TMP/handoff.log" || die "--log lacks the job output"
ok "log written to --log"

expect 0 run-svc in_repo pl run --project "$PROJECT" --scope svc --label e2e-case=svc
contains run-svc "redis answered PONG"
contains run-svc "[pitlane] service redis ready in"

log "cancellation"
# SIGTERM to a hand-off submit cancels its job and exits 130 (what a local queue does to abort).
"${PLENV[@]}" "$PL" submit --project "$PROJECT" --scope slow --snapshot --repo "$REPO" --handoff \
  --label e2e-case=term --log "$LOGS/term.log" --result-file "$TMP/term.result" >"$LOGS/term.out" 2>&1 &
TERM_PID=$!
wait_for "slow job running" 120 job_is term running
kill -TERM "$TERM_PID"
got=0
wait "$TERM_PID" || got=$?
[[ $got == 130 ]] || die "submit after SIGTERM: exit $got, want 130"
ok "submit after SIGTERM: exit 130"
[[ $(cat "$TMP/term.result") == cancelled ]] || die "result file: '$(cat "$TMP/term.result")', want 'cancelled'"
ok "result file says 'cancelled'"
wait_for "job cancelled on the server" 60 job_is term cancelled

expect 0 run-detach in_repo pl run --project "$PROJECT" --scope slow --detach --label e2e-case=cancel
wait_for "detached job running" 120 job_is cancel running
JOB=$(job_field cancel id)
expect 0 cancel pl cancel "$JOB"
expect 130 wait-cancelled pl wait "$JOB"

log "listing, events, MCP"
expect 0 jobs pl jobs --json
python3 -c "$JOBS_PY"'
states = {j["labels"].get("e2e-case"): j["state"] for j in jobs if j.get("labels")}
want = {"light": "passed", "fail": "failed", "command": "failed", "handoff": "passed",
        "svc": "passed", "term": "cancelled", "cancel": "cancelled"}
# Every job after the first found the image on the machine.
srcs = {j["labels"].get("e2e-case"): (j.get("image") or {}).get("source") for j in jobs if j.get("labels") and j["state"] != "cancelled"}
if srcs.get("fail") != "local":
    sys.exit("the second job did not use the local image: %r" % srcs)
bad = {k: (states.get(k), v) for k, v in want.items() if states.get(k) != v}
sys.exit("unexpected states (got, want): %r" % bad if bad else 0)' <"$LOGS/jobs.out"
ok "jobs --json: every case in its expected state"
[[ $(job_field fail exit_code) == 7 ]] || die "failed job: exit_code is not 7"
ok "jobs --label filter and exit_code"

expect 0 events pl events --json
contains events job.finished

# The scheduler's view: learned profiles (e2e jobs are too short to measure, so possibly none
# yet) and the scheduling cost on every job.
expect 0 profiles pl profiles --json
python3 -c 'import json, sys; d = json.load(sys.stdin); sys.exit(0 if isinstance(d, list) else "profiles: not a list")' <"$LOGS/profiles.out"
python3 -c "$JOBS_PY"'
sys.exit(0 if all(j.get("sched_cost") for j in jobs if j["state"] != "queued") else "a started job has no sched_cost")' <"$LOGS/jobs.out"
ok "profiles and scheduling costs"

# Drive `pitlane mcp` like a real client: keep stdin open until each response has arrived.
timeout 60 python3 - "$PL" "$E2E_HOME" >"$LOGS/mcp.out" 2>&1 <<'EOF' || die "MCP handshake: $(cat "$LOGS/mcp.out")"
import json, os, subprocess, sys

env = {k: v for k, v in os.environ.items() if k not in ("PITLANE_SERVER", "PITLANE_TOKEN")}
env.update(HOME=sys.argv[2], XDG_CONFIG_HOME=sys.argv[2] + "/.config")
p = subprocess.Popen([sys.argv[1], "mcp"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env, text=True)

def send(msg):
    p.stdin.write(json.dumps(msg) + "\n")
    p.stdin.flush()

def call(id, method, params):
    send({"jsonrpc": "2.0", "id": id, "method": method, "params": params})
    for line in p.stdout:
        m = json.loads(line)
        if m.get("id") == id:
            print(line.strip())
            assert "result" in m, "%s: %s" % (method, m)
            return m["result"]
    sys.exit("%s: no response" % method)

init = call(1, "initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                              "clientInfo": {"name": "e2e", "version": "0"}})
assert init.get("protocolVersion"), "initialize: no protocolVersion"
send({"jsonrpc": "2.0", "method": "notifications/initialized"})
names = {t["name"] for t in call(2, "tools/list", {})["tools"]}
missing = {"jobs_submit", "jobs_wait", "logs_get", "jobs_run"} - names
assert not missing, "tools/list lacks %s" % missing
res = call(3, "tools/call", {"name": "jobs_list", "arguments": {"label": "e2e-case=fail"}})
assert not res.get("isError"), "tools/call jobs_list: %s" % res
assert "e2e-case" in json.dumps(res), "tools/call jobs_list: job not found: %s" % res
p.stdin.close()
assert p.wait(timeout=10) == 0, "pitlane mcp exit code %s" % p.returncode
EOF
ok "mcp: initialize, tools/list (jobs_submit…), tools/call"

pl doctor --json >"$LOGS/doctor.out" 2>&1 || echo "  note: doctor reported failing checks (not fatal here)"

log "cleanup by the agent"
wait_for "no job containers, networks or workspace volumes left" 60 no_job_leftovers
