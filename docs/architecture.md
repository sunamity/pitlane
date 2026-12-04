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

A job is: project, scope, commit, labels, priority and optional keys. Everything else (image, setup, command, env, cost, services, timeout) is resolved from the project's config **when the job is submitted**, and frozen into the job. A later config change never alters a queued job.

| Field | Purpose |
| --- | --- |
| `labels` | Free-form key/values from the submitter (`requester`, `branch`, `pr`, `thread`, …). Filter, cancel and prioritize by label. Pitlane never interprets them. |
| `dedupe_key` | Default `project/scope/commit`, plus a hash of the command for `allow_command` scopes and a hash of the submission's extra env (`--env`, `--env-file`) when given. A matching queued or running job is joined, not duplicated. Labels are metadata and never part of the key: two submissions that differ only in labels join, and the joined job keeps the first submitter's labels. A **hand-off** submission (one that may withdraw its job, §7) gets no dedupe key and is never joined, so withdrawing it never takes a job away from someone else. |
| `supersede_key` | e.g. `branch=foo`. A new job cancels older jobs with the same key whose commit is an ancestor of the new commit. |
| `run` | Groups jobs submitted together (lint + unit + integration); the run's status aggregates them. |
| `priority` | Integer; higher goes first; FIFO within a priority. `jobs.prioritize` moves a job to the front. |
| `cost` | `cpus`, `memory`, optional `class` (e.g. `full`). |
| `requires` | Machine labels the job needs (e.g. `arm64`, `linux`). |

