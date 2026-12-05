<p align="center">
  <img src="docs/assets/logo.svg" width="72" height="72" alt="">
</p>

<h1 align="center">Pitlane</h1>

<p align="center">
  <strong>Run your test suites on every machine you already own.</strong><br>
  A self-hosted test runner for teams and their AI agents.
</p>

<p align="center">
  <a href="#quickstart">Quickstart</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="#for-ai-agents">For AI agents</a> ·
  <a href="docs/architecture.md">Architecture</a> ·
  <a href="docs/operations.md">Operations</a>
</p>

Your laptops, workstations and build boxes sit idle most of the day while tests queue up on one overloaded machine. Pitlane turns them into one pool. You send a test run from any checkout, uncommitted changes included. The run goes to whichever machine has room and executes in a fresh container from your project's own image. The log streams back to you, and you get the exit code your tests produced.

It works with any language and framework, because a project is just an image plus the commands you already run. It is built to be driven by AI agents as much as by people.

## Why Pitlane

- **Any stack.** Every job runs in a clean container from your image: Node, Python, Go, Rust, or anything with a shell. Services such as Postgres or Redis start next to it on a private network, and the tests start once they are ready.
- **No registry needed.** Point a project at a Dockerfile in its repository. The first machine that needs the image builds it, and every other machine loads it from your Pitlane server. It is rebuilt only when the Dockerfile, its context or the Pitlane release changes.
- **Capacity you already have.** Add a MacBook with one command and it starts taking work. When you close the lid, its jobs move to another machine. Nothing to reconfigure.
- **Packs work intelligently.** Pitlane measures what each test suite really uses in CPU, memory and time. It packs light and heavy jobs together, slips short jobs into gaps without delaying big ones, shares fairly between people and agents, and can pause background work when something urgent is waiting. On Linux it also watches each host's real free memory, so a machine busy with other work is not handed more than it can take.
- **Remote runs that feel local.** `pitlane run -- npm test` ships your work tree, streams the log live and exits with your tests' own exit code.
- **Agent-native.** Everything (running tests, reading logs, adding machines, changing config) is an MCP tool, a CLI command with `--json` and an HTTP endpoint, generated from one definition. Agents attach a title and description to each run, so you can see what they are working on.
- **A person signs off.** When an agent changes what people see, it attaches screenshots, a video or a preview link and asks for approval. You approve or request changes in the web UI, from your phone if you like, and the agent picks up your decision. No token can approve: only a person in the web UI.
- **Private by design.** One small server on your own network. Machines connect out to it and never need access to your git hosting or a registry. Code travels as git bundles through your Pitlane server. Releases are signed, and the installer and server refuse unsigned files.

## How it works

```mermaid
flowchart LR
  subgraph clients [You and your agents]
    CLI["pitlane run"]
    MCP["pitlane mcp"]
    UI["Web UI"]
  end
  subgraph server [pitlane serve]
    Q["Queue and scheduler"]
    G["Git and image relay"]
    E["Logs, events, approvals"]
  end
  subgraph machines [Your machines]
    A1["agent · build box"]
    A2["agent · MacBook"]
  end
  CLI -- "commit + job" --> server
  MCP --> server
  UI --> server
  A1 -- "pulls work that fits" --> server
  A2 -- "pulls work that fits" --> server
```

1. **Submit.** The CLI snapshots your work tree into a commit, uploads only what the server doesn't already have, and queues a job such as *project `web-app`, scope `unit`*.
2. **Schedule.** Each machine asks for work only when it has room. The server hands it the job that fits best, based on priority, learned cost, fair share, the host's free memory and whether that machine's caches are already warm for the project.
3. **Run.** The machine fetches the commit and the project image (building it if no machine has yet), starts any services, and runs your setup and command in a fresh container with CPU and memory limits.
4. **Report.** The log streams live to the CLI, the web UI and the event stream. If a machine disappears mid-run, its job is retried on another machine.

## Quickstart

