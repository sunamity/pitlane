# Pitlane

Pitlane is a self-hosted control plane for test runs. You point it at your machines (laptops, workstations, Linux boxes in your tailnet) and it runs jobs on whichever one has free capacity, each in a fresh container from your project's own image. It knows jobs, machines and results, but no languages or frameworks: a project is an image plus named scopes, each with a command and a cost in CPUs and memory. Machines pull work when they have room, so adding or closing a laptop adds or removes capacity with no reconfiguration.

It is built for AI agents as much as for people. Every operation, setup included, exists as an HTTP endpoint, an MCP tool (`pitlane mcp`) and a CLI command with `--json`, all generated from one table. `pitlane run` ships your dirty work tree, streams the log and exits with the test's own exit code, so a remote run behaves like a local one. Integrations with other tools are small adapters written against the published contract ([docs/adapters.md](docs/adapters.md)).

## Quickstart

**1. Server** (a Linux host in your tailnet; for a local trial use `listen: 127.0.0.1`):

```sh
go build -o /usr/local/bin/pitlane ./cmd/pitlane     # or download a release binary
cat > serve.yaml <<'EOF'
listen: tailscale
port: 7420
data_dir: /var/lib/pitlane
EOF
pitlane serve --config serve.yaml                    # writes /var/lib/pitlane/admin.token on first start
```

For a systemd unit, backups and upgrades, see [docs/operations.md](docs/operations.md).

**2. Log in and add a project:**

```sh
pitlane login --server http://pitlane.example.ts.net:7420 --token "$(sudo cat /var/lib/pitlane/admin.token)"
pitlane project apply examples/projects/node.yaml    # adapt: image, setup, scopes and costs
```

Or use the web UI: open `http://<server>:7420/` and log in with a token (the admin token, or one from `pitlane token create`). It shows the work in flight (pull requests and branches by stage, synced with GitHub, with the next release), the queue with each job's title, why queued jobs wait and when they are predicted to start, live job logs, agent sessions, machines (with **Add machine**), projects with their history and a YAML editor, learned costs, events, settings, tokens and usage. The actions it offers follow the token's scope. Press <kbd>⌘K</kbd> to jump anywhere.

Give the jobs you submit a title and a description, so people can see what is being tested and why:

```sh
pitlane run --project web-app --title "Add VAT export to invoices" \
  --description-file why.md -- npm test
```

**3. Add a machine.** On the server, put the release binaries where the installer finds them, once per version: `sudo GH_TOKEN="$(gh auth token)" pitlane release fetch`. Then:

```sh
pitlane machine invite                               # prints the one-line install command
# on the machine (a Mac or Linux box that reaches the server over Tailscale):
curl -fsSL http://pitlane.example.ts.net:7420/install.sh | PITLANE_JOIN_CODE=<code> sh -s -- \
  --server http://pitlane.example.ts.net:7420 --name mbp-alice --memory 16GiB
pitlane machines
```

Without `PITLANE_JOIN_CODE` the machine asks to join instead and shows a verification code; approve it with `pitlane machine approve <code>` (see [Join with approval](docs/operations.md#join-with-approval)). The installer asks before installing what is missing (Tailscale, OrbStack or Docker), downloads pitlane from the server, joins and starts the agent service. A machine in another tailnet first accepts a Tailscale share of the server machine. See [docs/operations.md](docs/operations.md#4-network-one-tailnet-or-a-shared-node).

**4. Run tests** from any checkout of the project, dirty work tree included:

```sh
pitlane run --project web-app --scope unit           # streams the log, exits with the test's exit code
pitlane run --project web-app -- npm test -- -t login   # any command, on a scope with allow_command
```

Exit codes: the job's own code when it ran; 130 cancelled; 3 not taken; 4 lost; 2 usage or server error, or a job that ended in `error` (`pitlane help exit-codes`).

## For agents

- Start at [llms.txt](llms.txt).
- MCP: add `pitlane mcp` to your client and use `jobs_run` ([docs/mcp.md](docs/mcp.md)).
- The machine-readable contract: `pitlane schema`.

## Documentation

- [docs/architecture.md](docs/architecture.md): design
- [docs/operations.md](docs/operations.md): install, machines, upgrade, backup, troubleshooting
- [docs/adapters.md](docs/adapters.md): HTTP, events, error codes, labels, integration recipes
- [docs/mcp.md](docs/mcp.md): MCP client setup and token scopes
- [examples/](examples): project specs and a project image

## Development

```sh
go vet ./... && go test -race ./...    # Docker tests skip unless PITLANE_TEST_DOCKER_HOST is set
DOCKER_HOST=unix:///path/to/dedicated.sock test/e2e/e2e.sh   # server + agent + Docker end to end
docker build -t pitlane-base:dev .
```

Run Docker tests against a dedicated daemon (for example a docker-in-docker container), never a shared
engine: they create and remove containers, networks and volumes.