States: `queued → running → passed | failed | cancelled | error`, plus `withdrawn` (taken back while queued, e.g. by a hand-off hook that runs it locally) and `lost` (the lease expired more than `max_attempts` times). Leases are **fenced**: every lease has an id, and calls with an old lease get `409`, so a machine that comes back from a network partition cannot overwrite a newer attempt. A missed heartbeat (default TTL 30 s) requeues the job on another machine. The machine enforces the same TTL from its side: once it has had no successful heartbeat for a full TTL (measured on its monotonic clock from when the last successful one was sent, so never later than the server's expiry), or its token is rejected (`machines.remove`), it kills the job's containers and does not report. So a machine cut off by a network partition stops the job about when the server hands it to another machine, instead of running it twice until it ends.

**Getting the code to the server.** The server keeps one bare git mirror per project. A client that submits a commit (`pitlane run`, `pitlane submit`, an adapter) first asks the server which recent commits it has (`git.negotiate`). It then uploads a git bundle of only the missing commits (`git.upload`). The server runs at most 4 uploads and bundle builds at once: another upload gets `busy` (retry shortly; the CLI does), while a machine's bundle download waits for its turn. This works from any machine with a token, including for snapshot commits of a dirty work tree that exist nowhere else. A job is accepted only once its commit is in the server's mirror. Finished jobs are deleted after the `retention` setting (default 30 days), and with them the mirror commits no stored job uses and nobody has uploaded or negotiated within that time.

## 3. Load balancing

Nothing assigns jobs to machines; **machines pull**. An agent asks for work (a long poll, so it gets a job within milliseconds) only while it has free capacity. The server hands it the highest-priority, oldest job that:

1. fits the agent's free budget (`cpus`, `memory`). A job's cost is its scope's `cost` **plus the cost of each of its services** (default 0.5 cpus / 512 MiB per service), frozen at submit;
2. has `requires` labels the machine has;
3. respects the global **class limits** (e.g. `full: 1`: at most one full suite at a time anywhere, whichever machine runs it).

A job that does not fit is skipped, so smaller jobs behind it can use the remaining capacity (backfill). So that backfill never starves a big job, a **reservation** applies once the first job in serving order has been queued longer than `reserve_after` (setting, default 10 min), its class limit is open, it fits no machine right now, and some online machine's whole budget could fit it: exactly one such machine, the one closest to fitting it, stops taking jobs queued behind it. As that machine's running jobs finish, the big job fits there and runs. Other machines, and jobs ahead of the big one (higher priority), are not affected; a job no machine could ever fit, or one held by its class limit, reserves nothing.

So a bigger machine runs more jobs at once, a busy machine stops asking, and adding or closing a laptop adds or removes capacity with no reconfiguration. A machine can be **drained** (`machines.drain`: finish current jobs, take no new ones) or **paused**. Day one uses CPU, memory and labels. Battery, power and thermal signals come later as an agent-side policy: below a threshold the agent reports zero free capacity.

## 4. Execution: a fresh container per job

For each job the agent:

1. fetches the commit from `pitlane serve` as a **git bundle**, excluding the commits the machine already has. Machines need no repository credentials and no git on the host. The machine's mirror (`pitlane-git-<project>` volume) and the job's workspace (`pitlane-ws-<job>` volume) are **container volumes**, filled by a short-lived helper container from `pitlane-base`. The code never sits on the host filesystem, so macOS and Linux share one code path, with no case-insensitive or slow bind-mounted checkouts.
2. starts the project's **service containers** if the scope declares any (e.g. `redis`), on a private network for this job, like CI services. Each is limited to its own `cost` (default 0.5 cpus / 512 MiB);
3. starts a **fresh job container** from the project image with `--cpus`/`--memory` from the job's cost. It mounts the workspace volume at `/workspace` and the project's cache volumes. The container runs the setup steps and then the command with `sh`, under the container runtime's own init (`--init`), which reaps processes and forwards signals. The image needs nothing except a POSIX shell.
4. streams the log to the server, which doubles as the heartbeat, and stops everything on cancellation or timeout. The agent holds at most 8 MiB of log the server has not accepted yet; beyond that it drops the oldest unsent bytes and puts one `[pitlane] dropped N bytes of log` line in their place;
5. collects the files the job wrote to `$PITLANE_OUT` (size-capped), reports the exit code, and removes the containers, the network and the workspace volume.

Every container, network and volume the agent creates carries the labels `dev.pitlane.agent` (the machine name), `dev.pitlane.install` (a random id generated at join and kept in the agent config as `install_id`) and, for per-job objects, `dev.pitlane.job`. When the agent starts, it removes any left over from jobs it no longer holds, selecting by name **and** install id: resources from before install ids existed (no `dev.pitlane.install` label) are never touched and can be removed by hand. A machine whose lease was taken away (`409`), whose token is rejected, or that has gone a full lease TTL without a successful heartbeat kills the job's containers at once.

**Container hardening.** Job, service and helper containers all get a process limit (`pids_limit`, default 4096, in the agent config), `no-new-privileges`, and only these capabilities (all others dropped): `CHOWN`, `DAC_OVERRIDE`, `FOWNER` (a root process may own, read and write files it did not create: package installs, fixtures, the helper's chown of the workspace), `SETUID`, `SETGID` (images that drop to another user: gosu, su-exec, database entrypoints), `KILL` (signal another user's processes) and `NET_BIND_SERVICE` (ports below 1024). So a job cannot `mount`, create device nodes or open raw sockets, and `sudo` inside a job does not gain privileges.

**Images.** `ghcr.io/sunamity/pitlane-base` is a minimal Debian with git, a shell, CA certificates and the linux `pitlane` binary (the helper). A project image is any image with a POSIX shell (`FROM pitlane-base`, or `FROM node`, `FROM python`…). Images are pulled once and cached per machine.

**Caches.** Named volumes per project (`<project>-<name>`), declared in the config (package manager cache, build cache, …). They persist across jobs and are shared between a project's jobs on that machine. The agent removes mirror and cache volumes no job has used for `volume_retention` (default 14 days), and only while it runs no job.

## 5. Configuration as data

Projects are server-side **resources**, versioned and managed through the API:

```yaml
# what `pitlane projects apply` takes (also valid as an optional .pitlane.yml overlay in a repo)
project: example
image: ghcr.io/example/test-image:2026-12
caches: { deps: /root/.cache/deps, build: /workspace/.build-cache }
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
    services:                # each service's cost counts toward the job's (default 0.5 cpus / 512MiB)
      redis: { image: redis:7, env: { }, cost: { cpus: 1, memory: 1GiB } }
  full:
    command: ./scripts/check.sh --full
    cost: { cpus: 6, memory: 24GiB, class: full }
  run:                       # `pitlane run -- <any command>`
    allow_command: true
    cost: { cpus: 2, memory: 4GiB }
limits: { full: 1 }           # server-wide class limits live in the server resource
```

`projects.apply` validates the config, supports `--dry-run` (shows the diff and what queued jobs it would affect: none, since jobs are frozen), and stores a new version; `projects.rollback` restores one. The server's own settings (lease TTL, max attempts, class limits, `log_max`, `retention`, `reserve_after`) are also a resource; only the data directory and bootstrap token live in a file.

## 6. MCP and CLI: one set of operations

Every operation exists in three forms generated from one definition: an HTTP endpoint (OpenAPI), an MCP tool, and a CLI command with `--json`. Names match:

| Area | Operations |
| --- | --- |
| Jobs | `jobs.run` (snapshot work tree, submit, wait), `jobs.submit`, `jobs.wait`, `jobs.get`, `jobs.list` (filter by state/label/project), `jobs.cancel` (by id or label), `jobs.prioritize`, `jobs.withdraw` |
| Runs | `runs.submit`, `runs.get`, `runs.wait` |
| Logs | `logs.tail`, `logs.get` (range, grep), `outputs.get` |
| Machines | `machines.list`, `machines.invite` (one-time join code), `machines.drain`, `machines.pause`, `machines.resume`, `machines.remove` |
| Projects | `projects.list`, `projects.get`, `projects.apply`, `projects.rollback`, `projects.history` |
| Access | `tokens.create` (scoped), `tokens.list`, `tokens.revoke` |
| Health | `doctor` (server and, on a machine, agent: runtime, tailnet, disk, image pulls, clock), `events.watch`, `audit.list` |

Agent-friendly by rule:

- **Blocking calls return the job's result.** `pitlane run -- <cmd>` and `pitlane wait` exit with the test's own exit code; an agent treats a remote run like a local one.
- **Actionable errors.** Every error has a stable `code`, a human `message` and a `next` hint, e.g. `{"code":"no_capacity","message":"no online machine has label arm64","next":"machines.list"}`.
- **Idempotent writes.** Writes take an optional `request_id`; a retry returns the first result.
- **Self-describing.** `pitlane schema` prints the operations and the event schema; the MCP tool list is generated from the same source.
- **Least privilege.** Token scopes: `submit` (coding agents: run, wait, read their jobs), `operate` (cancel or prioritize any job, drain machines), `admin` (projects, tokens), `join` (one-time, a new machine). Every write is in the audit log with the token and the job labels.

## 7. Adapters

Adapters are not part of Pitlane. Pitlane publishes the **contract** for writing them: the OpenAPI spec, the event schema (SSE at `GET /v1/events`, and webhooks with HMAC signatures), the CLI, and an **adapter guide written for agents** (`docs/adapters.md`, plus `llms.txt`). It also ships a **conformance kit**: `pitlane dev fake-server` replays scripted event sequences (requeue, lost lease, cancel, supersede, withdraw) so an adapter can be tested without machines.

Recipes in the guide (generic, no product names):

- **Hand-off from an existing queue.** A local queue gives a waiting job to Pitlane when a remote machine is free. Only hand off jobs that are not limited by a class the local queue also enforces: Pitlane cannot see what the local queue runs, so a global `full: 1` only holds once all full suites go through Pitlane. The local queue then mirrors the remote state, log and exit code back into its own job record. If no machine takes the job in time, or a lease is lost, it is withdrawn and the local queue runs it as before. `pitlane submit` has the flags for this: `--if-idle`, `--claim-timeout`, `--race-cmd`, `--decline-on-requeue`, and `--result-file` whose line never collides with the test's exit code.
- **Agent runtime.** Label jobs with the requesting session; post results back to it.
- **Dashboards and status checks.** Consume `events.watch`.

## 8. Security

- The server binds only to tailnet or loopback addresses (`--listen-unsafe` exists for tests).
- Tokens are random, stored as SHA-256 hashes, scoped and revocable. Machine tokens come from one-time join codes.
- The network layer (WireGuard via Tailscale) provides encryption and machine identity; Pitlane adds per-client authorization on top.
- **Reaching the server.** A machine is either in the server's tailnet or, when people use their own Tailscale accounts, has the server machine shared into its tailnet (it keeps its `100.x` address). An ACL limits shared users to the Pitlane port. Job containers never join a tailnet.
- **Installer endpoints.** `GET /install.sh` and `GET /dl/{file}` need no token: they serve only the installer and the release binaries with `SHA256SUMS` and its signature `SHA256SUMS.sig`, by exact name. The installer verifies the signature with the release key it carries before it trusts a checksum, so a server cannot hand out a binary the release did not sign; the script piped from the server is still the server's (operations.md, Trust).
- Job containers run the project's code with the project's privileges. A machine should only join a server whose projects it trusts. Containers get no host socket, and service containers are reachable only from the job's network.
- **The agent only touches its own resources.** Every container, network and volume it creates carries `dev.pitlane.agent` and `dev.pitlane.install` labels. Its Docker client cannot list or delete without a selector holding both labels, and every delete first inspects the object and refuses one that lacks them. It never prunes. Tests fail if a list or delete request leaves without both labels, if a delete path skips the ownership check, or if agent code creates a container or a selector outside the two guarded functions.
- **Job network access.** Job and service containers run on a Docker bridge network, so they can reach whatever the machine can: the LAN, the tailnet, and the Pitlane server itself. They hold no Pitlane token, but a job can probe or call anything else on those networks. Firewall the machine (or the container runtime's bridge) if jobs must not reach them. An isolated network with egress control is future work.
- **Isolated runtime (v0.2).** `pitlane machine join --isolated` gives Pitlane a container runtime of its own: a rootless Docker daemon on Linux, a separate VM (an OrbStack machine or Colima) on macOS. Even a bug in Pitlane then cannot reach other projects' containers or volumes on a shared development machine. This is the default for machines that also run other work.
- No secrets in configs: secrets a job needs are references to `secrets` on the server, delivered only to the leased job. This lands after v0.1; v0.1 jobs get no secrets.

## 9. Web UI

`pitlane serve` also serves a web UI at `/` on the same address. The UI is rendered on the server from Go templates, with htmx for interactions and the event stream for live updates. Assets are embedded in the binary, so there is no separate deployment and no JavaScript build step.

- **Same contract.** The UI calls the same operations as the CLI and MCP, through the server's own handlers. It has no private endpoints, so anything it can do, an agent can do too.
- **Login.** You paste a token once and get an httpOnly session cookie. Which actions the UI offers follows the token's scope.
- **Views:**
  - **Queue:** live, with filters by state, project and label; cancel and prioritize.
  - **Job:** live log, attempts, machine, labels, exit code and outputs.
  - **Machines:** capacity, labels and running jobs; drain, pause and resume; invite, which shows the one-line join command.
  - **Projects:** current config, version history with diffs, and apply with a dry-run preview.
  - **Settings and tokens.**
  - **Events and usage.**

It ships in its own PR, right after v0.1.

## 10. Design constraints

- **Orgs in the data model.** Every job, project, machine, token and event belongs to an `org`. A server has one implicit org today.
- **A store interface.** The scheduler talks to a `Store` interface; SQLite is the implementation. The tests are written against the interface.
- **Agents connect out.** Agents only make outbound HTTPS requests (long-poll leases, log uploads) and never accept connections, so they work behind NAT and firewalls. The tailnet-only bind is a server-side setting on top.
- **Usage report.** The server keeps per-job resource usage (run time × cost, log and output bytes) for `usage.report`.

## 11. Delivery plan

**v0.1 (first PR):**
- `serve`, `agent`, CLI and `mcp`, with jobs, labels, dedupe, priority, cost/labels/class-limit scheduling, fenced leases, git bundles, fresh container per job, services, caches and outputs.
- Projects as versioned resources, scoped tokens, join codes, `doctor`, the event stream.
- `go test` for the scheduler and leases, an end-to-end test (server + agent + Docker + fixture repo) in CI, the multi-arch base image, and a one-line machine installer served by the server (`curl <server>/install.sh | sh`), which installs missing prerequisites with consent and runs `pitlane machine join`.

**v0.2:** an isolated runtime per machine (`--isolated`, the default on shared machines); supersede keys, runs, webhooks, the conformance kit, server-side secrets, and battery and power policy.

**Right after v0.1:** the web UI (§9), in its own PR.

**Later:** a shared build cache over the tailnet, and a cleaned-up history for the open-source release. A Homebrew tap when the repository is public: while it is private, a tap would need extra authentication plumbing, so machines install through the server (`GET /install.sh`, binaries fetched once with `pitlane release fetch`).

## 12. Open questions

1. **Container runtime on macOS.** OrbStack and Docker Desktop both expose a Docker socket; the agent talks to it through the Docker Engine API, with no CLI dependency. Is Podman support needed?
2. **Services vs. in-image daemons.** Some stacks start their own databases inside the test container (e.g. a native Postgres runtime). Both work: `services` for sidecar images, or the image itself.
3. **Server high availability.** Out of scope; one server per team, with state in one SQLite file that is easy to back up.
