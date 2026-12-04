# Operating Pitlane

One `pitlane serve` per team, on a Linux host in your tailnet. Any number of machines (laptops, workstations, Linux boxes) run `pitlane agent` and pull jobs from it. Placeholders: server `pitlane.example.ts.net`, machine `my-macbook`.

## 1. Install the server

Requirements: Linux (amd64 or arm64), `git`, Tailscale signed in to your tailnet. The server listens only on its tailnet address and on loopback.

```sh
# binary (or build it: go build -o pitlane ./cmd/pitlane)
gh release download --repo sunamity/pitlane --pattern 'pitlane-linux-amd64' --pattern SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS
sudo install -m 0755 pitlane-linux-amd64 /usr/local/bin/pitlane
sudo apt-get install -y git

sudo useradd --system --home-dir /var/lib/pitlane --shell /usr/sbin/nologin pitlane
sudo mkdir -p /etc/pitlane
sudo tee /etc/pitlane/serve.yaml >/dev/null <<'EOF'
listen: tailscale            # this host's tailnet IPv4; or an explicit tailnet IP, or 127.0.0.1 for a trial
port: 7420
data_dir: /var/lib/pitlane
public_url: http://pitlane.example.ts.net:7420   # optional; shown in invites
EOF
```

`/etc/systemd/system/pitlane.service`:

```ini
[Unit]
Description=Pitlane server
Wants=network-online.target
After=network-online.target tailscaled.service

[Service]
User=pitlane
Group=pitlane
ExecStart=/usr/local/bin/pitlane serve --config /etc/pitlane/serve.yaml
Restart=on-failure
RestartSec=3
StateDirectory=pitlane
StateDirectoryMode=0750
RuntimeDirectory=pitlane
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now pitlane
journalctl -u pitlane -f            # first start logs where the admin token was written
```

Everything else (projects, settings, tokens, machines) is data managed through the API. Only `serve.yaml` and the data directory live on disk.

## 2. Bootstrap and log in

The first start creates `/var/lib/pitlane/admin.token` (mode 0600). On the server host itself, the CLI uses it automatically when no other server is configured: `sudo pitlane doctor`.

From your own computer:

```sh
pitlane login --server http://pitlane.example.ts.net:7420 \
  --token "$(ssh pitlane.example.ts.net sudo cat /var/lib/pitlane/admin.token)"
pitlane token create my-admin --scope admin     # a personal admin token; the secret is shown once
pitlane login --server http://pitlane.example.ts.net:7420 --token <that secret>
pitlane doctor
```

