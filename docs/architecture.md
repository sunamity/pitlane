# Pitlane architecture

Status: **proposal, for approval**. Nothing here is built yet; the code on `feat/mvp` is a draft that will be reworked to match.

Pitlane is a self-hosted control plane for test runs. It knows **jobs** (a commit, a command, a cost), **machines** (capacity, labels) and **results** (log, exit code, returned files). It knows no languages or frameworks: each project brings its own container image. It is **MCP/CLI first**: every operation, setup included, can be done by an agent through MCP tools or the JSON CLI. Integrations with other tools are **adapters** that users (or their agents) write against the published contract; they never live in this repository.

## 1. Components

```
 your adapters (your repos; written by your agents)       pitlane CLI / pitlane mcp (agents, people)
        │                                                          │
        └──────────── HTTP API (OpenAPI) · events (SSE, webhooks) ─┘   scoped tokens
                                    │
 ┌──────────────────────────── pitlane serve (one per team, tailnet only) ───────────────────────────┐
 │ API · scheduler · store (SQLite) · code shipper (git bundles) · logs & outputs · lease reaper · audit │
 └──────────────────────────────────────────────────────────────────────────────────────────────────────┘
                                    ▲  pull: "the oldest job that fits my free capacity"
                                    │  heartbeat + log, report         ▼ job spec + git bundle
 ┌──────── pitlane agent (machine A) ────────┐   ┌──────── pitlane agent (machine B) ────────┐
 │ budget: 6 cpu / 16 GiB · labels: mac,arm64 │   │ budget: 8 cpu / 40 GiB · labels: linux    │
 │ job container ▸ project image, limits      │   │ job container ▸ …                         │
 │ service containers ▸ e.g. redis            │   │                                           │
 │ cache volumes per project                  │   │                                           │
 └────────────────────────────────────────────┘   └───────────────────────────────────────────┘
```

- **`pitlane serve`**: the only stateful part. It listens only on its tailnet address and on loopback, never on a public interface. Bound to a tailnet address, it also listens on `127.0.0.1` at the same port, where the CLI on the server host finds it: with no other server configured, the CLI reads `serve.yaml` for the port and for `admin.token` in `data_dir`. Invites carry `public_url`, or else the tailnet address the server listens on.
- **`pitlane agent`**: one per machine, running natively on the host (launchd on macOS, systemd on Linux). It drives the local container runtime (OrbStack, Docker Desktop, Docker Engine or Podman) through its socket. The agent itself has no language toolchain.
- **`pitlane` CLI** and **`pitlane mcp`**: thin clients of the same API, built into the same binary.

## 2. Jobs

A job is: project, scope, commit, labels, priority and optional keys. Everything else (image, or the build that makes it and its keys, setup, command, env, cost, services, timeout) is resolved from the project's config **when the job is submitted**, and frozen into the job. A later config change never alters a queued job.

| Field | Purpose |
| --- | --- |
| `labels` | Free-form key/values from the submitter (`requester`, `pr`, `thread`, …). Filter, cancel and prioritize by label. Pitlane never interprets them. The standard agent labels `agent`, `session`, `session_title`, `model` and `link` say which coding agent session asked; the CLI and MCP tools fill them from `PITLANE_*` environment variables, and `agents.list` groups by them. |
| `branch`, `repo` | Where the commit comes from: the checkout's branch and `origin` remote (`host/owner/name`, no credentials), filled by the CLI. Shown to people; not in the dedupe key. |
| `dedupe_key` | Default `project/scope/commit`, plus a hash of the command for `allow_command` scopes and a hash of the submission's extra env (`--env`, `--env-file`) when given. A matching queued or running job is joined, not duplicated. Labels are metadata and never part of the key: two submissions that differ only in labels join, and the joined job keeps the first submitter's labels. A **hand-off** submission (one that may withdraw its job, §7) gets no dedupe key and is never joined, so withdrawing it never takes a job away from someone else. |
| `supersede_key` | e.g. `branch=foo`. A new job cancels older jobs with the same key whose commit is an ancestor of the new commit. |
| `run` | Groups jobs submitted together (lint + unit + integration); the run's status aggregates them. |
| `priority` | Integer; higher goes first; FIFO within a priority. `jobs.prioritize` moves a job to the front. |
| `cost` | `cpus`, `memory`, optional `class` (e.g. `full`). |
| `requires` | Machine labels the job needs (e.g. `arm64`, `linux`). |
| `preemptible` | From the scope or the submission: the job may be stopped and requeued for a higher-priority job (§3). |

