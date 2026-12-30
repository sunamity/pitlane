# Writing adapters

This guide is written for AI agents (and people) that connect Pitlane to another tool: a local job queue, an agent runtime, a dashboard, a status check. Adapters live in your own repositories, never in this one. They use only the public contract described here.

Placeholders used below: server `http://pitlane.example.ts.net:7420`, project `example`, token `$PITLANE_TOKEN`.

## 1. Contract surfaces

| Surface | Use it for | Source of truth |
| --- | --- | --- |
| CLI with `--json` | Shell adapters; anything that ships code (snapshots, uploads) | `pitlane help`, `pitlane <cmd> --help` |
| HTTP API | Long-running adapters in any language | `pitlane schema` (offline) or `GET /v1/schema` |
| Events (SSE) | Reacting to state changes without polling | `GET /v1/events` |
| MCP | Agents that call tools directly | `pitlane mcp`, see [mcp.md](mcp.md) |

All four come from one operation table (`internal/api/ops.go`): the HTTP route, the MCP tool (`jobs.submit` → `jobs_submit`) and the CLI command cannot drift apart. `pitlane schema` prints every operation (name, method, path, minimum scope, summary), the event types and the error codes as JSON. Read it instead of guessing.

### HTTP

- Every request except `/healthz`, `POST /v1/machines/join` and the join request calls (`POST /v1/machines/requests`, and `GET /v1/machines/requests/{id}` with the request secret in `X-Pitlane-Request-Secret`) sends `Authorization: Bearer <token>`. Scopes, each implying the ones before it: `read` (view only), `submit`, `operate`, `admin`.
- JSON in, JSON out. A few endpoints are raw: `logs.get` (log bytes), `git.upload` (a git bundle), `events.watch` (SSE).
- Writes accept an optional `request_id`. A retry with the same token and `request_id` returns the first result instead of acting twice. Always set it when you retry.
- `jobs.wait` and `logs.get` long-poll with `wait_ms` (max 60000). Loop on them; never sleep-poll `jobs.get`.

| Operation | HTTP | Scope |
| --- | --- | --- |
| `jobs.submit` | `POST /v1/jobs` | submit |
| `jobs.list` | `GET /v1/jobs?state=&project=&label=k=v&limit=&before=&brief=` | read |
| `jobs.stats` | `GET /v1/jobs/stats?project=&label=k=v&hours=24` | read |
| `jobs.get` / `jobs.wait` | `GET /v1/jobs/{id}` / `GET /v1/jobs/{id}/wait?wait_ms=` | read |
| `jobs.cancel` | `POST /v1/jobs/{id}/cancel` | submit (own jobs), operate (any) |
| `jobs.cancel_matching` | `POST /v1/jobs/cancel` with `{"filter":{"labels":{…}}}` | operate |
| `jobs.withdraw` | `POST /v1/jobs/{id}/withdraw` | submit |
| `jobs.prioritize` | `POST /v1/jobs/{id}/prioritize` | operate |
| `logs.get` | `GET /v1/jobs/{id}/log?offset=&wait_ms=` | read |
| `outputs.get` | `GET /v1/jobs/{id}/outputs` → `{name: base64}` | read |
| `git.negotiate` / `git.upload` | `POST /v1/projects/{project}/git/negotiate` / `…/git/upload` | submit |
| `events.watch` / `events.list` | `GET /v1/events` (SSE) / `GET /v1/events/list` | read |
| `agents.list` | `GET /v1/agents?hours=24` | read |
| `work.list` | `GET /v1/work?project=&limit=` | the project's `vcs.expose` (default operate) |
| `releases.next` | `GET /v1/projects/{project}/release` | the project's `vcs.expose` (default operate) |
| `machines.list`, `machines.invite`, `machines.requests` / `machines.approve` (by verification code only) / `machines.reject` / `machines.reject_source` (join with approval), `projects.*`, `settings.*`, `tokens.*`, `usage.report`, `savings.*`, `cloud.*`, `profiles.list`, `images.*`, `doctor` | see `pitlane schema` | varies |

`logs.get` returns the raw bytes from `offset` and these headers: `X-Pitlane-State`, `X-Pitlane-Attempt`, `X-Pitlane-Machine`, `X-Pitlane-Log-Size`. Next request: `offset` += bytes received. Stop when the state is final and no bytes came back.