`login` stores the server and token in `~/.config/pitlane/config.yaml` (0600). Create `submit` tokens for coding agents and `operate` tokens for operators ([mcp.md](mcp.md#token-scopes-per-agent-role)).

## 3. Add a project

A project is a container image plus named scopes (command and cost). See [`examples/projects/`](../examples/projects) and the `ProjectSpec` type in `internal/api/types.go`.

```sh
pitlane project apply examples/projects/node.yaml --dry-run   # validates and shows the diff
pitlane project apply examples/projects/node.yaml
pitlane project history web-app
pitlane project rollback web-app --version 1                  # re-applies v1 as a new version
pitlane settings set --limit full=1                           # at most one `class: full` job anywhere
```

Queued jobs keep the spec they were submitted with; a new version affects only new jobs. A repository can carry `.pitlane.yml` with `project: <name>` so that `pitlane run` there needs no `--project`.

## 4. Add a machine (macOS laptop)

Prerequisites on the laptop:

- Tailscale, signed in to the same tailnet: `tailscale status` lists the server.
- OrbStack or Docker Desktop, running and set to start at login. Give its VM at least the memory you will budget for Pitlane.
- Registry access for private images: `docker login ghcr.io` with a token that can read packages. The agent pulls through the Docker engine and falls back to the `docker` CLI, so credential helpers work. The helper image `ghcr.io/sunamity/pitlane-base` needs this too if the package is private.

```sh
# on your computer (admin token)
pitlane machine invite --ttl 1h --label mac          # prints a one-time code

# on the laptop
gh release download --repo sunamity/pitlane --pattern 'pitlane-darwin-arm64' --pattern SHA256SUMS
shasum -a 256 --ignore-missing -c SHA256SUMS
sudo install -m 0755 pitlane-darwin-arm64 /usr/local/bin/pitlane   # browser download? xattr -d com.apple.quarantine first
pitlane machine join --server http://pitlane.example.ts.net:7420 --code <code> \
  --name my-macbook --cpus 6 --memory 16GiB --label mac
pitlane doctor
```

`machine join` exchanges the code for a machine token and writes `~/.config/pitlane/agent.yaml`. It then installs and loads a LaunchAgent (`~/Library/LaunchAgents/dev.pitlane.agent.plist`) that runs `pitlane agent` at login and restarts it if it exits. Logs: `~/Library/Logs/pitlane-agent.log`. Pass `--no-service` to skip the LaunchAgent and run `pitlane agent` yourself.

- **Budget** (`--cpus`, `--memory`) is what Pitlane may use at once, not what the laptop has. Leave room for yourself. Jobs only start when their cost fits the free budget.
- **Labels.** The agent adds `linux` and the container architecture (`arm64` or `amd64`), because jobs run in Linux containers. Add your own (`--label mac`, `--label gpu`) for scopes with `requires`.
- **Sleep and network loss** stop the heartbeat. After the lease TTL (default 30 s), the job is requeued on another machine; after `max_attempts` (default 2) it is `lost`. The cut-off machine kills the job itself once it has gone a full TTL without a successful heartbeat, and a removed machine kills its jobs at its next heartbeat, so the same job does not keep running in two places.
- **`agent.yaml`** also holds `helper_image` (default `ghcr.io/sunamity/pitlane-base:latest`; pin a version tag for reproducible fleets), `docker_host`, `work_dir`, `pids_limit` (processes per container, default 4096), `volume_retention` (default `14d`) and `install_id`. Restart the agent after editing it.
- **`install_id`** is generated by `machine join` (kept when you join again on the same machine) and labels everything the agent creates (`dev.pitlane.install`). The agent only lists and removes containers, networks and volumes carrying both its name and this id. Containers or volumes from an agent version before install ids have no such label: Pitlane leaves them alone; remove them yourself once (`docker volume ls --filter label=dev.pitlane.agent=<name>`).
- **Containers are hardened**: no `mount`, no device nodes, no raw sockets, `no-new-privileges` (so `sudo` in a job does not work) and at most `pids_limit` processes. Images that need more than `CHOWN DAC_OVERRIDE FOWNER SETUID SETGID KILL NET_BIND_SERVICE` will fail; run such steps at image build time.
- **Network.** Jobs run on a Docker bridge network and can reach the LAN, the tailnet and the Pitlane server, like any process on the machine. If jobs must not reach those, firewall the machine or the runtime's bridge network (e.g. drop traffic from the Docker bridge subnet to the tailnet and LAN ranges, allowing only what tests need). An isolated job network with egress control is not built yet.

A Linux machine joins the same way. `machine join` installs a systemd unit `pitlane-agent.service`: a system unit when run as root, a user unit otherwise. For a user unit, run `loginctl enable-linger $USER` so it runs without a login session.

## 5. Drain, pause, remove

```sh
pitlane machines                    # state, free capacity, running jobs
pitlane machine drain my-macbook    # finish running jobs, take no new ones
pitlane machine pause my-macbook    # the same effect, for a short break
pitlane machine resume my-macbook
pitlane machine remove my-macbook   # forget it and revoke its token; its running jobs are requeued
```

To retire a machine: drain it, wait until `pitlane machines` shows no jobs on it, `remove` it, then on the machine run `pitlane machine leave`. This stops and removes the LaunchAgent or systemd unit and the agent config. Docker volumes (git mirrors and caches) stay; remove them with `docker volume ls -q --filter label=dev.pitlane.agent=my-macbook | xargs docker volume rm`.

## 6. Upgrade

- **Server:** install the new binary and `sudo systemctl restart pitlane`. Agents retry with backoff. A restart shorter than the lease TTL goes unnoticed by running jobs; a longer one requeues them.
- **Machines:** drain, replace the binary, restart the agent, resume:
  - macOS: `launchctl kickstart -k gui/$(id -u)/dev.pitlane.agent`
  - Linux: `sudo systemctl restart pitlane-agent` (or `systemctl --user restart pitlane-agent`)

  On start the agent removes containers, networks and workspace volumes left over from jobs it no longer holds. If you pin `helper_image`, move it to the matching `ghcr.io/sunamity/pitlane-base:<version>`.
- Check with `pitlane version` and `pitlane machines` (each machine's `version`).

## 7. Backup and restore

All state lives in `data_dir` (`/var/lib/pitlane`):

| Path | Contents |
| --- | --- |
| `pitlane.db` (+ `-wal`, `-shm`) | jobs, projects and versions, settings, machines, tokens (hashed), events |
| `git/` | one bare mirror per project; snapshot commits of dirty work trees exist only here |
| `logs/` | job logs |
| `admin.token` | the bootstrap admin secret |

Online backup (safe while the server runs; SQLite's backup API respects WAL):

```sh
sudo install -d -o pitlane -m 0750 /var/backups/pitlane
sudo -u pitlane sqlite3 /var/lib/pitlane/pitlane.db ".backup '/var/backups/pitlane/pitlane.db'"
sudo tar -C /var/lib/pitlane -czf /var/backups/pitlane/files.tgz git logs admin.token
```

Offline backup: `systemctl stop pitlane`, copy the whole `data_dir`, `systemctl start pitlane`.

Restore: stop the server, put the files back in `data_dir` (owned by `pitlane`), and start it. Machines keep working: their tokens are in the database.

## 8. Disk use

What grows, and what bounds it (settings via `pitlane settings`, agent fields in `agent.yaml`):

- **Job logs** (`logs/`): at most `log_max` per job (setting, default `32MiB`, all attempts together). The server keeps the first `log_max` bytes, then writes one `[pitlane] log truncated at N bytes` line and drops the rest of the job's output; its own lines (requeued, passed, …) still follow. Write long reports to `$PITLANE_OUT` instead, which has its own cap (`outputs_max`).
- **Finished jobs** (database rows with their outputs, and their log files): kept for `retention` (setting, default `30d`; `0` keeps everything). Once an hour the server deletes jobs that ended longer ago and logs one summary line. Queued and running jobs are never deleted. Events (the audit log) are kept.
- **Git mirrors** (`git/`): in the same pass, the server drops a mirror's record of every commit that no stored job uses and that nobody has uploaded, negotiated or submitted within `retention`, then runs `git gc --prune=now` on that mirror (only on Pitlane's own mirrors, only when it dropped something). Ancestors of kept commits stay.
- **Machines:** each agent keeps a git mirror volume per project (`pitlane-git-<project>`) and the project's cache volumes. It removes those no job has used for `volume_retention` (agent config, default `14d`; `0` keeps them), checking hourly while it runs no job, and at start. When each was last used is kept in `volumes.json` in the agent's `work_dir`. It only considers volumes labelled with its own name and `install_id` and `dev.pitlane.mirror=1` or `dev.pitlane.cache=1`; images and anything else are left to you.

## 9. Troubleshooting

Start with `pitlane doctor`: on the server it checks the database, disk space, git, projects, online machines and the clock. On a machine it also checks the agent config, the Docker socket and Tailscale. Every failing check prints a `next` step.

| Symptom | Check | Usual fix |
| --- | --- | --- |
| Job stays `queued` | `pitlane machines`: is any machine online and `active`, with enough `free_cpus`/`free_memory` and the labels in the scope's `requires`? `pitlane settings`: is a class limit reached? | Resume or add a machine, lower the scope's cost, raise the budget, add the label |
| Machine shows offline | On it: `pitlane doctor`, the agent log, `tailscale status`, `docker info` | Start OrbStack/Docker, sign in to Tailscale, restart the agent |
| Job `error` with a pull reason | `docker pull <image>` on that machine | `docker login`; publish the image for the machine's architecture (`linux/arm64` on Apple silicon) |
| Job requeued or `lost` | The job log has `[pitlane] … lost the lease; requeued` | The machine slept or lost the network; raise `max_attempts` or keep it awake |
| Log ends in `[pitlane] log truncated` | The job printed more than `log_max` | Print less, write reports to `$PITLANE_OUT`, or raise `log_max` |
| `forbidden` | `pitlane tokens` | Use a token with the right scope |
| `commit_missing` from an adapter | | Upload first (`git.negotiate` + `git.upload`), or use `pitlane submit --snapshot`/`--commit` |
| Server does not start | `journalctl -u pitlane` | `listen` must be a tailnet or loopback address; Tailscale must be up (`tailscale ip -4`) |
| Leftover containers | `docker ps -a --filter label=dev.pitlane.agent=<machine>` | Restart the agent; it sweeps everything it no longer holds |

Logs: server `journalctl -u pitlane`; agent `~/Library/Logs/pitlane-agent.log` (macOS) or `journalctl -u pitlane-agent` (Linux); a job `pitlane logs <job> -f`; state changes `pitlane events -f`.