States: `queued → running → passed | failed | cancelled | error`, plus `withdrawn` (taken back while queued, e.g. by a hand-off hook that runs it locally) and `lost` (the lease expired more than `max_attempts` times). Leases are **fenced**: every lease has an id, and calls with an old lease get `409`, so a machine that comes back from a network partition cannot overwrite a newer attempt. A missed heartbeat (default TTL 30 s) requeues the job on another machine. The machine enforces the same TTL from its side: once it has had no successful heartbeat for a full TTL (measured on its monotonic clock from when the last successful one was sent, so never later than the server's expiry), or its token is rejected (`machines.remove`), it kills the job's containers and does not report. So a machine cut off by a network partition stops the job about when the server hands it to another machine, instead of running it twice until it ends.

**Getting the code to the server.** The server keeps one bare git mirror per project. A client that submits a commit (`pitlane run`, `pitlane submit`, an adapter) first asks the server which recent commits it has (`git.negotiate`). It then uploads a git bundle of only the missing commits (`git.upload`). The server runs at most 4 uploads and bundle builds at once: another upload gets `busy` (retry shortly; the CLI does), while a machine's bundle download waits for its turn. This works from any machine with a token, including for snapshot commits of a dirty work tree that exist nowhere else. A job is accepted only once its commit is in the server's mirror. Finished jobs are deleted after the `retention` setting (default 30 days), and with them the mirror commits no stored job uses and nobody has uploaded or negotiated within that time.

## 3. Load balancing

Nothing assigns jobs to machines; **machines pull**. An agent asks for work (a long poll, so it gets a job within milliseconds) while the scheduling costs of the jobs it runs leave room; the server decides. Each decision reads a snapshot (machines with their running jobs, the queue, the settings, the machines waiting right now, recent usage per requester) and a pure function (`internal/sched`) decides from it alone. The same function picks a job for the polling machine, explains why each queued job waits, predicts when it starts, chooses preemption victims, and says when its answer may change by itself. A discrete-event simulator in its tests runs synthetic workloads through it.

**Fit.** A job fits a machine when:

1. its **scheduling cost** fits the machine's free capacity. CPU may be overcommitted up to `cpu_overcommit` × the budget (default 1.25); memory never is. Each running job **holds** the larger of its scheduled memory and the memory it was last measured to use, and free memory is the budget minus what the running jobs hold;
2. the machine has its `requires` labels;
3. its **class limit** is open (e.g. `full: 1`: at most one full suite at a time anywhere, whichever machine runs it).

A job's declared cost is its scope's `cost` **plus the cost of each of its services** (default 0.5 cpus / 512 MiB per service), frozen at submit.

**Memory limits.** Admission counts what the jobs are scheduled at, so several jobs scheduled below their declared memory must not all burst to it at once between two heartbeats. When a job is scheduled below its declared memory, each of its containers gets:

- its share of the scheduling cost (the container's declared memory × scheduled / declared total) as a soft limit (Docker `MemoryReservation`, cgroup v2 `memory.low`): under memory pressure the kernel reclaims first from containers above it;
- the job's scheduling memory × `memory_limit_factor` (default 1.5) as its hard limit, never above the container's declared memory. It is the job's whole scheduling memory rather than the container's share, so a small service is not killed while the job as a whole stays near its estimate. `memory_limit_factor: 0` keeps the declared memory as the hard limit, as before.

A container killed for memory below its declared limit (Docker's `OOMKilled`) ends the attempt with the outcome `oom`: the job log says `[pitlane] out of memory at 96MiB; retrying with 256MiB`, and the server requeues the job with its scheduling cost raised to its declared memory for every later attempt, emits `job.requeued` with reason `oom`, and does not count the attempt against `max_attempts`. Killed again at its declared memory, the job fails (exit 137, reason `out of memory`), like any job killed at its declared limit. A job scheduled at its declared cost (no history yet, or one that needs it) keeps its declared limits. For a hard cap on all jobs of a machine together, the agent's `cgroup_parent` puts every container it creates under one cgroup whose memory limit is the machine's budget (operations.md §5); on macOS the OrbStack or Docker Desktop VM's memory is that cap.

**Measured costs.** While a job runs, the agent samples the job container and its service containers every 2 s (`/containers/{id}/stats`): peak memory (the highest summed working set, since cgroup v2 keeps no maximum), average and p95 CPU in cores, and wall time. It reports them with the result, and every heartbeat carries the memory the job uses right now, so a job that ends releases what it held at once. The server keeps a **profile** per project scope (and per command hash for `allow_command` submissions) from the last `profile_window` measured runs that passed or failed (default 20; a run needs 3 samples to count):

- estimated memory = p90 of the peaks × `memory_headroom` (default 1.2), of passed and failed runs alike (a run that failed, or was killed for memory at its declared limit, needed what it used);
- estimated CPU = p75 of the average CPU of the passed runs;
- estimated duration = p75 of the time from lease to result of the passed runs (image pull, checkout and services included, as the scheduler predicts from the lease), and p90 where a conservative guess is needed. A failure that stops early says nothing about how long a passing run takes.

From 3 passed runs on, the scheduling cost is the smaller of the declared cost and the estimate, per dimension, but at least 0.25 CPU and 128 MiB; with fewer it is the declared cost. It is frozen on the job when a machine leases it. `profiles.list` (`pitlane profiles`) shows the estimates against the declared costs, and `doctor` warns when a scope declares more than twice what it measures ("lower cost in project config").

**Order.** Jobs are served by priority (higher first). Within a priority, **starving** jobs (queued `starve_after` or longer, default 10 min) come first, oldest first: fair share, packing and backfill never pass them. The rest are ordered by **fair share**: each requester (the job label `requester`, else the submitting token's name) is charged the CPU-seconds of its attempts when they end (scheduling cost × run time), decayed with a half-life of `fair_halflife` (default 1 h), and its running jobs for their predicted duration from the moment they start. Repeatedly the oldest job of the least-charged requester goes next, so one requester's burst is interleaved with everyone else's instead of served whole.

**Backfill.** The **head job** is the first job in serving order whose class limit is open, that some online machine could fit once idle, but that fits no machine right now. Its **shadow time** is the earliest time a machine is predicted to have room for it as its running jobs end and release what they hold. A running job is predicted to end at its lease time plus its estimated duration; past that, at p90; past p90, shortly (a quarter of its estimate, at least 30 s, rolling forward, never past its timeout). A job without an estimate is predicted to end by its timeout, so there is nearly always a shadow time. That machine takes jobs queued behind the head only if they are predicted to end by the shadow time (their p90, else their timeout), or fit in the room the head leaves there at that time. Every other machine backfills freely, and jobs ahead of the head are unaffected. Backfilled jobs are admitted by their p90, so about 1 in 10 may run past it and start the head job later than its shadow time: the standard trade-off of EASY backfill, which bounds the head's wait by predictions, not a guarantee. Only when what the head waits on has neither an estimate nor a timeout does the **reservation** rule apply instead: once the head has waited `reserve_after`, the one machine closest to fitting it takes nothing queued behind it. A job no machine could ever fit, or one held by its class limit, reserves nothing. `backfill: off` keeps only the reservation rule.

**Packing.** Among the first `pack_window` jobs (default 8) of the highest priority that fit the polling machine, it takes the one with the best score; a starving job is taken in order instead:

- **fit**: the projection of the job's need on the machine's free CPU and memory, both normalised by its capacity. A job that uses what the running jobs leave (the dimension they do not dominate) scores high, and one that fills the machine scores 1;
- **age**: a bonus that grows with the time queued (up to 0.3), plus a small one for serving order (up to 0.2), so older jobs win ties. In the simulator, dropping the order term makes both the makespan and the mean wait worse, and dropping the age term shortens the makespan but lengthens the mean wait, so both stay;
- **warmth**: 0.15 if the machine ran the project within the last hour (its caches are warm).

A lower priority is never taken while a higher-priority job fits, except where the backfill shadow keeps that job off the machine for a head job of at least its priority. `pack_window: 1` is plain first fit.

**Machine choice.** In a pull model the polling machine is not always the best place for a job. A machine leaves a job to another one that ranks strictly higher for it, at most `hold_max` (default 15 s) after the job was queued:

- a machine that is the only one that could ever fit some other queued job, and would no longer fit it after this job, ranks below one that is not;
- then a machine that ran the project recently ranks above one that did not.

The other machine must either be waiting now and pick this very job itself, or (when the polling machine is the scarce one) be predicted to have room within the hold. Because the ranking is strict, two machines never defer to each other.

**Preemption.** A job is preemptible if its scope says `preemptible: true` or it was submitted with `preemptible: true` (`--preemptible`). A higher-priority job qualifies once it has waited `preempt_after` (default 2 min), its class limit is open, it fits no machine, and no machine is predicted to have room for it within `preempt_after` (its shadow time; no prediction counts as never). The server then picks preemptible running jobs of lower priority on one machine whose removal makes it fit: the fewest jobs, then the least progress lost (shortest run so far). It records one **stop request** on each victim. The victim's next heartbeat delivers it only if the waiting job is still queued and still fits nowhere; otherwise the request is withdrawn (with a log line). Once delivered it is final: the machine stops the job and reports `preempted`, and the server requeues it without counting the attempt against `max_attempts`, writes a log line and emits `job.preempted`. Until the room is used, that machine takes only the waiting job or jobs ahead of it; when it is making room for several waiting jobs, it keeps it for the first of them in serving order, and the others wait until that one starts. A machine that loses the lease of a job it was told to stop (the request was delivered) counts it as preempted; a request still pending when the lease is lost was never seen by the machine, and the attempt counts like any lost lease. A cancel replaces a pending preemption and wins over a delivered one.

**Explanations.** Queued jobs in `jobs.list`, `jobs.get` and `jobs.wait` carry `wait_reason` and, when the durations allow it, `estimated_start`. The reasons agree with what a machine would pick: `starting` only for the job some machine picks now, `behind #12` for a job that fits but that machine picks another first, and otherwise e.g. `waiting for build-2`, `held for #3` (naming the job the room is kept for), `full class at limit`, `behind fair share`, `needs 5 CPU` or `starts ~3m on build-1`. The prediction uses the scheduler's own accounting: the shadow time for the head job, and for the others, in serving order, the earliest time a machine has room as the running jobs and the jobs placed before them end, each placed job counted for its p90 (its timeout when unknown). Every job carries its `sched_cost` and its scope's learned `estimate` next to the declared cost. Plain reads of jobs (the reaper, withdraw, the store's own work) do not pay for this.

**Re-deciding.** A lease poll asks the scheduler again only when something it decides on changes: jobs, machines (budget, labels, version, state, coming back online), settings, learned costs, or a job's measured memory rising above what it held. Log bytes and heartbeats do not. It also asks again when a rule's threshold is crossed with nothing else changing (`NextChange`: a hold expires, a job crosses `starve_after`, `reserve_after` or `preempt_after`, a running job passes its p75, p90 or timeout), and when a machine that has stopped calling drops offline. Between changes the server keeps the scheduler's inputs per org in memory, and only the clock, the machines' last calls and the open lease polls are read anew; the preemption pass, which runs every second, does nothing until something changed or a threshold passed.

| Setting | Default | Off |
| --- | --- | --- |
| `profile_window` | 20 runs | `-1`: declared costs only |
| `memory_headroom` | 1.2 | (at least 1) |
| `memory_limit_factor` | 1.5 | `0`: declared memory as the hard limit |
| `cpu_overcommit` | 1.25 | `1` |
| `pack_window` | 8 | `1`: first fit |
| `hold_max` | `15s` | `0` |
| `fair_halflife` | `1h` | `0`: FIFO within a priority |
| `starve_after` | `10m` | `0`: no starving tier |
| `preempt_after` | `2m` | `0` |
| `backfill` | `on` | `off`: reservation rule only |
| `reserve_after` | `10m` | `0`: no reservation |

**Upgrading** a server from v0.1 turns all of these on with their defaults, and running jobs keep going (an in-flight cancel carries over; the database keeps v0.1's columns, so v0.1 can still open it). To keep the v0.1 behaviour, or to turn any one feature off, set its value from the last column, e.g. `pitlane settings set --cpu-overcommit 1 --pack-window 1 --profile-window -1 --memory-limit-factor 0 --hold-max 0 --fair-halflife 0 --starve-after 0 --preempt-after 0 --backfill off` for all of them. Every change applies to the next decision; jobs already leased keep their frozen scheduling cost.

**What the simulator shows.** Three machines (16, 8 and 4 CPUs), about 100 jobs in bursts from three requesters with padded declared costs, a few urgent and preemptible jobs; a 20 s setup per job, CPU contention and memory ramp-up modelled; mean of 5 seeds:

| Scheduler | Makespan | Mean wait | Longest wait | CPU used | Urgent jobs' mean wait |
| --- | --- | --- | --- | --- | --- |
| first fit, FIFO | 3h35m | 34m | 3h23m | 48% | 10m |
| first fit + `reserve_after` (v0.1) | 3h09m | 58m | 2h55m | 54% | 4m |
| first fit + learned costs | 2h33m | 28m | 2h23m | 67% | 3m |
| this scheduler, defaults | 2h24m | 23m | 2h00m | 72% | 2m |

Learned costs bring most of the gain; packing, backfill, fair share, holds and preemption add the rest, mostly for waits. No class limit, memory admission or priority rule was broken. In a stream of small jobs, a machine-sized job waits 2 min instead of the 3 h first fit gives it, also with `reserve_after: 0` and no history for the stream; two requesters bursting one after the other each get half the machines while both wait.

**Memory overrun.** Admission counts what the running jobs hold (each the larger of its scheduled and its last measured memory) plus the new job's scheduling cost against the budget. Between heartbeats each container of a job can still grow up to its hard limit (at most `memory_limit_factor` × the job's scheduling memory), so jobs scheduled by their estimates can together exceed the budget; a container that needs more is killed and its job runs again at its declared memory. Only `cgroup_parent` (or the VM's memory) caps the machine as a whole. The scheduler does not stop or requeue running work when the measured memory exceeds the budget.

So a bigger machine runs more jobs at once, a busy machine stops asking, and adding or closing a laptop adds or removes capacity with no reconfiguration. A machine can be **drained** (`machines.drain`: finish current jobs, take no new ones) or **paused**. Battery, power and thermal signals come later as an agent-side policy: below a threshold the agent reports zero free capacity.

## 4. Execution: a fresh container per job

For each job the agent:

1. fetches the commit from `pitlane serve` as a **git bundle**, excluding the commits the machine already has. Machines need no repository credentials and no git on the host. The machine's mirror of the project (a `pitlane-git-<hash>` volume, the hash of org and project) and the job's workspace (`pitlane-ws-<job>` volume) are **container volumes**, filled by a short-lived helper container from `pitlane-base`. The code never sits on the host filesystem, so macOS and Linux share one code path, with no case-insensitive or slow bind-mounted checkouts.
2. starts the project's **service containers** if the scope declares any (e.g. `redis`), on a private network for this job, like CI services, each reachable by its name. Each is limited to its own `cost` (default 0.5 cpus / 512 MiB). Then it waits until every service that declares a **readiness check** (`ready`) passes it, so the job never races a database that is still starting:
   - `ready: {tcp: 6379}`: a TCP connect to the service's name on that port succeeds. It is probed from a short-lived helper container over the job network, so it tests the name the job uses;
   - `ready: {http: "http://localhost:80/health"}`: a GET answers 2xx. It runs from a helper container in the service's own network namespace, so `localhost` is the service. Redirects are not followed: a `302` is a failed check, so point it at a URL that answers 2xx itself;
   - `ready: {command: ["redis-cli", "ping"]}`: the command, run in the service container (`docker exec`), exits 0. It must exit by itself: an exec cannot be killed, so one that has not returned after its attempt (at most 10 s) counts as failed, and the next check of that service starts only once it has returned.

   It checks every `interval` (default 1s, at least 100ms) until `timeout` (default 60s, counted from the service's start; at most the job's `timeout`, and frozen within it) and logs `[pitlane] service redis ready in 1.2s`. A service that runs out of time ends the job in state `error`, the reason naming the last check's result: `service redis not ready after 60s (last check: exit 1)`, `(last check: HTTP 503)`, `(last check: connect to redis:6379: Connection refused)` or `(last check: did not finish within 10s)`. One that exits first ends the wait at once: `service redis exited before it was ready (exit 1)`. Each such service's reason and last 50 log lines (at most 64 KiB, long lines cut) go into the job log; the job container never starts. `error` is final, not retried, except for a service the kernel killed for memory below its declared limit (§3): like a job container killed there, the job runs again at its declared memory. Killed at its declared limit, the reason is `service redis out of memory`. Services without `ready` are not waited for. Meanwhile the job's `phase` (in `jobs.get`, with a `job.phase` event on each change) is `services`: `setup` before, `running` once the command runs;
3. starts a **fresh job container** from the project image (pulled, or built from the repository: Images below) with `--cpus` from the job's cost and the memory limits of §3 (`--memory`: the declared memory, or its share of the scheduling cost × `memory_limit_factor`). It mounts the workspace volume at `/workspace` and the job's cache volumes (the project's and the scope's). The container runs the setup steps and then the command with `sh`, under the container runtime's own init (`--init`), which reaps processes and forwards signals. The command runs as a child of a small wrapper script, with stdin from `/dev/null`; a stop signal reaches that child (a command that starts its own background processes should forward signals itself). After a failure the wrapper reads the cgroup's OOM-kill counter, so an out-of-memory kill is recognised even when the runtime's own flag is lost. The image needs nothing except a POSIX shell.
4. streams the log to the server, which doubles as the heartbeat (with the job's `phase` and the memory it uses), and stops everything on cancellation, preemption or timeout. Meanwhile it samples the containers' CPU and memory every 2 s (§3). The agent holds at most 8 MiB of log the server has not accepted yet; beyond that it drops the oldest unsent bytes and puts one `[pitlane] dropped N bytes of log` line in their place;
5. collects the files the job wrote to `$PITLANE_OUT` (size-capped), reports the exit code and the measured usage, and removes the containers, the network and the workspace volume.

Every container, network and volume the agent creates carries the labels `dev.pitlane.agent` (the machine name), `dev.pitlane.install` (a random id generated at join and kept in the agent config as `install_id`) and, for per-job objects, `dev.pitlane.job`. When the agent starts, it removes any left over from jobs it no longer holds, selecting by name **and** install id: resources from before install ids existed (no `dev.pitlane.install` label) are never touched and can be removed by hand. A machine whose lease was taken away (`409`), whose token is rejected, or that has gone a full lease TTL without a successful heartbeat kills the job's containers at once.

**Container hardening.** Job, service and helper containers all get a process limit (`pids_limit`, default 4096, in the agent config), `no-new-privileges`, and only these capabilities (all others dropped): `CHOWN`, `DAC_OVERRIDE`, `FOWNER` (a root process may own, read and write files it did not create: package installs, fixtures, the helper's chown of the workspace), `SETUID`, `SETGID` (images that drop to another user: gosu, su-exec, database entrypoints), `KILL` (signal another user's processes) and `NET_BIND_SERVICE` (ports below 1024). So a job cannot `mount`, create device nodes or open raw sockets, and `sudo` inside a job does not gain privileges. Containers with a memory limit get no swap (`MemorySwap` = `Memory`), so a job over its limit is killed and retried rather than paging on a host that has swap.

**Images.** `pitlane-base` is a minimal Debian with git, a shell, CA certificates and the linux `pitlane` binary (the helper); its `bash`, `curl` and `timeout` run the readiness probes, so a custom `helper_image` needs them too (the agent checks once and logs a warning when one is missing). Readiness helpers run with fixed small limits (0.25 cpus, 64 MiB), outside the job's cost. A project image is any image with a POSIX shell: pulled (`image:`, e.g. `node:22`), or built by the machines from the repository (`build:`, below). Images are cached per machine.

### Images built from the repository

A project, a scope or a service may declare `build: {context, dockerfile, args}` instead of `image` (the scope's replaces the project's; exactly one of the two applies to every scope). Paths are relative to the repository, without `..`; `dockerfile` defaults to `<context>/Dockerfile` and may lie outside the context. Build `args` are not secret: they are part of the project, which every caller with read scope sees, and of the image's history. No registry is involved anywhere, and no machine holds a registry token. An `image:` may not name what only Pitlane makes: `pitlane.local/…` (built images) or `pitlane-base` (the base image machines load from their server).

- **Keys.** At submit, the server looks up in its mirror the git **tree** of the context at the job's commit (and the Dockerfile's blob when it lies outside the context) and freezes an `image_build` into the job spec with one **key per platform** (`linux/amd64`, `linux/arm64`): 32 hex digits of a sha256 over a format version, the org, the project, the Dockerfile's path in the context, the tree, that blob, the sorted args, the platform and that platform's **base image** (the sha256 of the release's `pitlane-base-<platform>.tar` the server serves, or the server's version without one). A change elsewhere in the repository keeps the key; a change in the context, the Dockerfile or the args, or a new Pitlane release, makes a new one. The image's tag is `pitlane.local/<org>/<project>:<key>`, a local name only: nothing is pulled from or pushed to `pitlane.local`. A context or Dockerfile missing at the commit fails the submit.
- **Single-flight build.** A machine whose runtime lacks the tag for its platform asks the server for it (`GET /v1/images/{key}/{platform}`). Not there: it asks for the **build lease** (`POST …/lease`). The server grants one lease per key and platform, tied to the builder's job lease: it lasts while that job runs there under that lease, so it ends with the job, a requeue or missed heartbeats, with no clock of its own. Every other machine gets `image_building` naming the builder and long-polls `GET …?wait_ms` until the image is uploaded or the lease ends (each a store change that wakes it), then tries again. Two jobs of a project on one machine never build twice: the second finds the image local.
- **Who builds.** Only a machine whose base is the one the key was computed for: the lease request carries the machine's `helper_image`, its image ID and its version, and the server refuses (`build_refused`) a machine that is not on the default base of its release (`pitlane-base:<version>`), whose base image ID is not that of the release's base image tar the server serves, or, when the server serves none, whose version is not the server's. Such a machine (another release, its own `helper_image`) would build an image its key does not describe; it loads what others build. The setting `build_labels` further limits builders to machines with every listed label (empty: any). And a Linux machine builds only when its builds are bounded (below). A machine that may not build waits for another machine's build, and fails the job after 10 minutes in which none was building.
- **The build.** After the checkout, the builder streams the context from the job's workspace (a created, never started helper container mounting the workspace volume, read with `GET /containers/{id}/archive`, re-rooted at the context, without `.git`, plus the Dockerfile when it lies outside) into the Engine API's classic builder (`POST /build`: no `RUN --mount`, heredocs or `# syntax=`), for the runtime's platform, with labels `dev.pitlane.*`, the job's CPU and memory limits and `cgroup_parent`. Every build gets the build arg `PITLANE_BASE` = the machine's base image, and `BASE` the same unless the project sets it; the base is also tagged `pitlane-base:latest`. Base images present locally are used as they are (`pull=false`), so `ARG PITLANE_BASE` / `FROM ${PITLANE_BASE}` (recommended), `FROM pitlane-base` and `FROM ${BASE}` with a registry default all build on the machine's own base; `FROM node:22` pulls that public image as usual. The output goes into the job log as `[pitlane] build:` lines. A build has its own `build_timeout` (setting, default `30m`) and does not count against the job's timeout. It fails the job with state `error` and reason `image build failed: <docker's message>`, and releases the lease at once.
- **Bounded builds.** Build containers are the runtime's classic-builder containers, and `POST /build` takes only resource parameters. They get what it allows: the job's CPU quota and memory limit (with no swap), `cgroup_parent`, and removal of every intermediate container (`rm`, `forcerm`, also after a failed step). They do **not** get the job containers' hardening, which the API cannot ask for: Docker's default capability set (so also `MKNOD`, `NET_RAW`, `SETFCAP`, `SETPCAP`, `FSETID`, `SYS_CHROOT`, `AUDIT_WRITE`), no `no-new-privileges`, no pids limit, the default bridge network, and no `dev.pitlane.*` labels (the startup sweep never sees them). So on a Linux host the agent builds only under `cgroup_parent`, a slice whose `TasksMax=` and `MemoryMax=` cap every process its containers and builds start, or with `allow_unbounded_builds: true` in its config, which it logs loudly at start. On macOS and Windows the runtime runs in a VM whose CPU and memory are the cap: builds are allowed, with a warning once. `doctor` on a machine says which case applies and reads the slice's `pids.max`.
- **Distribution.** The builder uploads `docker save` of the image (`PUT /v1/images/{key}/{platform}`, streamed). The server stores it under a name of its own (`images/<org>/<project>/<key>/<platform>-<sha>-<random>.tar`, recorded with the image in the transaction that accepts it, with a `.json` of its size, sha256, image IDs, builder and time next to it), emits `image.built`, and serves it to every machine that lacks it (`image.loaded`). A failed upload (e.g. over `image_max`) does not fail the job: it runs on the image it built. The server has no copy, though, so the next job that needs the image, on this machine or another, does not trust the local copy and builds it again; keep images within `image_max`. The job records where its image came from (`built`, `loaded`, `local`); the job page shows it.
- **Retention.** Images used (submitted, built or loaded) within `image_retention` (default `14d`) stay, and so do each project's newest `image_keep` keys per platform (default 3); the hourly retention pass deletes the rest. Past `images_total_max` (default `50GiB`) of stored images, the least recently used go first, after every upload and hourly. Neither ever removes an image a queued or running job needs. `images.list` (read) lists them per key and platform as built, building (on which machine) or missing; `images.delete` (admin) forgets one, which the next job builds again. `doctor` reports their disk use and each project's last build. Each machine removes its own `pitlane.local/` tags unused for `volume_retention`.
- **Trust model.**
  - *What the server trusts:* a machine token, for the images of the jobs leased to that machine only (the key must be one of its leased job's builds, on that platform). The first upload of the build lease holder becomes the image: the server checks it is a docker-save tar of exactly that one image tagged exactly the image's tag (clean relative names, each once, none below a symlink, symlinks that stay inside the tar; `manifest.json` RepoTags, the OCI index's names and the legacy `repositories` file all name only that tag), at most `image_max` (also extracted), and records its sha256 and **image IDs** (the config digest, which is the image ID of Docker's image store, and the OCI manifest digests, the ID with the containerd store). The server never executes or unpacks anything from a tar: it reads its JSON names only. It does not check what the image contains.
  - *What the agents check:* every download, streamed to a file, against the server's sha256; the tar with the same checks as the server before `docker load`; that it holds one of the IDs the server recorded; that the load reports exactly `[tag]`; and that the runtime then holds one of those IDs under the tag. A local copy is used only while the server has the image built and the copy's ID is one of its IDs: after a delete on the server, or when the copy is another image, the machine removes the tag and loads or builds again. A broken or corrupt download is tried 3 times. The base image: only from the server's `/dl/`, checked against the release key's signature on `SHA256SUMS`.
  - *What an attacker with a machine token can do:* while one of its jobs holds a build lease (it may lease only images its own leased jobs need, and only when it is on the key's base and matches `build_labels`), upload any image under that tag, which other machines then run as that project's image, with the project's privileges: the same power the project's own code already has on that machine, now extended to machines that load the image. It cannot move any other tag (the tar checks), cannot replace a stored image (the first upload wins until an admin deletes it), and cannot reach images other machines' jobs need. Delete a suspect image with `images.delete` (the next job builds it again; every machine drops its copy at its next use) and remove the machine. `build_labels` limits builders to trusted machines.
- **The base image.** The release ships `pitlane-base` as a `docker save` tar per platform (`pitlane-base-linux-{amd64,arm64}.tar`, tagged `pitlane-base:<version>`), covered by `SHA256SUMS` and its signature. `pitlane release fetch` puts them into the server's downloads dir, and `/dl/` serves them. The agent's default `helper_image` is `pitlane-base:<its version>`: when its runtime lacks it, the agent downloads the tar from its server, checks the signature of the server's `SHA256SUMS` with the release key built into it and the tar's sha256 against it, and only then loads it. A tar of another release carries another tag, so the load does not provide `pitlane-base:<its version>` and the job fails, naming both releases: upgrade the older side. A development build (any version that is not a release) builds `pitlane-base:<version>` from a small embedded Dockerfile (the release image's packages) and its own binary, which must be a static linux binary of the runtime's architecture (`CGO_ENABLED=0`); otherwise, e.g. a macOS or cgo build, the agent fails the job saying how to get one. An explicit `helper_image` is pulled (and such a machine builds no project images). The release also pushes the multi-arch image to GHCR for anyone who wants it; nothing in Pitlane uses that copy.

**Caches.** Named volumes per project, declared in the config (package manager cache, build cache, …) and mounted at any clean absolute path, `/root/...` included, except `/`, the kernel's `/proc`, `/sys` and `/dev`, the agent's own mounts `/git`, `/in` and `/pitlane` and anything under them, and `/workspace` itself (a cache inside the checkout, such as `/workspace/node_modules`, is allowed and mounted over that directory). Two caches of one container may not share a path, also after the scope's caches are merged into the project's. The project declares caches for every scope; a scope adds its own (same name: the scope's entry wins), and a service may mount caches into its own container (`services.<name>.caches`). A cache name is one volume per project, whoever mounts it.

- A **shared** cache (`deps: /root/.cache/deps`) persists across jobs and is mounted read-write by every job of the project on the machine at the same time. It must only hold data that can be re-created: package and build caches, downloaded runtimes.
- A **per-job** cache (`db-data: {path: /var/lib/postgresql/data, per_job: true}`) is a fresh, empty volume for each job, shared only by the job and its services and removed with the job. It suits a service's data directory: two concurrent jobs' databases never share one. A name is per-job everywhere in a scope or nowhere.

A shared cache's volume is `pitlane-cache-<hash>`, the hash of org, project and cache name, labelled `dev.pitlane.project` and `dev.pitlane.cache.name`, so no two projects' names can collide. (Volumes named `pitlane-cache-<project>-<name>` and `pitlane-git-<project>` by earlier versions are no longer used; they age out through the pruning below.) The agent removes mirror and shared cache volumes no job has used for `volume_retention` (default 14 days), and only while it runs no job.

*Runtime cache.* Tools that download their own binaries or images on first use (a database runtime, a browser, a toolchain manager) keep them in a directory under the home directory. Declaring that directory as a cache, e.g. `runtime-cache: /root/.cache/<tool>`, makes the download happen once per machine instead of once per job.

## 5. Configuration as data

Projects are server-side **resources**, versioned and managed through the API:

```yaml
# what `pitlane projects apply` takes (also valid as an optional .pitlane.yml overlay in a repo)
project: example
image: registry.example.com/test-image:2026-12   # or build: { context: ci, dockerfile: ci/Dockerfile, args: { NODE: "22" } } (§4, Images)
caches: { deps: /root/.cache/deps, build: /root/.cache/build, runtime-cache: /root/.cache/runtime }
env: { CI: "true", TZ: UTC }
setup:
  - ./scripts/install-deps.sh
scopes:
  light:
    command: ./scripts/check.sh --light
    cost: { cpus: 2, memory: 6GiB }
  integration:
    command: ./scripts/check.sh --integration
    cost: { cpus: 4, memory: 12GiB }
    caches: { fixtures: /root/.cache/fixtures }   # on top of the project's caches
    services:                # each service's cost counts toward the job's (default 0.5 cpus / 512MiB)
      redis:
        image: redis:7
        cost: { cpus: 1, memory: 1GiB }
        ready: { command: [redis-cli, ping], timeout: 30s }   # or { tcp: 6379 } or { http: URL }; interval default 1s
      db:
        image: postgres:17
        env: { POSTGRES_PASSWORD: test }
        ready: { tcp: 5432 }                                   # timeout default 60s, at most the job's
        caches: { db-data: { path: /var/lib/postgresql/data, per_job: true } }   # a fresh data directory per job
  full:
    command: ./scripts/check.sh --full
    cost: { cpus: 6, memory: 24GiB, class: full }
  run:                       # `pitlane run -- <any command>`
    allow_command: true
    cost: { cpus: 2, memory: 4GiB }
limits: { full: 1 }           # server-wide class limits live in the server resource
```

`projects.apply` validates the config, supports `--dry-run` (shows the diff and what queued jobs it would affect: none, since jobs are frozen), and stores a new version; `projects.rollback` restores one. The server's own settings (lease TTL, max attempts, class limits, `log_max`, `retention`, and the scheduling knobs of §3) are also a resource; only the data directory and bootstrap token live in a file.

## 6. MCP and CLI: one set of operations

Every operation exists in three forms generated from one definition: an HTTP endpoint (OpenAPI), an MCP tool, and a CLI command with `--json`. Names match:

| Area | Operations |
| --- | --- |
| Jobs | `jobs.run` (snapshot work tree, submit, wait; a `title` and markdown `description` for people), `jobs.submit`, `jobs.wait`, `jobs.get`, `jobs.list` (filter by state/label/project), `jobs.stats` (counts per state, jobs finished per hour), `agents.list` (recent jobs grouped by agent session), `jobs.cancel` (by id or label), `jobs.prioritize`, `jobs.withdraw` |
| Runs | `runs.submit`, `runs.get`, `runs.wait` |
| Logs | `logs.tail`, `logs.get` (range, grep), `outputs.get` |
| Machines | `machines.list`, `machines.invite` (one-time join code), `machines.requests`, `machines.approve`, `machines.reject` (join with approval), `machines.drain`, `machines.pause`, `machines.resume`, `machines.remove` |
| Projects | `projects.list`, `projects.get`, `projects.apply`, `projects.rollback`, `projects.history` |
| Access | `tokens.create` (scoped), `tokens.list`, `tokens.revoke`, `session.me` (who am I), `session.get` / `session.create` / `session.delete` (the web UI's cookie session) |
| Health | `doctor` (server and, on a machine, agent: runtime, tailnet, disk, image pulls, clock; warns about padded costs), `events.watch`, `audit.list` |
| Scheduling | `profiles.list` (learned usage per scope against the declared cost) |
| Work | `work.list` (pull requests and branches by stage, §10), `releases.next` (the next release) |
| Images | `images.list` (built project images per key and platform: built, building, missing), `images.delete`; machines use `machine.image_get`, `machine.image_info`, `machine.image_lease`, `machine.image_release`, `machine.image_put` (§4, Images) |

Agent-friendly by rule:

- **Blocking calls return the job's result.** `pitlane run -- <cmd>` and `pitlane wait` exit with the test's own exit code; an agent treats a remote run like a local one.
- **Actionable errors.** Every error has a stable `code`, a human `message` and a `next` hint, e.g. `{"code":"no_capacity","message":"no online machine has label arm64","next":"machines.list"}`.
- **Idempotent writes.** Writes take an optional `request_id`; a retry returns the first result.
- **Self-describing.** `pitlane schema` prints the operations and the event schema; the MCP tool list is generated from the same source.
- **Least privilege.** Token scopes, each implying the ones before it: `read` (view, change nothing, no secrets: dashboards, people who only watch), `submit` (coding agents: run, wait, read their jobs), `operate` (cancel or prioritize any job, drain machines), `admin` (projects, tokens, invites, join approvals), `join` (one-time, a new machine). Every write is in the audit log with the token and the job labels.
- **What `read` sees.** A `read` caller (token, web session, or a proxy login mapped to `read`) can call exactly: `session.me`, `session.get` / `session.create` / `session.delete`, `doctor`, `jobs.list`, `jobs.stats`, `jobs.get`, `jobs.wait`, `agents.list`, `logs.get`, `outputs.get`, `machines.list`, `projects.list`, `projects.get`, `projects.history`, `settings.get`, `profiles.list`, `images.list`, `work.list` and `releases.next` (only for projects whose `vcs.expose` is `read`, or that have no `vcs`; §10), `events.watch` and `events.list`, besides the public operations anyone may call (`health`, `schema`, `install.script`, `downloads.get`, `machines.join` with a join code). In those answers every env **value** is replaced by `••••` and the keys stay: project and scope `env`, `services[*].env`, and a job's resolved `spec.env` (submit env included) and `spec.services[*].env`, in `projects.list`, `projects.get`, `projects.history` (its YAML and diffs are made from the redacted spec), `jobs.list`, `jobs.get` and `jobs.wait`; the env hash in a job's default `dedupe_key` is dropped too. Events carry no env; join request events hide their verification code and source address below admin. Settings are shown in full. Tokens are admin only. **Logs and outputs are not redacted**: `read` follows live logs and reads outputs, so a job that prints a secret shows it. `submit` and above see env values.

## 7. Adapters

Adapters are not part of Pitlane. Pitlane publishes the **contract** for writing them: the OpenAPI spec, the event schema (SSE at `GET /v1/events`, and webhooks with HMAC signatures), the CLI, and an **adapter guide written for agents** (`docs/adapters.md`, plus `llms.txt`). It also ships a **conformance kit**: `pitlane dev fake-server` replays scripted event sequences (requeue, lost lease, cancel, supersede, withdraw) so an adapter can be tested without machines.

Recipes in the guide (generic, no product names):

- **Hand-off from an existing queue.** A local queue gives a waiting job to Pitlane when a remote machine is free. Only hand off jobs that are not limited by a class the local queue also enforces: Pitlane cannot see what the local queue runs, so a global `full: 1` only holds once all full suites go through Pitlane. The local queue then mirrors the remote state, log and exit code back into its own job record. If no machine takes the job in time, or a lease is lost, it is withdrawn and the local queue runs it as before. `pitlane submit` has the flags for this: `--if-idle`, `--claim-timeout`, `--race-cmd`, `--decline-on-requeue`, and `--result-file` whose line never collides with the test's exit code.
- **Agent runtime.** Label jobs with the requesting session; post results back to it.
- **Dashboards and status checks.** Consume `events.watch`.

## 8. Security

- The server binds only to tailnet or loopback addresses (`--listen-unsafe` exists for tests).
- Tokens are random, stored as SHA-256 hashes, scoped and revocable. Machine tokens come from one-time join codes, or from an admin's approval of a join request.
- **Join with approval.** `POST /v1/machines/requests` needs no token: a machine without a code asks to join and gets a request id, a secret and a short verification code (e.g. `KITE-4821`) that it shows. The list, the events and the UI show the code without its digits (`KITE-····`), so an admin approves (`machines.approve`, by the whole code only, read off the machine, optionally changing name, budget and labels) or rejects (one request, or every one from an address: `machines.reject_source`). The secret, stored hashed, only polls that request (`X-Pitlane-Request-Secret`). The machine makes its own token and the request carries only its hash, so the server never has the token; the poll that first sees the approval creates the machine with it, and later polls answer joined again until the request expires. Every requester field has a strict format, and the tools that show them to agents mark them untrusted. Requests expire after 24 h; at most 20 are pending, 2 per source address (the TCP peer, so no reverse proxy in front of the main listener), and an address asks at most 3 times at once, then 5 times an hour (a token bucket in memory, checked before the request is read); the store checks its limits with reads before it takes the write lock. A request has at most 2 open polls (a newer one ends the oldest: `superseded`) and the server at most 100. `join_requests: off` refuses them. Requests and their polls are served on the main listener only, never on `ui_listen` (like the installer and joining with a code); admins approve there or anywhere else. Their events show the verification code and source address to admins only (`••••` below admin).
- The network layer (WireGuard via Tailscale) provides encryption and machine identity; Pitlane adds per-client authorization on top.
- **Reaching the server.** A machine is either in the server's tailnet or, when people use their own Tailscale accounts, has the server machine shared into its tailnet (it keeps its `100.x` address). An ACL limits shared users to the Pitlane port. Job containers never join a tailnet.
- **Proxy login.** People may also log in through an authenticating proxy in front of the UI: Cloudflare Access first (serve.yaml `auth.cloudflare_access`). The server verifies the proxy's signed assertion itself (RS256 against the team's published keys, audience, issuer, expiry) and never trusts a forwarded email header; serve.yaml maps emails and groups to a scope. A tunnel reaches a second, loopback-only listener (`ui_listen`) that serves only the UI and the `/v1` operations people use, never the installer, joining or machine operations. Assertions count only there (unless `apply_on_main`), and there a valid one wins over a token session. The signing keys are fetched one fetch at a time, outside the request path of known keys, at most every 10 s, and distrusted after 24 h without a successful refresh. The session cookie there is always Secure (`__Host-pitlane_session`), since the tunnel terminates TLS.
- **Installer endpoints.** `GET /install.sh` and `GET /dl/{file}` need no token: they serve only the installer, the release binaries and base image tars with `SHA256SUMS` and its signature `SHA256SUMS.sig`, by exact name. The installer and the agent verify the signature with the release key they carry before they trust a checksum, so a server cannot hand out a binary or a base image the release did not sign; the script piped from the server is still the server's (operations.md, Trust).
- **Built images** are shared between machines through the server under machine-token auth, capped in size and checked to carry only their own tag (§4, Images).
- Job containers run the project's code with the project's privileges. A machine should only join a server whose projects it trusts. Containers get no host socket, and service containers are reachable only from the job's network.
- **The agent only touches its own resources.** Every container, network and volume it creates carries `dev.pitlane.agent` and `dev.pitlane.install` labels. Its Docker client cannot list or delete without a selector holding both labels, and every delete first inspects the object and refuses one that lacks them. It never prunes. Tests fail if a list or delete request leaves without both labels, if a delete path skips the ownership check, or if agent code creates a container or a selector outside the two guarded functions.
- **Job network access.** Job and service containers run on a Docker bridge network, so they can reach whatever the machine can: the LAN, the tailnet, and the Pitlane server itself. They hold no Pitlane token, but a job can probe or call anything else on those networks. Firewall the machine (or the container runtime's bridge) if jobs must not reach them. An isolated network with egress control is future work.
- **Isolated runtime (v0.2).** `pitlane machine join --isolated` gives Pitlane a container runtime of its own: a rootless Docker daemon on Linux, a separate VM (an OrbStack machine or Colima) on macOS. Even a bug in Pitlane then cannot reach other projects' containers or volumes on a shared development machine. This is the default for machines that also run other work.
- No secrets in configs: secrets a job needs are references to `secrets` on the server, delivered only to the leased job. This lands after v0.1; v0.1 jobs get no secrets.

## 9. Web UI

`pitlane serve` also serves a web UI at `/` on the same address. It is a single-page app (React, TypeScript, Tailwind CSS and shadcn/ui components, built with Vite) in `web/`. The built files (`web/dist`) are committed and embedded in the binary with `go:embed` (package `web`), so `go build` needs no Node and there is nothing else to deploy.

- **Same contract.** The UI calls the public `/v1` API from the browser, like any client. It has no private endpoints, so anything it can do, an agent can do too. The operations it needed are public and documented: `session.*` (log in and out, the CSRF token), `session.me` (who am I), `jobs.stats`, `agents.list`, `newest` and `job` on `events.list`, `work.list` and `releases.next`, the scheduler's explanation on queued jobs, YAML in `projects.apply`, and YAML and diffs in `projects.history`.
- **Login.** Behind an authenticating proxy (§8), `GET /v1/session` already answers with the person's email and the scope serve.yaml maps them to, so there is no login page; the user menu shows "signed in via Cloudflare Access". Otherwise the login page posts a token to `POST /v1/session`, which sets an HttpOnly, SameSite=Strict session cookie: `__Host-pitlane_session` (Secure) over TLS and on `ui_listen`, else `pitlane_session`. Sessions are store data: a hash of the session id, bound to the hash of the token, expiring 30 days after the last visit; revoking the token deletes its sessions.
- **Cookie auth on `/v1`.** A bearer token works as before and always wins. Without one, the session cookie, else the proxy's assertion, authenticates `/v1` (the event stream included). Such a state-changing request must also pass Go's cross-origin protection and carry the session's CSRF token in `X-Pitlane-CSRF` (from `GET /v1/session`). The actions the UI offers follow the scope (`api.ScopeAllows`): a `read` login sees every page (env values redacted, §6) and no action. The server enforces the same rule.
- **Live.** One event stream per tab (`GET /v1/events`, started after the newest event) invalidates the browser's caches, and the pages re-read the API. The job log follows `logs.get` with byte offsets (a long-poll); the browser decodes and colours the ANSI itself.
- **Views:**
  - **Work:** pull requests and branches by stage, with checks, review, the latest job per scope and the agent session; the next release above them (§10).
  - **Queue:** running, queued (by predicted start, each with the scheduler's `wait_reason` and "starts ~3m on build-1") and recent jobs; filters by state, project, label and text; grouping by a label or the job's `branch` or `repo` (`?group=pr`), each group headed by its latest state; cancel and prioritize; a jobs-per-hour sparkline.
  - **Job:** the submitter's title and markdown description, branch, repo and agent session, the live log (search, follow, download), attempts, details, outputs and the frozen spec; its cost declared, learned, scheduled (with the containers' hard memory limit) and measured (peak memory, CPU), and how often it was preempted or killed for memory.
  - **Agents:** agent sessions from `agents.list`, live: agent, session title, model, link, branch, current job, counts and the newest jobs, each linking to the job and to the queue filtered to the session.
  - **Profiles:** `profiles.list`: learned against declared cost per scope, the runs counted out of `profile_window`, durations and what the scheduler counts.
  - **Machines:** capacity per machine and its running jobs; drain, pause, resume, remove; **Add machine** creates an invite and shows the install or join command; admins also see **Pending** join requests (verification code, name, platform, budget, labels, source, age) to approve, with optional overrides, or reject.
  - **Projects:** configuration (the image or build of the project and each scope), the current image per platform (built on which machine, building on which, or missing), version history with diffs and rollback, and a YAML editor with a dry-run preview.
  - **Images:** the images built from project repositories with size and age; admins delete one. The **Job** page says where a built image came from: built on a machine, loaded from the server, or already local.
  - **Events** (with a type filter), **Settings** (every scheduling knob of §3, `memory_limit_factor` included, with how to turn it off), **Tokens** (the secret is shown once) and **Usage**.
- **Serving.** Deep links (`/jobs/<id>`) get `index.html`; hashed files under `/assets/` are cached for a year, everything else is revalidated. Every response carries a Content-Security-Policy: scripts only from the server itself, `connect-src 'self'`, `frame-ancestors 'none'`; inline styles are allowed because the UI's component library (Radix) sets them.
- **Build.** `make ui` (`npm ci && npm run typecheck && npm run build` in `web/`) rebuilds `web/dist`; CI fails when the committed copy differs. `web/e2e/run.sh` runs a real server and agent and drives the UI with Playwright.

## 10. Work and VCS

The queue answers "what is running"; **Work** answers "where is each change": a project's pull requests and the branches it ran jobs for, by stage, synced with the repository host, with the next release above them. It is part of Pitlane, not an adapter: it reads the host with the server's own read-only token and joins what it reads with Pitlane's jobs, which no client could do without a token of its own. Integrations that act on the host (posting statuses, merging) stay adapters (§7).

**Configuration.** A project names its repository (`vcs` in the project, optional):

```yaml
vcs:
  provider: github            # only GitHub so far; a provider is an interface (internal/vcs), GitLab can follow
  repo: example-org/app
  default_branch: main         # default main
  release:
    convention: release-please # release-please | conventional-commits | tags (default tags)
    tag_pattern: "v*"          # release tags, a glob; e.g. "web-v*" in a monorepo
  expose: operate              # who may read the pull requests: operate (default) or read
```

**Who sees it.** Pull request titles, authors, branches and labels of a private repository are not for every read login. `work.list` and `releases.next` (over HTTP, MCP and the CLI alike) answer a caller below the project's `vcs.expose` scope (default `operate`) with `forbidden`, next "ask an admin to set vcs.expose: read". A project without `vcs` shows only its jobs' branches, which `read` sees anyway. The UI hides the Work page from a login that may see no project's, and says why when it is opened.

The server reads its token from a file named in serve.yaml (`github_token_file`), at every sync, never from the API or the database. It refuses a file that the group or others may read or write, or that another user than the server's owns (on Windows the mode is not checked), and its errors never name the file to `read` callers. `github_api_url` replaces the API for GitHub Enterprise Server and tests: an absolute https URL without credentials, query or fragment; plain http only to a loopback address. Without a token, or with one the host refuses, Work still lists the branches of Pitlane's own jobs and says "GitHub not connected"; `doctor` reports whether the token is present, whether each repository and its check runs are readable, and the token's expiry (from the `github-authentication-token-expiration` header), warning 14 days ahead.

**Sync.** The server sits on a tailnet and takes no inbound webhooks, so it polls, per project with `vcs`, in one background loop:

- open pull requests every 60 s, closed and merged ones of the last 14 days and the release every 5 min; reading Work syncs the open pull requests again (at most every 15 s), and the closed ones and the release when they are over a minute old, so what people look at is fresh;
- every request is conditional: responses are cached with their ETag and asked for again with `If-None-Match`; a 304 costs no rate limit. Comparisons are not cached (large, and the tag's moves with every merge), and cache entries unused for 30 min (old commits' checks) are dropped. Reviews are read again only when the pull request's `updated_at` moved;
- lists are read page by page (100 each) while the `Link` header names a next page: open pull requests, check runs, statuses and reviews up to 10 pages; closed pull requests, newest updated first, until one was updated before the window. A repository with more open or recently closed pull requests than that is **truncated**: the most recently updated are shown, and the status, the page and `doctor` say so. A commit with more checks than 10 pages is never `passing`: `failing` if a read one fails, else `pending`;
- a response over 16 MiB is an error, never cut short; a project's sync has 2 min, after which it fails and backs off;
- `X-RateLimit-Remaining` below 50 (the `Reserve` left for people and other tools using the same token), an exhausted limit (403 or 429 with no requests left) or a `Retry-After` stop the sync until the reset, keeping what it read so far (the other pull requests keep their stored checks and review); a failure backs off from 5 s to 5 min. A 403 on check runs that is not a rate limit means the token lacks Checks: read: the sync counts commit statuses only, and says so in the status and in `doctor`.

For each pull request it stores the number, title, author, head branch and commit, base branch, state (`open`, `draft`, `closed`, `merged`), merge time and commit, labels, the requested reviewers, the review decision and the checks on the head commit:

- **Review**: from each reviewer's latest review that approved, requested changes or was dismissed: `changes_requested` if any requested changes, else `approved` if any approved, else `review_required` while reviewers are requested. REST does not say whether the branch requires a review, so a pull request nobody was asked to review counts as needing none.
- **Checks**: check runs and commit statuses together. A check run passes when it completed as `success`, `neutral` or `skipped`, fails when it completed otherwise (`failure`, `timed_out`, `cancelled`, `action_required`, `startup_failure`, `stale`), and is pending until it completes; a status passes on `success`, is pending on `pending`, and fails on `failure` or `error`. The summary is `failing` if one fails, else `pending` if one is pending (or more were left unread), else `passing`, else `none`; with counts and the names of the failing ones.

**Releases.** The latest release tag is the highest version among the tags matching `tag_pattern`.

- **release-please**: the open release PR (label `autorelease: pending`, or a head branch starting `release-please--`) names the next version in its title. In a monorepo a component's release PR has a branch ending `--components--<name>`; the pattern names the component (`web-v*`: `web`), and only that component's release PR counts. A pattern without a component counts only a release PR of no component.
- **conventional-commits**: the next version follows from the conventional commit subjects between the latest tag and the default branch (compare, at most 250 commits): a breaking change (`!` or a `BREAKING CHANGE:` / `BREAKING-CHANGE:` footer in the body) bumps the major version, `feat` the minor, `fix` or `perf` the patch; nothing else needs a release. From a pre-release, a fix releases it (2.0.0-rc.1 → 2.0.0). With no tag yet, from the branch's newest 100 commits and 0.0.0. When more commits wait than were read, the next version is a lower bound (`next_at_least`, shown "≥ 1.5.0"). This assumes **squash merges**: a merged pull request is one change typed by its title, its squash commit (by merge commit, or `(#N)` ending the subject) is not listed again, but a breaking footer in that commit's body makes the change breaking. With merge commits, each commit of the pull request counts by its own subject.
- **tags**: the latest tag only.

A merged pull request is **released** once the latest tag contains its merge commit. Only pull requests merged into the default branch are tracked: one merged into another branch (a release branch, a stack) stays `merged`, with the reason "merged into <base>", and never counts as waiting. When the commits after the tag are all listed (release-please and conventional-commits, up to 250), a merge commit not among them is in the tag; otherwise compare `tag...merge` answers `behind` or `identical` (at most 30 comparisons per sync). The answer is recorded (the tag) and not asked again; a merge commit the tag does not contain is checked again only when a newer tag appears. The changes waiting for the next release are the merged pull requests not yet released plus the commits after the latest tag that came from none of them (by merge commit, or `(#N)` in a squash subject), grouped `feat`, `fix`, `other`.

Everything is stored per project and repository (tables `vcs_prs`, `vcs_release`); a sync that changed something emits `work.updated` (which, unlike other events, wakes no lease poll). Merged and closed pull requests are deleted 14 days after they closed, and what no sync wrote for 7 days with them.

**Stages.** `work.list` joins the stored pull requests with the project's jobs of the last 14 days, its active jobs, and the jobs on the head commits of its open pull requests however old (an indexed query by commit). A pull request's jobs are those on its **head commit**, from its repository when the job knows its `repo` (`host/owner/name` against `owner/name`). Of those, the latest of each scope counts (a cancelled rerun does not hide a result):

| Stage | When |
| --- | --- |
| `building` | no Pitlane job on the head commit and no checks either (or all jobs were cancelled); also a draft, `changes_requested` or `review_required` pull request whose jobs and checks pass |
| `testing` | a job on the head commit is queued or running (shown with its wait reason and predicted start, or its predicted end), or the jobs passed (or there are none) and checks are pending |
| `failed` | the latest job of a scope failed (or ended in error or lost), or checks fail |
| `ready` | every scope's latest job passed, checks pass (or there are none), and no review is outstanding |
| `merged` | merged, not in the latest release tag (or merged into another branch than the default one) |
| `released` | merged and contained in a release tag (the item names it) |

A pull request with no Pitlane job on its head commit is staged by its checks and review alone, with the reason "checks only": failing checks → `failed`, pending → `testing`, passing and no review outstanding → `ready`. A branch with jobs and no pull request (an agent's work, say), other than the default branch, is an item too (a merged or closed pull request's branch only once it has a commit after the pull request's head): its newest commit's jobs give it `testing`, `failed`, `ready`, or `building` when they were cancelled; its link is the branch's page on the host. Each item names its **lead** job (running, else queued, else failed, else the newest), which the reason describes, and carries the agent session of its jobs' agent labels. Within a stage, items are ordered by their latest activity.

`releases.next` (`GET /v1/projects/{project}/release`) returns the current and next version (or `next_note`: "nothing to release", "no release PR open", "tags only"), the release PR, the waiting changes by type and the release tags of the merged pull requests still stored. The **Work** page shows the stages as a list with counts per stage, the next release above it, and filters by author or agent and text; it refreshes on `work.updated` and on job events. `pitlane work` and `pitlane release next` print the same.

## 11. Design constraints

- **Orgs in the data model.** Every job, project, machine, token and event belongs to an `org`. A server has one implicit org today.
- **A store interface.** The scheduler talks to a `Store` interface; SQLite is the implementation. The tests are written against the interface.
- **Agents connect out.** Agents only make outbound HTTPS requests (long-poll leases, log uploads) and never accept connections, so they work behind NAT and firewalls. The tailnet-only bind is a server-side setting on top.
- **Usage report.** The server keeps per-job resource usage (run time × cost, log and output bytes) for `usage.report`.

## 12. Delivery plan

**v0.1 (first PR):**
- `serve`, `agent`, CLI and `mcp`, with jobs, labels, dedupe, priority, cost/labels/class-limit scheduling, fenced leases, git bundles, fresh container per job, services, caches and outputs.
- Projects as versioned resources, scoped tokens, join codes, `doctor`, the event stream.
- `go test` for the scheduler and leases, an end-to-end test (server + agent + Docker + fixture repo) in CI, the multi-arch base image, and a one-line machine installer served by the server (`curl <server>/install.sh | sh`), which installs missing prerequisites with consent and runs `pitlane machine join`.

**v0.2:** an isolated runtime per machine (`--isolated`, the default on shared machines); supersede keys, runs, webhooks, the conformance kit, server-side secrets, and battery and power policy.

**Right after v0.1:** the web UI (§9), in its own PR.

**Later:** a shared build cache over the tailnet, and a cleaned-up history for the open-source release. A Homebrew tap when the repository is public: while it is private, a tap would need extra authentication plumbing, so machines install through the server (`GET /install.sh`, binaries fetched once with `pitlane release fetch`).

## 13. Open questions

1. **Container runtime on macOS.** OrbStack and Docker Desktop both expose a Docker socket; the agent talks to it through the Docker Engine API, with no CLI dependency. Is Podman support needed?
2. **Services vs. in-image daemons.** Some stacks start their own databases inside the test container (e.g. a native Postgres runtime). Both work: `services` for sidecar images, or the image itself.
3. **Server high availability.** Out of scope; one server per team, with state in one SQLite file that is easy to back up.