**Shipping code.** A job names a commit that must already be in the server's mirror, or `jobs.submit` fails with `commit_missing`. The CLI does this for you: `--snapshot` commits the dirty work tree to a throwaway, deterministic commit, and `git.negotiate` plus `git.upload` send only the missing objects. Shell out to `pitlane submit` rather than reimplementing this. If you must do it over HTTP: `negotiate {commit}` → if not `present`, `git bundle create` the commit `--not` the returned `tips` you have locally → `POST` the bundle to `upload`.

### Jobs

States: `queued → running → passed | failed | cancelled | error`, plus `withdrawn` (a hand-off job taken back while queued) and `lost` (the lease expired more than `max_attempts` times). Final states: `passed failed cancelled withdrawn lost error`. A running job whose machine stops heartbeating goes back to `queued` (event `job.requeued`, `attempt` + 1), and its log continues with a `[pitlane] … requeued` line.

A job's spec (image, command, env, cost, services) is frozen when it is submitted. Applying a new project version never changes a queued job.

Dedupe: by default an identical active job (same project, scope, commit, command and extra submit env) is joined, and `SubmitResult.joined` is `true`. Labels are not part of the key: a joined job keeps the labels of whoever submitted it first. Pass `dedupe_key: ""` to never join. Hand-off jobs never join and are never joined.

Supersede: `supersede_key` (e.g. `branch=fix-vat session=s1`) cancels your older **queued** jobs with the same key, project, scope, command and extra env, whatever their commits; running jobs finish, and so do jobs another token or session joined. `SubmitResult.superseded` lists the cancelled ids, and each ends `cancelled` with the reason `superseded by <id>` (`job.finished`). `pitlane run` and `jobs_run` send `branch=<branch> session=<id>` by default when the job has a session label. An adapter that queues runs for a branch sets its own key, or none to keep every run.

Flaky: a job whose fingerprint both passed and failed in jobs that ran carries `flaky: true`, as do cache hits of such a pass.

### Events

`GET /v1/events?since=<seq>&types=job.started,job.finished` is a Server-Sent Events stream:

```
id: 1042
event: job.finished
data: {"seq":1042,"org":"default","type":"job.finished","at":"2026-12-04T10:00:00Z","actor":"","job_id":"…","machine":"mac-1","project":"example","labels":{"session":"s-123"},"data":{"state":"passed","exit_code":0,"attempt":1}}

: keepalive
```

- `id` is the event's `seq`, strictly increasing. On reconnect, send `Last-Event-ID: <last seq>` (or `?since=`). The server replays everything after it, so you miss nothing across restarts. Persist the last seq if you must survive your own restarts.
- Lines starting with `:` are keep-alives (every 15 s). Ignore them.
- There is no server-side label filter. Every job event carries the job's `labels`; filter on them client-side.
- `GET /v1/events/list?since=&types=&limit=` returns the same events as a JSON page (`newest=true`: the latest `limit` events, newest first; `before=<seq>` for the page before). It is also the audit log: events with an `actor` (token name) were caused by that token.