**1. Start the server** on a Linux host your machines can reach. [Tailscale](https://tailscale.com) is the recommended network. Download the binary from a [release](https://github.com/sunamity/pitlane/releases), check its signature and checksum ([how](docs/operations.md#trust)), and start it:

```sh
pitlane serve --config /etc/pitlane/serve.yaml    # listen: tailscale · port: 7420
sudo GH_TOKEN="$(gh auth token)" pitlane release fetch   # the files the machine installer downloads
```

On first start it writes an admin token to `/var/lib/pitlane/admin.token`. For the systemd unit, the full `serve.yaml` and logging in from your own computer, see [operations](docs/operations.md).

**2. Describe your project.** A project is an image, optional setup steps, and named scopes, each with a command and a cost:

```yaml
project: web-app
image: node:22-bookworm           # or build: { context: ci } to build it from the repository
caches: { npm: /root/.npm }
setup:
  - npm ci
scopes:
  unit:
    command: npm test
    cost: { cpus: 2, memory: 4GiB }
  e2e:
    command: npx playwright test
    cost: { cpus: 4, memory: 8GiB }
    services:
      postgres:
        image: postgres:17
        env: { POSTGRES_PASSWORD: test }
        ready: { tcp: 5432 }     # the tests start once it accepts connections
  run:                            # pitlane run -- <any command>
    allow_command: true
    cost: { cpus: 2, memory: 4GiB }
```

```sh
pitlane project apply web-app.yaml --dry-run      # shows the diff
pitlane project apply web-app.yaml
```

**3. Add a machine.** `pitlane machine invite` prints a one-line installer for the new machine:

```sh
curl -fsSL http://pitlane.example.ts.net:7420/install.sh | PITLANE_JOIN_CODE=<code> sh -s -- \
  --server http://pitlane.example.ts.net:7420 --memory 16GiB
```

The installer:

- offers to install whatever is missing (Tailscale, OrbStack or Docker);
- downloads Pitlane from your server and checks it against the signed release;
- joins the machine and starts the agent at login.

Without a code, the machine asks to join and shows a verification code. Approve it under **Machines → Pending** in the web UI, or with `pitlane machine approve <code>` ([details](docs/operations.md#join-with-approval)).

**4. Run your tests** from any checkout:

```sh
pitlane run --project web-app --scope unit        # or put project: web-app in .pitlane.yml
pitlane run --project web-app -- npm test -- -t checkout   # any command, on the run scope
pitlane run --project web-app --scope e2e --title "Checkout v2: payment step" --description-file notes.md
```

## The web UI

Open `http://pitlane.example.ts.net:7420` and sign in with a token. Everything updates live.

- **Work:** pull requests and branches by stage (building, testing, failed, ready, merged, released), with checks, reviews and their jobs, synced with GitHub, plus the next release.
- **Queue:** running and queued jobs, why each one waits and when it is predicted to start, and live logs.
- **Approvals:** screenshots, videos and preview links agents attached, with **Approve** and **Request changes**. Built for a phone.
- **Agents:** agent sessions and the jobs each one ran.
- **Machines:** each machine's budget and its host's real CPU, memory and disk use, and **Add machine**.
- **Projects, Profiles, Settings, Tokens:** configuration with history and a YAML editor, learned cost against declared cost, and access.

The UI can do only what the signed-in token can. A `read` token sees every page with environment values hidden and offers no actions. To open it to people outside your tailnet, put it behind [Cloudflare Access](docs/operations.md#the-ui-through-a-tunnel-behind-cloudflare-access): everyone the Access policy admits can get read-only access, and the people you name get more. Press <kbd>⌘K</kbd> to jump anywhere.

## For AI agents

Give your agent the MCP server and a token with the `submit` scope:

```json
{
  "mcpServers": {
    "pitlane": {
      "command": "pitlane",
      "args": ["mcp"],
      "env": {
        "PITLANE_SERVER": "http://pitlane.example.ts.net:7420",
        "PITLANE_TOKEN": "<a submit-scoped token>",
        "PITLANE_AGENT": "coder"
      }
    }
  }
}
```

`jobs_run` snapshots a repository, runs a scope or a command, and returns the result with the tail of the log. Other tools let the agent wait for jobs, read logs, cancel, list machines and see what blocks a pull request (`work_list`). Every error comes back with a stable `code` and a `next` step the agent can act on.

When a change needs a person to look at it, the agent asks for approval and waits:

```sh
pitlane attach --project web-app --pr 42 --image after.png --variant dark --role after --caption "Invoice list"
pitlane request-approval --project web-app --pr 42 --summary "New invoice list layout" --wait
# exit 0 approved · 3 changes requested (the comment is printed) · 1 new commits since: ask again
```

Over MCP the same steps are `approvals_attach`, `approvals_request` and `approvals_wait`.

Pitlane does not depend on any agent platform. Integrations are small adapters built on labels and the event stream; see [adapters](docs/adapters.md). Agents should start at [llms.txt](llms.txt).

## Everyday commands

| | |
| --- | --- |
| `pitlane run [--scope S] [-- cmd]` | Run tests from this checkout and exit with their exit code |
| `pitlane jobs` · `pitlane logs -f JOB` | What's running and queued, and why each job waits |
| `pitlane cancel JOB` · `pitlane prioritize JOB` | Steer the queue |
| `pitlane work` · `pitlane approvals` | Pull requests by stage, and approvals waiting for a person |
| `pitlane agents` | Agent sessions and their recent jobs |
| `pitlane machines` · `pitlane machine invite` | Capacity and host use, and adding more of it |
| `pitlane profiles` · `pitlane images` | Learned cost per scope, and the images machines built |
| `pitlane doctor` | Health checks, each failure with the fix |

`pitlane run` and `pitlane wait` exit with your tests' own code. Otherwise: `130` cancelled, `3` not taken, `4` lost, `2` error. Details: `pitlane help exit-codes`. Every command that prints data takes `--json`.

## Documentation

- [Architecture](docs/architecture.md): jobs, scheduling, execution, images, work, approvals, security
- [Operations](docs/operations.md): server install, releases and signatures, adding machines, networking, the web UI, upgrades, backups
- [Adapters](docs/adapters.md): HTTP API, events, error codes, integration recipes
- [MCP](docs/mcp.md): client setup, tools and token scopes
- [Examples](examples): project specs for Node, Python and Go, one built from its repository, and a project image

## Development

```sh
go vet ./... && go test -race ./...    # Docker tests skip unless PITLANE_TEST_DOCKER_HOST is set
DOCKER_HOST=unix:///path/to/dedicated.sock test/e2e/e2e.sh   # server + agent + Docker, end to end
make ui                                # rebuilds the embedded web UI (web/dist, committed)
```

Run Docker tests against a dedicated daemon (for example a docker-in-docker container), never a shared engine: they create and remove containers, networks and volumes.

Pitlane is written in Go and ships as one binary: server, agent, CLI, MCP server and web UI.

## License

[MIT](LICENSE)
