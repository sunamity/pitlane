<p align="center">
  <img src="docs/assets/logo.svg" width="72" height="72" alt="">
</p>

<h1 align="center">Pitlane</h1>

<p align="center">
  <strong>Run your test suites on every machine you already own.</strong><br>
  A self-hosted test runner for teams and their AI agents.
</p>

Pitlane pools your laptops, workstations and build boxes. A run from any checkout, uncommitted changes included, goes to a machine with free capacity and runs in a fresh container from your project's image. The log streams back, and the command exits with your tests' exit code.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/screenshots/queue-dark.webp">
  <img src="docs/assets/screenshots/queue-light.webp" alt="The queue: running jobs on two machines, a queued job with its predicted start, and recent results">
</picture>

## Features

- **Any stack:** a project is an image, or a Dockerfile in your repository, plus the commands you already run.
- **Your working tree:** runs the checkout as it is, uncommitted changes included. No push, no CI round trip.
- **Services and caches:** Postgres or any container beside the job, with readiness checks, and cache volumes per project. A cache can sync a subdirectory between machines through the server, so a new machine starts warm.
- **Snapshots:** prepared state (a seeded database, a built app) kept per project as tar files under a key the project computes. Every job of a scope with `snapshots: read` sees them read-only; only jobs on the trusted branch (or an operator's prime) can add one, and only after they passed. A missing or bad entry is a cache miss, never a failure.
- **No registry:** machines build the image from your repository and share it through the server.
- **Smart scheduling:** learned costs, packing, priorities, fair share, preemption, per-machine job and class limits and each host's free memory.
- **Sharded suites:** one scope fans out into N shard jobs on different machines at once (`shards: N`, `PITLANE_SHARD` of `PITLANE_SHARDS`); the run passes when every shard does, and one exit code and one view cover them.
- **Test-result cache:** a job whose inputs (the files sent, uncommitted changes included, the project version, image, command, env, shard and more) match a job that passed in the last 7 days passes at once, marked "cached from job X", with that job's log and outputs. Failures always run again. `cache: false` on a scope or `pitlane run --no-cache` forces a real run.
- **Predictable queue:** every queued job says why it waits and when and where it should start.
- **Live:** logs stream to the CLI and the web UI. Exit codes and output files come back.
- **Agent-native:** every operation is an MCP tool, a CLI command with `--json` and an HTTP endpoint. Jobs show which agent session asked for them. Agents get a short result: the failing tests with file and line, and the log lines around the first error.
- **Work view:** pull requests by stage, from building to released, with checks, reviews, the latest job per scope and the next release.
- **Approvals:** agents attach screenshots, videos and preview links. A person approves in the web UI, and the agent waits for the decision. Pending hides requests for older commits. The requester or an admin can withdraw an early request and keep its evidence. The person can mark spots on a screenshot with numbered comments; the agent gets each comment plus a copy of the screenshot with the marks drawn on, and the next round shows the old marks to check.
- **Screens:** `pitlane screens --route /invoices` returns screenshots of your work tree in seconds, in light and dark, desktop and mobile, optionally diffed against `main`. A machine keeps warm copies of the project with its dev server running. See [Screens](docs/screens.md).
- **Issues:** each project has its own issue tracker (`WEB-12`), with a list and a board in the web UI, the `pitlane issue` command and MCP tools for agents. A pull request that mentions an issue links to it, and merging one that says `Fixes WEB-12` closes it. Issues can block each other, and `pitlane issue ready` lists what may start. `pitlane issue import linear` brings a Linear team's issues over with their numbers. See [Issues](docs/architecture.md#12-issues).
- **Easy machines:** one install command per machine (macOS or Linux, with Docker, OrbStack or Docker Desktop). It runs as a service. **Add machine** in the web UI (or `pitlane machine invite --prompt`) also gives a prompt to paste into a coding agent on the new machine, which checks what is missing and runs the right command.
- **Cloud overflow:** when your machines would leave jobs waiting too long, the server starts workers at a cloud provider (Ubicloud for now), runs those jobs there and deletes the workers once idle. Off by default, with caps on workers and vCPUs; turn it on from the Machines page. See [Cloud overflow workers](docs/operations.md#cloud-overflow-workers).
- **macOS menu bar app:** approvals waiting for you (each opens in the web UI, where you decide as yourself), your running and recent jobs, and this Mac's machine, with notifications when an approval waits, your job fails, or a pull request merges or a release goes out. On your own Mac that also runs jobs, the machine installer adds it with `--app`. See [the menu bar app](docs/macos-app.md).
- **Secure without a VPN:** machines only connect out, over TLS pinned to the server's key; no open ports, no Tailscale account. Scoped tokens, or Cloudflare Access for the web UI. Machines need no git or registry access. Releases are signed.

<table>
  <tr>
    <td width="50%"><picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/screenshots/work-dark.webp">
  <img src="docs/assets/screenshots/work-light.webp" alt="The Work view: pull requests by stage with checks, reviews and jobs">
</picture></td>
    <td width="50%"><picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/screenshots/approvals-dark.webp">
  <img src="docs/assets/screenshots/approvals-light.webp" alt="An approval: the agent's summary, screenshots in light and dark, and a preview link">
</picture></td>
  </tr>
</table>

## Quickstart

Machines reach the server over its public TLS listener (a self-signed certificate is fine: invites carry its key's pin), or over a tailnet. See [Network](docs/operations.md#4-network-the-public-tls-listener-or-a-tailnet).

```sh
# 1. Server (Linux, in your tailnet); writes /var/lib/pitlane/admin.token on first start
pitlane serve --config /etc/pitlane/serve.yaml
sudo GH_TOKEN="$(gh auth token)" pitlane release fetch      # files for the machine installer

# 2. Project
pitlane project apply web-app.yaml

# 3. Machine: run the line `pitlane machine invite` prints, on the machine
curl -fsSL http://pitlane.example.ts.net:7420/install.sh | PITLANE_JOIN_CODE=<code> sh -s -- \
  --server http://pitlane.example.ts.net:7420

# 4. Run
pitlane run --project web-app --scope unit
pitlane run --project web-app -- npm test -- -t checkout
```

To run at most one job at a time on a particular machine, use `pitlane machine budget NAME --jobs 1` or set `budget.jobs: 1` in its agent config. Use `pitlane machine budget NAME --jobs 0` to restore just the machine’s own job limit. Other machines keep their own capacity. By default only resource budgets and scheduling rules constrain concurrency.

A project spec:

```yaml
project: web-app
image: node:22-bookworm          # or build: { context: ci }
caches: { npm: /root/.npm }       # add `sync: <subdir>` to share a content-addressed subdirectory between machines
snapshots: { name: e2e }         # optional: prepared state restored by key; scopes opt in with `snapshots: read|write`
setup: [npm ci]
scopes:
  unit:
    command: npm test
    cost: { cpus: 2, memory: 4GiB }
  full:
    command: npx vitest run --shard=$PITLANE_SHARD/$PITLANE_SHARDS
    shards: 4                    # four jobs at once; override with: pitlane run --shards 2
    cost: { cpus: 2, memory: 4GiB }   # per shard
  run:
    allow_command: true          # pitlane run -- <any command>
    cost: { cpus: 2, memory: 4GiB }
```

The web UI is at `http://pitlane.example.ts.net:7420`. More in [examples/](examples) and [operations](docs/operations.md).

## For AI agents

```json
{ "mcpServers": { "pitlane": { "command": "pitlane", "args": ["mcp"],
  "env": { "PITLANE_SERVER": "http://pitlane.example.ts.net:7420", "PITLANE_TOKEN": "<submit token>" } } } }
```

Start with the `jobs_run` tool, and read [llms.txt](llms.txt).

## Docs

[Architecture](docs/architecture.md) · [Operations](docs/operations.md) · [Adapters](docs/adapters.md) · [MCP](docs/mcp.md) · [Screens](docs/screens.md) · [macOS menu bar app](docs/macos-app.md) · `pitlane help`

## Development

```sh
go vet ./... && go test -race ./...    # Docker tests need PITLANE_TEST_DOCKER_HOST (a dedicated daemon)
make ui                                # rebuild the embedded web UI
```

[FSL-1.1-MIT](LICENSE). Free to use, modify and self-host, but not to offer as a competing product; each version becomes MIT two years after release.