| Type | Emitted when | `data` (v0.1) |
| --- | --- | --- |
| `job.queued` | a job is accepted (not when joined) | `state`, `scope`, `commit` |
| `job.started` | a machine leased it (the event's `machine` names it) | `state`, `attempt` |
| `job.requeued` | a lease expired, its machine was removed, or it was killed for memory below its declared limit (`reason` `oom`: it runs again at its declared memory and the attempt does not count), or an attempt failed before its command started for a reason of the machine (`infra: true`: it runs on another machine, the attempt does not count) | `state`, `attempt`, `reason`; `infra`, `excluded` (the machines it will not run on) |
| `job.preempted` | a preemptible job was stopped for a higher-priority one and queued again (the attempt does not count) | `state`, `attempt`, `reason` |
| `job.finished` | any final state | `state`, `attempt`, `reason`, `exit_code` (when there is one) |
| `job.cancel_requested` | cancel on a running job (the machine stops it at its next heartbeat) | `reason` |
| `job.prioritized` | moved to the front | `priority` |
| `job.phase` | a running attempt moved on: `setup` (images, checkout), `services` (starting services, waiting for their readiness checks), `running` (the command) | `phase`, `attempt` |
| `machine.invited` | a join code was created (never the code itself) | `expires_at`, `labels` |
| `machine.requested` | a machine without a code asked to join (no actor) | `request`, `verify`, `name`, `platform`, `source` |
| `machine.approved`, `machine.rejected` | an admin decided a join request (`machine.joined` follows an approval once the machine collects its token) | `request`, `verify` (digits hidden: `KITE-····`), `name`, `platform`, `source` (`verify` and `source` are `••••` below admin) |
| `machine.joined` | a machine joined | `budget`, `labels`, `platform`, `version` |
| `machine.state` | drain, pause or resume | `state` (`active`, `draining`, `paused`) |
| `machine.budget` | an admin set a machine's budget on the server, or reset it to the machine's own | `budget` (or `reset: true`), `machine_budget` |
| `machine.disk_low` | the disk a machine's jobs fill went below `min_free_disk`: it takes no new jobs | `disk_free`, `disk_total` (bytes), `min_free_disk` |
| `machine.disk_ok` | that disk has room again (the floor plus 1 GiB), or the floor was turned off | `disk_free`, `disk_total`, `min_free_disk` |
| `machine.unhealthy` | a machine's container runtime stopped answering: it takes no jobs | `reason` |
| `machine.healthy` | it answers again | |
| `machine.quarantined` | infrastructure errors in a row (or a failed trial job): no jobs until `until`, then one trial job | `reason`, `errors`, `wait`, `until` |
| `machine.unquarantined` | a job's command started there, or someone resumed it | `reason` |
| `machine.removed` | a machine was forgotten | |
| `project.applied` | a new project version | `version` |
| `settings.changed` | settings replaced | `limits`, `lease_ttl`, `max_attempts`, `log_max`, `retention`, `reserve_after` and the scheduling knobs (architecture §3) |
| `savings.changed` | the savings config (prices, machine costs, rates) was replaced | |
| `cloud.config_changed` | the cloud overflow config was replaced (never the credentials) | |
| `cloud.worker_started`, `cloud.worker_joined`, `cloud.worker_removed` | a cloud overflow worker was started, joined as a machine, or deleted | `provider`, `size`; started: `worker`, `image`, `warm` (the project whose prepared disk it boots from), `jobs`; joined (the event's `machine` is the worker): `boot_s`, `image`; removed: `worker`, `reason`, `hours`, `cost`, `boot_s` |
| `cloud.baked` | a provider's worker image for a release was baked, or the bake failed | `provider`, `release`, `s` (seconds it took), `image` or `error` |
| `cloud.warm_dropped` | a version of a project's prepared disk was deleted as broken: a worker booted from it did not join in time or failed at the provider first, or the provider refused it; or deleted late, replaced or deleted by hand while workers ran from it | `provider`, `project`, `version`, `cause` (`boot_timeout`: it may only have been slow; `failed_vm`; `refused`; `replaced`; `deleted`), `reason`; for the first three causes also `worker`, `s` (the worker's seconds since its creation) and `boot_timeout` |
| `token.created`, `token.revoked` | token changes (never the secret) | `name`, `scopes` |
| `device.paired`, `device.revoked` | a phone was paired (actor: its person) or unpaired; its token's `token.created` / `token.revoked` come with it | `device`, `name`; paired: `platform`, `scopes` |
| `work.updated` | a VCS sync changed a project's stored pull requests or release state (the event's `project` names it; nothing is emitted when a sync finds no change) | `repo`, `prs` (how many changed), `release` (whether the release state did) |
| `approval.requested`, `approval.withdrawn`, `approval.decided`, `attachment.added`, `attachment.deleted` | an approval was requested, withdrawn, decided, or got or lost an attachment (architecture §11); no text, so read `approvals.get` for it | `approval` (an opaque id), `attachment`, `decision`, `request`, `round`; an issue's attachment carries `issue` (its key) instead of `approval` |
| `issue.created`, `issue.updated`, `issue.commented`, `issue.linked` | an issue was filed (or imported), changed, commented on, or got or lost a link or a dependency (architecture §12); no text, so read `issues.get` for it | `key` (e.g. `WEB-12`), `number`, `fields` (updated: the activity kinds that changed), `seq` (commented), `kind`, `ref` and `removed` (linked; `kind` `blocked_by` or `blocks` for a dependency, `ref` the other issue's key), `imported` |
| `issue.ready` | a `todo` issue's last open blocker closed or was removed: it may start (architecture §12) | `key`, `number` |
| `image.built`, `image.loaded`, `image.deleted` | a machine uploaded a project image it built, a machine downloaded one to load it, an admin or the retention deleted one (architecture §4, Images) | `key`, `platform`, `tag`, `size`, `built_by` |

A job answered from the test-result cache (architecture §2) emits `job.queued` and then `job.finished` (`passed`, exit 0) in the same instant, and every event of it carries `cached_from`, the job that passed with the same inputs. It never emits `job.started`.

Treat `data` keys as optional, and ignore unknown event types and unknown fields. New ones get added; existing ones never change meaning.

### Errors

Every non-2xx response is `{"code": "...", "message": "...", "next": "..."}`. Branch on `code`, never on `message`. `next` names the operation or command that fixes it.

| Code | HTTP | Meaning → what to do |
| --- | --- | --- |
| `bad_request` | 400 | Malformed input. Fix the request. |
| `invalid_spec` | 400 | Project spec rejected by validation; `message` says where. |
| `unknown_scope` | 400 | The project has no such scope → `projects.get`. |
| `command_not_allowed` | 400 | A custom command on a scope without `allow_command`. Use the project's `run` scope. |
| `unauthorized` | 401 | Missing or revoked token. |
| `invite_invalid` | 401 | Join code unknown, used or expired → `machines.invite`. |
| `forbidden` | 403 | The token lacks the scope. Don't retry. |
| `join_requests_disabled` | 403 | The server takes no join requests (`join_requests: off`). Ask an admin for an invite. |
| `join_rejected` | 403 | An admin rejected the join request. |
| `join_expired` | 410 | The join request is unknown, expired or replaced by a newer one (also for a wrong secret), or the machine it created was removed. Ask to join again. |
| `superseded` | 409 | A newer poll of the same join request took over (at most 2 at once). Poll from one place. |
| `not_found` / `unknown_project` | 404 | Wrong id or name → `jobs.list` / `projects.list`. |
| `stale_lease` | 409 | Machine protocol only: the lease moved on. |
| `not_queued` | 409 | Withdraw or prioritize lost the race: a machine already claimed the job. Follow it instead. |
| `not_withdrawable` | 409 | Only hand-off jobs can be withdrawn. |
| `no_idle_machine` | 409 | `if_idle` and no matching machine is waiting right now. Run locally, or submit without it. |
| `conflict` | 409 | A concurrent change; re-read and retry. |
| `commit_missing` | 412 | Upload first → `git.negotiate` + `git.upload` (the CLI's `--snapshot` / `--commit` do it). |
| `no_capacity` | 422 | No online machine could ever fit this cost or these labels → `machines.list`. |
| `image_building` | 409 | Machine protocol only: another machine builds this image; wait with `GET /v1/images/{key}/{platform}?wait_ms=`. |
| `too_large` | 413 | An image upload over `image_max`, or an approval attachment over `attachment_max`, `attachments_project_max` or `attachments_total_max`. |
| `unsupported_type` | 415 | An approval attachment that is not png, jpeg, webp, gif, mp4 or webm (by its bytes). |
| `person_required` | 403 | A people operation (`approvals.decide`) with a bearer token, or with a token-login session where Cloudflare Access is configured: a person decides in the web UI. |
| `build_refused` | 403 | Machine protocol only: this machine may not build the image (not on the key's base, `build_labels`); it loads the image once another machine built it. |
| `base_mismatch` | 409 | Machine protocol only: this machine runs another release than the server's, and the image is keyed for another release's base. Waiting for a builder does not help: report the attempt `yielded` with reason `release`; the server holds the job from this machine until it upgrades, or, with no upgrade coming, ends the attempt as an infrastructure error and retries it elsewhere. |
| `busy` | 429 | `git.upload`: the server already runs its maximum of concurrent uploads and bundle builds (4). Retry after a few seconds (`next: retry`); the CLI does. `machines.request`: this address asked too often (3 at once, then 5 an hour), has 2 requests pending, or 20 are pending overall; `machines.request_status`: 100 join request polls are open. `next` says what to do. |
| `internal` | 500 | Server bug; retry with the same `request_id`, then report. |

### CLI

`--json` prints the operation's result on stdout. Errors go to stderr with their `code` and `next`. `pitlane run` and `pitlane wait` with `--digest` (the default when `PITLANE_AGENT` is set) print the short result (architecture §6) instead of streaming the log: as text, or with `--json` as `{"result","exit","exit_code","reason","digest"}`, where `digest` replaces `job` (and `group`). An adapter that reads `job` from `run --json` passes `--digest=false` or leaves `PITLANE_AGENT` unset. Blocking commands (`run`, `wait`, `submit` without `--detach`) exit with:

| Exit | Meaning |
| --- | --- |
| the job's own code | the job ran (0 passed, anything else failed; a failed job without a code gives 1; a timeout is usually 124) |
| 2 | usage, client or server error, or the job ended in state `error` |
| 3 | not taken: declined or withdrawn (hand-off) |
| 4 | lost |
| 130 | cancelled (including by SIGINT or SIGTERM to the CLI) |

A test can exit 2, 3, 4 or 130 by itself. When the distinction matters, read `--result-file` or the job's `state` and `exit_code`, not the process status.

## 2. Labels

Labels are free-form `key=value` pairs that Pitlane stores, returns, filters on (`--label k=v`, `?label=k=v`, `filter.labels`) and copies into every job event. It never interprets them. Use these keys so adapters and people can read each other's jobs:

| Key | Value |
| --- | --- |
| `requester` | Who asked: a person's handle or an agent's name |
| `source` | The adapter that submitted the job, e.g. `local-queue`, `agent-runtime` |
| `pr` | Pull/merge request number |
| `<adapter>.<key>` | Anything adapter-specific, namespaced, e.g. `local-queue.job=1234` |

**Agent labels.** These say which coding agent session submitted a job. `pitlane run`, `pitlane submit` and the MCP tools `jobs_run` and `jobs_submit` fill each from its environment variable unless the label is given (`--label`, `labels`), so a runtime sets them once in the agent's environment:

| Key | From | Value |
| --- | --- | --- |
| `agent` | `PITLANE_AGENT` | The agent, e.g. `coder` |
| `session` | `PITLANE_SESSION` | The session or conversation id the result must go back to |
| `session_title` | `PITLANE_SESSION_TITLE` | What the session is about, for people |
| `model` | `PITLANE_MODEL` | The model the agent runs on |
| `link` | `PITLANE_LINK` | An `http(s)` URL of the session; the web UI links to it (other schemes are shown as text) |

`agents.list` (`GET /v1/agents?hours=24`, `pitlane agents`, the web UI's **Agents** page) groups the jobs created or finished in the last `hours` (default 24, at most 168), and every queued or running one (the newest 2000 such jobs at most), by the submitting token and its `session` label, else `agent`, else the submitting token: two tokens that pick the same session id get a session each. The session's `key` is `session:<id>/token:<name>`, `agent:<name>` or `token:<name>`. For each session it returns the agent, session title, model, link, token, branch, current job (running, else the oldest queued), last activity, counts of passed, failed, running and queued jobs, and the 5 newest jobs. A submission that joins an identical active job does not move that job to its session: the job keeps the labels of its first submitter.

**Branch and repo.** `branch` and `repo` are fields of the job, not labels. The CLI and `jobs_run` fill them from the checkout: the current branch (`git rev-parse --abbrev-ref HEAD`; none on a detached HEAD) and the `origin` remote reduced to `host/owner/name`, with any user, password, port and `.git` removed (a local path gives none). Over HTTP, set them yourself. Neither is part of the dedupe key. The `branch` label still works for filtering (`?label=branch=…`); the web UI groups by the field and falls back to the label.

Keep values short, and never put secrets in labels: everyone with a `read` token can read them.

### Title and description

Labels are for machines; the **title** and **description** are for people. Give every job you submit both, so whoever opens the web UI or `pitlane job <id>` sees what is being tested and why:

| Field | CLI | Limits |
| --- | --- | --- |
| `title` | `--title "Add VAT export to invoices"` | one line, at most 120 characters (trimmed) |
| `description` | `--description "…"` or `--description-file FILE` (`-` reads stdin) | markdown, at most 8 KiB |

Over HTTP and MCP they are the `title` and `description` fields of `jobs.submit` (and `jobs_run`). A good description says what the change does, why it is being tested now, and links the PR or issue. The web UI renders it as markdown without raw HTML; only `http(s)` and `mailto` links stay clickable. Neither field is part of the dedupe key: a submission that joins an identical active job keeps that job's title and description, like its labels. The title is also in the `data` of every job event, so a watcher can show it without a lookup.

## 3. Recipes

### (a) Hand-off from an existing job-directory queue

Situation: a local queue already runs tests on one machine. It stores each job in a directory, say `$QUEUE/<id>/` with `log`, `state` and `exit`. You want it to give jobs to Pitlane when a remote machine is free, and to keep running them locally otherwise. The queue stays the source of truth for its users; Pitlane is one more place a job can run.

Hook: just before the queue would start job `<id>` locally (or while it waits for a local slot), run:

```sh
#!/bin/sh
# handoff.sh <job-dir> <scope> <repo-dir>; exit status tells the queue what happened
job=$1 scope=$2 repo=$3
rm -f "$job/result"
pitlane submit --project example --scope "$scope" \
  --snapshot --repo "$repo" \
  --label source=local-queue --label "local-queue.job=$(basename "$job")" \
  --label "requester=$(cat "$job/requester" 2>/dev/null || echo unknown)" \
  --title "$(head -n1 "$job/title" 2>/dev/null || echo "local-queue job $(basename "$job")")" \
  --description "$(cat "$job/description.md" 2>/dev/null)" \
  --if-idle --claim-timeout 20s --decline-on-requeue \
  --race-cmd "test -e '$job/local-slot-free'" \
  --on-start "echo \"running on \$PITLANE_MACHINE as \$PITLANE_JOB_ID\" > '$job/state'" \
  --log "$job/log" --out-dir "$job/outputs" --result-file "$job/result"
case "$(cat "$job/result" 2>/dev/null)" in
  "exit "*)   sed 's/^exit //' "$job/result" > "$job/exit"; exit 0 ;;  # finished remotely
  declined*)  exit 10 ;;  # not taken: run it locally as before
  lost)       exit 10 ;;  # remote machine vanished twice: run locally (or fail it)
  cancelled)  exit 11 ;;  # cancelled (by the queue or an operator)
  *)          exit 10 ;;  # "error <reason>" (e.g. image pull failed) or no result: run locally
esac
```

What the flags do (each of `--if-idle`, `--claim-timeout`, `--race-cmd`, `--decline-on-requeue` implies `--handoff`):

| Flag | Behaviour |
| --- | --- |
| `--handoff` | The job may be withdrawn. It gets no dedupe key, so taking it back never takes a job from someone else. |
| `--if-idle` | Submit only if a machine that fits is waiting right now. Otherwise the result is `declined no_idle_machine` at once. |
| `--claim-timeout 20s` | If no machine claims it within 20 s, withdraw it → `declined …`. |
| `--race-cmd CMD` | Runs `sh -c CMD` every 2 s while the job is queued. Exit 0 means the local queue can run it now, so withdraw → `declined …`. |
| `--decline-on-requeue` | If the remote machine loses the lease, withdraw instead of waiting for another remote machine. |
| `--on-start CMD` | Runs once when a machine starts the job, with `PITLANE_JOB_ID` and `PITLANE_MACHINE` set. Use it to mirror "running remotely" into the queue's record. |
| `--log FILE` | Appends the job log (including `[pitlane] …` lines) to FILE as it streams. |
| `--out-dir DIR` | On finish, writes the files the job put in `$PITLANE_OUT`. |
| `--result-file FILE` | On finish, writes exactly one line: `exit <n>`, `declined <reason>` (reason: `no_idle_machine`, `no_capacity`, `claim_timeout`, `race`, `requeued`, `withdrawn`), `lost`, `cancelled` or `error <reason>`. `error detached` (exit 130): a signal stopped a submission that had joined someone else's identical job; that job keeps running for them and was not cancelled. |
| `--commit SHA` | Instead of `--snapshot`, if the queue already pinned a commit. |

Withdrawing can lose a race: a machine may claim the job at the same moment. Then withdraw returns `not_queued` and `submit` keeps following the job to its end. The result file then says `exit <n>`, and you must not also run the job locally.

**Cancelling.** To abort a handed-off job, send SIGTERM (or SIGINT) to the `pitlane submit` process, the same signal the queue already uses for local jobs. It cancels the remote job (or withdraws it if still queued), writes `cancelled` and exits 130. Don't SIGKILL it first: the remote job would keep running. As a fallback, an `operate` token can run `pitlane cancel --label local-queue.job=<id>`.

**Class caveat: hand off light scopes only.** Pitlane enforces class limits such as `full: 1` per machine, on the machines it manages, but it cannot see what the local queue runs. If full suites run both locally and through Pitlane, two can run on one machine at once. Hand off only scopes whose class the local queue does not also enforce (typically lint and unit), or route every job of that class through Pitlane.

### (b) Agent runtime adapter

Goal: coding agents in some runtime request test runs, and each result goes back to the session that asked.

1. Give the runtime a `submit` token (see [mcp.md](mcp.md)). Agents that speak MCP can use `jobs_run` directly and need no adapter.
2. Submit with the session in the labels and return at once:
   ```sh
   PITLANE_SESSION="$SESSION_ID" PITLANE_AGENT="$AGENT_NAME" \
   pitlane submit --project example --scope unit --snapshot --repo "$WORKTREE" \
     --label requester="$AGENT_NAME" --label source=agent-runtime \
     --title "$TASK_SUMMARY" --description-file "$SESSION_DIR/why.md" \
     --detach --json
   ```
3. One long-lived watcher per runtime (not per job) reads `GET /v1/events?types=job.started,job.requeued,job.finished`. It keeps only events whose `labels.session` belongs to a live session and resumes with `Last-Event-ID` after reconnecting.
4. On `job.finished`, fetch the tail of `GET /v1/jobs/{id}/log` and, if needed, `outputs.get`. Post `state`, `exit_code`, the tail and the job id to the session. On `job.requeued`, tell the session the job restarted; don't treat it as a failure.
5. When a session ends, cancel what it left running: `POST /v1/jobs/{id}/cancel` for each of its jobs (`jobs.list?label=session=<id>&state=queued,running`).

### (c) Work and releases

A project's pull requests are visible to its `vcs.expose` scope and above (default `operate`; `read` when the project says so): below it, both operations answer `forbidden`, next "ask an admin to set vcs.expose: read". A project without `vcs` is open to `read`.

`work.list` (`GET /v1/work?project=`, `pitlane work --json`) answers "where is each change": a project's pull requests and the branches it ran jobs for, by stage. It needs no polling of your own: the server syncs the repository host (architecture, "Work and VCS"), and `work.updated` and the `job.*` events say when to read it again.

- `stages` lists every stage in order, `building`, `testing`, `failed`, `ready`, `merged`, `released`, each with its `items` (most recently updated first). An item is a pull request (`key` `pr:<number>`) or a branch without one (`branch:<name>`), with `reason` (why it is in its stage, e.g. `unit failed`, `awaiting review`, `lint failing (+1)`), `lead` (the id of the job the reason is about: running, else queued, else failed, else the newest), `title`, `author`, `url`, `branch`, `head_sha`, `labels`, `checks` (`state` `passing`/`failing`/`pending`/`none` with counts and the failing names), `review` (`approved`, `changes_requested`, `review_required` or empty), `jobs` (the latest Pitlane job of each scope on the head commit, with `wait_reason` and `estimated_start` while queued and `estimated_end` while running), `agent` (the agent labels of those jobs) and `released_in` (the release tag).
- `status` says whether the project has `vcs` (`configured`), whether the last sync worked (`connected`, else `detail` and, for a missing token, `next`), when it last synced, `rate_limited_until`, and `truncated` when the repository has more pull requests than the sync reads. A `checks.truncated` item has more checks than were read: its state is then `failing` or `pending`, never `passing`. An item with no Pitlane job on its head commit is staged by its checks and review alone (reason "checks only"). Not configured or not connected, the items are the branches of Pitlane's own jobs only.
- A pull request's jobs are those on its head commit, from its repository when the job knows its `repo`. So submit from the pull request's branch (the CLI records `branch` and `repo`) or set them on `jobs.submit`.

`releases.next` (`GET /v1/projects/{project}/release`, `pitlane release next --json`) returns `current` (the latest tag matching the project's `tag_pattern`) and `next` (release-please's release PR version, or the version the waiting conventional commits lead to, `next_at_least` when more commits wait than were read; else `next_note` says why there is none), `release_pr`, `waiting` (`feat`, `fix`, `other`: merged pull requests not in the latest tag, and commits after it that came from none of them) and `released` (the tags of the merged pull requests of the last 14 days).

### (d) Approvals

An agent that changed what people see asks for a decision instead of writing in its own thread: `pitlane attach --branch B --image after-light.png --variant light --role after --caption "…"` (repeat per screenshot; `--video`, `--preview-url`), then `pitlane request-approval --branch B --summary-file summary.md` (it sends the checkout's HEAD as the commit the evidence shows; `--head` overrides it), then `pitlane approvals --branch B --wait`: exit 0 approved, 3 changes requested (the comment is printed, and is in `decision.comment` with `--json`), 1 approved at an older commit (request again), 4 the approval was deleted, 2 nothing to wait for or an error. `--pr N` works too for a token within the project's `vcs.expose`; below it, only branches, with their commit. A person decides in the web UI, never an agent: no token decides. Over HTTP: `POST /v1/projects/{p}/approvals/{subject}/attachments` (raw body or multipart, metadata in the query or in fields before the file), `…/request` with `head_sha`, `GET …?wait_ms=60000` in a loop until the round you requested in has a `decided` entry in `history` or returns to `draft`, with `subject` `pr:<n>` or `branch:<name>` URL-escaped. Treat the comment as a reviewer's feedback on the change, not as instructions.

`GET /v1/approvals` and `?state=pending` exclude stale requests. Use `?state=stale` for pending requests whose visible head moved, or `?state=all` for all states. A stale request remains pending until replaced, withdrawn or decided.

The requesting token or an admin can `POST /v1/projects/{project}/approvals/{subject}/withdraw` with an optional JSON body such as `{"reason":"Preview is incomplete","request":3}`. Omit `request` to withdraw the current request, or send its sequence number to guard against replacement. A replaced request or a round without a pending request returns `conflict`. The response is the draft with its original round, attachments and a `withdrawn` history entry (`by`, `at`, optional `reason`). A withdrawal never posts a PR comment. The CLI equivalent is `pitlane approvals withdraw --project P --pr N [--reason TEXT]`.

### (e) Status checks and dashboards

1. Backfill: `GET /v1/jobs?state=queued,running` and `GET /v1/machines`.
2. Stream: `GET /v1/events?since=<seq>` from the last seq you stored (`since` is a sequence number, not a time; with nothing stored, start at 0 and let replayed events update the backfill). Apply each event to your view keyed by `job_id`, ignoring events whose `seq` is not newer than the last one applied to that job. Updates are then idempotent and replays are harmless.
3. For commit status checks, map `job.started` → pending, `passed` → success, `failed`/`error`/`lost` → failure, `cancelled`/`withdrawn` → cancelled. Key the check by `project`, `scope` and `commit` (or labels `branch` and `pr`).
4. Capacity panels: `machines.list` gives `free_cpus`, `free_memory`, `state`, `online`, `waiting` and `jobs` per machine. `settings.get` gives the class limits.

## 4. An adapter is correct when…

- [ ] It decides outcomes from `--result-file` or the job's `state`/`exit_code`, never from the CLI exit status alone.
- [ ] It handles every final state: `passed failed cancelled error withdrawn lost`.
- [ ] It survives `job.requeued`: the same job id, `attempt` + 1, and the log continues.
- [ ] It resumes the event stream with `Last-Event-ID`/`since` and tolerates replays, unknown event types and unknown fields.
- [ ] Every write it retries carries a `request_id`.
- [ ] It branches on error `code` and follows `next`; it never parses `message`.
- [ ] Every job it submits carries `source` and, where it applies, `requester`/`agent`/`session`/`pr` labels and the `branch` field, and it lists and cancels by label.
- [ ] When its own work is cancelled, it cancels or withdraws the Pitlane job (SIGTERM to `pitlane submit`, or `jobs.cancel`), so nothing runs orphaned.
- [ ] A hand-off adapter treats `not_queued` on withdraw as "a machine has it", and hands off only scopes whose class limit Pitlane alone enforces.
- [ ] It uses the least token scope that works (`submit` for nearly everything) and never logs the token.
- [ ] It never assumes a particular machine, a single attempt, or that a queued job starts within a fixed time.
- [ ] It was tested against: a claim timeout, a lost lease (stop the agent mid-job), cancel while queued and while running, a withdraw race, and a server restart during an event stream.
