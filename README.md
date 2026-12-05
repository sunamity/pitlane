<p align="center">
  <img src="docs/assets/logo.svg" width="72" height="72" alt="">
</p>

<h1 align="center">Pitlane</h1>

<p align="center">
  <strong>Run your test suites on every machine you already own.</strong><br>
  A self-hosted test runner for teams and their AI agents.
</p>

Pitlane pools your laptops, workstations and build boxes. A run from any checkout, uncommitted changes included, goes to a machine with free capacity and runs in a fresh container from your project's image. The log streams back, and the command exits with your tests' exit code.

- **Any stack:** a project is an image plus the commands you already run, with services like Postgres alongside.
- **No registry:** machines build the image from your repository and share it through the server.
- **Smart scheduling:** uses learned costs, packing, fair share, preemption and each host's free memory.
- **Agent-native:** every operation is an MCP tool, a CLI command with `--json` and an HTTP endpoint.
- **Approvals:** agents attach screenshots, and a person approves in the web UI.
- **Private:** one server in your tailnet. Machines need no git or registry access. Releases are signed.

## Quickstart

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

A project spec:

```yaml
project: web-app
image: node:22-bookworm          # or build: { context: ci }
caches: { npm: /root/.npm }
setup: [npm ci]
scopes:
  unit:
    command: npm test
    cost: { cpus: 2, memory: 4GiB }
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

[Architecture](docs/architecture.md) · [Operations](docs/operations.md) · [Adapters](docs/adapters.md) · [MCP](docs/mcp.md) · `pitlane help`

## Development

```sh
go vet ./... && go test -race ./...    # Docker tests need PITLANE_TEST_DOCKER_HOST (a dedicated daemon)
make ui                                # rebuild the embedded web UI
```

[MIT](LICENSE)
