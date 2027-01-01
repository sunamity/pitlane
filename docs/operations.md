# Operating Pitlane

One `pitlane serve` per team, on a Linux host that machines can reach over the internet (its public TLS listener) or over a tailnet. Any number of machines (laptops, workstations, Linux boxes) run `pitlane agent` and pull jobs from it: they only connect out, so they need no open port. Placeholders: server `https://pitlane.example.com` (or `https://203.0.113.7`; on a tailnet `http://pitlane.example.ts.net:7420`), machine `mbp-alice`.

## 1. Install the server

Requirements: Linux (amd64 or arm64), `git`, and `gh` signed in to GitHub for the release files (or copy them by hand). Machines reach the server over its public TLS listener (serve.yaml `tls`, §4), with port 443 open on the server; or over a tailnet, with Tailscale signed in on the server and every machine. Plain http is served only on loopback and tailnet addresses.

```sh
# binary (or build it: go build -o pitlane ./cmd/pitlane)
gh release download --repo sunamity/pitlane --pattern 'pitlane-linux-amd64' --pattern 'SHA256SUMS*'
# the release signature first (allowed_signers: see "Trust" below), then the checksum
ssh-keygen -Y verify -f allowed_signers -I pitlane-release -n pitlane-release -s SHA256SUMS.sig <SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS
sudo install -m 0755 pitlane-linux-amd64 /usr/local/bin/pitlane
sudo apt-get install -y git

sudo useradd --system --home-dir /var/lib/pitlane --shell /usr/sbin/nologin pitlane
sudo mkdir -p /etc/pitlane
sudo tee /etc/pitlane/serve.yaml >/dev/null <<'EOF'
listen: 127.0.0.1            # plain http on loopback only (the CLI on this host); listen: tailscale keeps the tailnet address too
port: 7420
data_dir: /var/lib/pitlane
public_url: https://pitlane.example.com   # the URL machines use in invites and install commands
tls:                         # the public listener (§4); leave it out to serve on a tailnet only (listen: tailscale)
  self_signed: true          # or acme: {domains: [pitlane.example.com], email: you@example.com}, or cert_file and key_file
# downloads_dir: /var/lib/pitlane/downloads      # default <data_dir>/downloads: binaries for the installer
# release_repo: owner/name                       # default: the repository the binary was released from
# release_keep: 3                                # releases kept in downloads_dir/<version>/ for machines not yet upgraded
# github_token_file: /etc/pitlane/github.token   # the Work view's GitHub token (§6, "GitHub for the Work view")
# github_write_token_file: /etc/pitlane/github-write.token   # optional: post approval decisions on pull requests
EOF
```

`/etc/systemd/system/pitlane.service`:

```ini
[Unit]
Description=Pitlane server
Wants=network-online.target
After=network-online.target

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
# The public listener on port 443 without root:
AmbientCapabilities=CAP_NET_BIND_SERVICE

[Install]
WantedBy=multi-user.target
```

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now pitlane
journalctl -u pitlane -f            # first start logs where the admin token was written
```

Invites and install commands carry `public_url` (required with `tls`). Without it, they carry `http://<tailnet address>:<port>` when the server listens on a tailnet address (`listen: tailscale` or a tailnet IP). Only a loopback-only server (`listen: 127.0.0.1`) falls back to the address the invite request came in on, and the invite warns that other machines cannot reach it. Set `public_url` for a MagicDNS name.

**Binaries and the base image for machines.** The server hands out the installer (`GET /install.sh`), the pitlane binaries (`GET /dl/pitlane-<os>-<arch>`), the base image (`GET /dl/pitlane-base-linux-<arch>.tar`, a `docker save` tar the agent loads), the macOS menu bar app (`GET /dl/pitlane-macos-app.zip`, [macos-app.md](macos-app.md)), `GET /dl/SHA256SUMS` and `GET /dl/SHA256SUMS.sig` to anything that reaches it, so a machine needs no GitHub access and no container registry. Fetch the release files once per server version, with your own `gh` login:

```sh
sudo GH_TOKEN="$(gh auth token)" pitlane release fetch      # this binary's version; --version vX.Y.Z for another
sudo pitlane doctor                                         # "downloads: installer binaries in …"
```

`release fetch` downloads `pitlane-{darwin,linux}-{arm64,amd64}`, `pitlane-base-linux-{amd64,arm64}.tar`, `pitlane-macos-app.zip`, `install.sh`, `SHA256SUMS` and `SHA256SUMS.sig`, checks the signature of `SHA256SUMS` with the release key built into the binary and each file against `SHA256SUMS`, and only then moves them into `downloads_dir/<version>/` and links each into `downloads_dir` itself (readable by the `pitlane` user), where the names above serve the current release. An unsigned or badly signed release is refused. Earlier releases stay in their own directories, so a machine not yet upgraded still loads its own base image (`GET /dl/<version>/<file>`, the same names); `release fetch` keeps the newest `release_keep` (serve.yaml, default 3, at least 2; `--keep N` for one run) and removes older ones, but never the new release, the one current until then, or the release of the `pitlane` binary that runs it (the server's own on the server host), however many fetches came without a restart. `GET /install.sh` then serves that release's installer, which matches the binaries next to it; without one it serves the installer built into the server binary. The macOS app is optional: releases before it have none, and `release fetch` takes such a release without it (and removes an older copy, which the new `SHA256SUMS` does not vouch for); the installer then skips the app. Without `gh`, copy those ten release files into `downloads_dir` yourself. Only these ten names are served, under `/dl/` and `/dl/<release tag>/`: no listing, no other file of the data directory. The two base image tars take about 150 MiB per release; the kept releases share no space with each other, but the current one's files are hard links into its directory.

### Trust

Release files are signed. The release workflow signs `SHA256SUMS` with the release key (an OpenSSH ed25519 key, namespace `pitlane-release`) and attaches the signature as `SHA256SUMS.sig`. Its private half exists only as a GitHub Actions secret.

- **Trust root:** the public key, built into the pitlane binary (`internal/build.ReleaseSigningKey`) and into the installer (`RELEASE_KEY` in `install.sh`). A test keeps the two, and the copy below, equal.

  ```
  pitlane-release ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIIjgmaXJsizk8HaCJYmZTwVkPW4t1928DCGf3a6dKXKv pitlane-release
  ```

  Saved as `allowed_signers`, this line checks any release by hand: `ssh-keygen -Y verify -f allowed_signers -I pitlane-release -n pitlane-release -s SHA256SUMS.sig <SHA256SUMS`, then `sha256sum --ignore-missing -c SHA256SUMS`.
- **What checks it:** `pitlane release fetch` (in Go, no `ssh-keygen` needed) before it moves any file, the agent before it loads the base image it downloads from the server, and the installer (with `ssh-keygen -Y verify`, part of OpenSSH on macOS and Linux) before it compares the binary's checksum. Both refuse a missing or invalid signature. `install.sh --insecure-skip-signature` exists for development builds only and warns loudly; the binary is then only as trustworthy as the server.
- **The installer script itself** comes from where you fetch it. `curl … <server>/install.sh | sh` trusts the server for the script (it then checks the binaries against the release key it carries). `gh release download … -p install.sh` gets the script from the GitHub release. To check a downloaded copy against the signed release before running it: `curl -fsSL -o install.sh <server>/install.sh && sh install.sh --verify-only --server <server>`. That check runs inside the script it checks, so for an independent check verify `SHA256SUMS` by hand as above and compare `sha256sum install.sh`.
- **Key rotation:** make a new key (`ssh-keygen -t ed25519 -C pitlane-release`), put its private half into the `PITLANE_RELEASE_SIGNING_KEY` secret, and replace the public key in `internal/build`, `install.sh` and this page in one commit. The next release is signed with the new key and carries it. Installers and binaries from before keep trusting the old key, so they refuse the new release's files: upgrade the server binary first (`release fetch` of the new version with the new binary), then machines get the new installer from the server.

Everything else (projects, settings, tokens, machines) is data managed through the API. Only `serve.yaml` and the data directory live on disk.

## 2. Bootstrap and log in

The first start creates `<data_dir>/admin.token` (mode 0600). On the server host itself, the CLI uses it automatically when no other server is configured (no `--server`, `PITLANE_SERVER` or `login`): it reads `/etc/pitlane/serve.yaml` for `data_dir` and the port, and talks to `http://127.0.0.1:<port>`. A server on a tailnet address also listens there, on loopback. So `sudo pitlane doctor` works on the server host.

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

A project is a container image plus named scopes (command and cost). The image is either pulled (`image:`) or built by the machines from the repository (`build:`, below). See [`examples/projects/`](../examples/projects) and the `ProjectSpec` type in `internal/api/types.go`.

```sh
pitlane project apply examples/projects/node.yaml --dry-run   # validates and shows the diff
pitlane project apply examples/projects/node.yaml
pitlane project history web-app
pitlane project rollback web-app --version 1                  # re-applies v1 as a new version
pitlane settings set --limit full=1                           # at most one `class: full` job on each machine
pitlane machine budget big-box --limit full=2                 # this machine alone: two (0: never; full= removes it)
```

A class limit set on one machine (`pitlane machine budget NAME --limit class=N`, `limits` in `machines.set_budget`) stands in for the settings limit on that machine: higher or lower, and `0` keeps the class off it. A class the settings hold (`0`) stays held everywhere. `--reset` clears these limits with the budget. Lowering one leaves running jobs alone. A job that no machine of yours may take because of such a limit counts as an overflow job at once, so a cloud worker can run it. `pitlane machines` shows a machine's own limits in BUDGET.

**A second job of a class on a quiet host.** To let one machine run a second full suite while it has nothing else to do, without raising its limit for busy hours:

```sh
pitlane settings set --quiet-extra 'class=full machines=hukot max=2 load1_below=8 host_free_after=10GiB'
pitlane settings set --quiet-extra off                        # back to the class limit alone
```

With `full=1`, hukot then starts a second full only while all of these hold. Its latest host stats are under a minute old, load1 is below 8, and its host would still have 10 GiB free with the new job's memory taken. Memory is counted as for `respect_host_memory`, whether that is on or off. A third full never starts. The first full, other classes and other machines are unaffected, and cloud workers never take an extra. `machines` is comma-separated; `host_free_after` defaults to 0. `pitlane settings` shows the rule as `quiet_extra:` in the same form, and `quiet_extra` in `settings.get`/`settings.put` holds the same fields (`class`, `machines`, `max`, `load1_below`, `host_free_after`).

A second full that waits says why, e.g. `hukot runs 1 full and its host is not quiet (load 12.3)` or `hukot runs 1 full and has no recent host stats`. It waits without a predicted start and never preempts or reserves anything for itself (architecture §3, Quiet extra).

Queued jobs keep the spec they were submitted with; a new version affects only new jobs. A repository can carry `.pitlane.yml` with `project: <name>` so that `pitlane run` there needs no `--project`.

### Share build caches between machines

A machine new to a project starts with empty cache volumes. Declare a **synced** subdirectory on a shared cache and the machines share what is in it through the server (architecture §4, [Synced caches](architecture.md#synced-caches)):

```yaml
caches:
  turbo: { path: /cache/turbo, sync: shared }   # only /cache/turbo/shared is synced
```

The synced directory must hold content-addressed files (a name is never rewritten with other contents): Turborepo's `<hash>.tar.zst` and metadata, sccache, a Bazel disk cache. A job pulls what its volume lacks before it starts and pushes its new entries after it **passed**, so the job decides what is shared: have a passing run copy the entries it wants to share into the synced directory, for example `cp -n .turbo/cache/* /cache/turbo/shared/` at the end of the full suite, and point the tool at a local directory (`TURBO_CACHE_DIR=/cache/turbo/local`) so unfinished work never lands there. Failed jobs push nothing, and a failed pull or push only logs a line (`cache turbo: pull stopped, the job runs colder`) and never fails a job. `pitlane caches` shows what the server holds per project; `cache_sync_max` (default `20GiB`) and `cache_entry_max` (default `1GiB`) bound it.

### Restore prepared state from a snapshot

When every job spends minutes building the same state (migrating and seeding a database, building the app under test), let trusted jobs keep it as a **snapshot** and the others restore it (architecture §4, [Snapshots](architecture.md#snapshots)):

1. Declare the cache and which scopes use it:

   ```yaml
   snapshots: { name: e2e }      # trusted_ref: main, entry_max: 512MiB, keep: 2, ttl: 24h by default
   scopes:
     e2e: { command: ./ci/e2e.sh, snapshots: write }
   ```

   With `vcs`, writers are jobs whose commit the VCS reports on `trusted_ref` (default: `vcs.default_branch`, else `main`) and that add no `env` or `command` of their own. Without `vcs`, nothing writes until someone primes it (step 3).
2. In the job, compute a key: the SHA-256 (64 lowercase hex digits) of everything the state depends on, `PITLANE_IMAGE_DIGEST` and the platform included. Then:

   ```sh
   if [ -f "$PITLANE_SNAPSHOT_READ/$key.tar" ]; then
     restore "$PITLANE_SNAPSHOT_READ/$key.tar"           # read-only; copy what must change
   else
     build_state
     if [ -n "${PITLANE_SNAPSHOT_WRITE:-}" ]; then       # set only for the trusted producer
       capture > "$PITLANE_SNAPSHOT_WRITE/.tmp-$key" && mv "$PITLANE_SNAPSHOT_WRITE/.tmp-$key" "$PITLANE_SNAPSHOT_WRITE/$key.tar"
     fi
   fi
   ```

   Treat a failed restore like a miss and build the state. The server publishes the entry only after the job, and for shards the whole group, passed; a key that is published already stays as it is.
3. The first entry comes from the next trusted job (e.g. the run after a merge to `main`). To make one now: `pitlane run --project P --scope e2e --snapshot-prime` from a commit on the trusted ref, with a token of operate scope. Each platform (`linux/amd64`, `linux/arm64`) needs its own producer, and a key that includes the date needs one every day.

The job log says what happened: `snapshots: 2 entries for linux/amd64, up to date`, `snapshots: read only: the commit is not on main`, `snapshots: this job may write snapshots (commit on main)`, `snapshots: uploaded 1 candidate(s) (310MiB) …`. `pitlane snapshots [--project P]` lists what the server holds and what waits for its gate; `pitlane snapshots delete --project P [--platform linux/amd64] [--key K]` removes bad or stale entries (machines drop them at their next job). An entry over `entry_max` is skipped with a log line: raise `entry_max` (at most `16GiB`) or make the state smaller.

### From `image` to `build`

With `build`, the machines build the project's image from its own repository and share it through the server: no registry, no registry tokens anywhere ([architecture §4, Images](architecture.md#images-built-from-the-repository)).

1. Commit a Dockerfile, e.g. `ci/Dockerfile`. Start it from the machine's base image:

   ```dockerfile
   ARG PITLANE_BASE=pitlane-base
   FROM ${PITLANE_BASE}
   RUN apt-get update && apt-get install -y --no-install-recommends make && rm -rf /var/lib/apt/lists/*
   ```

   Every build gets `PITLANE_BASE` (and `BASE`, unless the project sets it) set to the machine's base image, which is never pulled, so `FROM ${BASE}` with a registry default works too. `FROM node:22` and other public images are pulled as usual. Builds use Docker's classic builder: no `RUN --mount`, heredocs or `# syntax=` lines.
2. In the project, replace `image: …` with `build: { context: ci }` (`dockerfile:` defaults to `<context>/Dockerfile`; `args:` are build args and **not secret**: anyone who can read the project sees them, and they stay in the image's history). A scope may override it with its own `image` or `build`, and services may `build` too. An `image:` may not name `pitlane-base` or `pitlane.local/…`: build on the base instead.
   Who builds: a machine on the default base of its release (machines with their own `helper_image`, or of another release, load what others build); on Linux only under `cgroup_parent` (§5, memory cap) or with `allow_unbounded_builds`; and, when the setting `build_labels` lists labels, only machines with all of them.
3. `pitlane project apply`, then submit as before. The first job builds the image (`[pitlane] build:` lines in its log, its own `build_timeout`); `pitlane images` and the project page show it per platform.

The image is keyed by the context's content, the Dockerfile, the args and the base image: a commit that leaves `ci/` alone reuses it; an upgraded Pitlane release builds it again on the new base.

### Import from Linear

`pitlane issue import linear` copies a Linear team's issues into a project's issues (architecture §12), keeping their numbers: Linear's `WEB-12` becomes Pitlane's `WEB-12`. So the project's issue key must be the team's key, `issues: { key: WEB }` in the project spec: the importer refuses when they differ, and says so. Set it before the project's first issue, since a project's key cannot change once it has issues.

1. In Linear's settings, create a personal API key (the importer only reads with it).
2. With an admin token (`issues.import` is admin only), dry-run first, then import:

```sh
export LINEAR_API_KEY=lin_api_...        # read from the environment only, never printed
pitlane issue import linear --team WEB --project web-app --dry-run
pitlane issue import linear --team WEB --project web-app                # open issues
pitlane issue import linear --team WEB --project web-app --state all    # also completed and canceled ones
```

It prints a line per issue and a summary: created, updated, unchanged, comments and images added, and what it skipped and why (`--json` for the report). Run it again as often as you like until you switch over: an issue imported before is updated in place, and only comments and images it lacks are added. A re-run changes only the fields Linear changed since the last import (title, description, status, priority, labels, assignee), each recorded in its activity; what was changed in Pitlane since stays, so an issue a merged pull request closed stays closed until its state changes in Linear. Issues imported by v0.6.2 or earlier have no record of Linear's values yet: their first re-run keeps Pitlane's values and records Linear's. Without `--state all`, a re-run does not see issues closed in Linear since the last one.

Linear's rate limit is waited out: on HTTP 429 or a `RATELIMITED` error the importer waits what Linear says (`Retry-After`, or the reset of the exhausted budget), else backs off, and prints a line while it waits. It tries a request at most 5 times and never waits longer than 5 minutes at once; then it stops, and a re-run picks up where it stopped.

What is mapped:

- id `WEB-12` → number 12; title (one line, at most 200 bytes); description → body; Linear's issue id and URL → `external`.
- State type: triage and backlog → `backlog`, unstarted → `todo`, started → `in_progress` (`in_review` when the state's name contains "review"), completed → `done`, canceled → `cancelled`; `closed_at` from Linear's completion or cancellation time.
- Priority: urgent, high, medium, low, none. Labels by name (at most 20). Assignee and author by email (else by name), as a person.
- Comments with their author (a bot's name, else `linear`) and time, oldest first; threads are flattened.
- Images in descriptions and comments hosted by Linear (`uploads.linear.app`, fetched with the API key): PNG, JPEG, GIF and WebP up to 25 MiB are copied in as attachments of the body or of their comment, captioned `linear: <source URL>`, which is how a re-run knows they are there. The Markdown keeps the original link: rewriting it is not possible for comments (an activity entry never changes), and the web UI shows attachments, not inline images. The API key is sent to Linear's API and upload host only, over https (`PITLANE_LINEAR_URL` and `PITLANE_LINEAR_UPLOADS_URL`, which tests use, may be plain http only to a loopback address).

Not imported: sub-issue and other relations (dependencies between issues included), cycles, projects and milestones, estimates and due dates, reactions, archived issues, attachments that are not images (files, Linear's link attachments), and images hosted elsewhere (their links stay as they are). A description over 64 KiB skips its issue, and a comment over 16 KiB (or without text) is skipped; both are listed. A comment edited in Linear after it was imported keeps its first text. An imported issue with images shows the import time as its `updated_at`.

## 4. Network: the public TLS listener, or a tailnet

Agents, the CLI and the Mac app only connect out to the server, over HTTPS long-polls; the server never connects to them. So the only question is how they reach the server.

### The public TLS listener (recommended)

With serve.yaml `tls`, the server also listens on `tls.listen` (default `0.0.0.0:443`) with TLS, from anywhere. Machines need nothing but outgoing HTTPS: no VPN, no account, no open port. Open that port on the server's firewall. With `tls`, `listen` must be set: `127.0.0.1` keeps plain http on loopback only (the CLI on the server host), `tailscale` keeps the tailnet address as well.

```yaml
listen: 127.0.0.1                        # or tailscale, while machines still use the tailnet
public_url: https://203.0.113.7          # what invites tell machines
tls:
  self_signed: true                      # one of the three below
  # acme: {domains: [pitlane.example.com], email: you@example.com}   # Let's Encrypt (TLS-ALPN-01: the listener must be port 443)
  # cert_file: /etc/pitlane/tls.crt      # with key_file: your own certificate; reloaded when the files change
  # key_file: /etc/pitlane/tls.key
  # listen: 0.0.0.0:443                  # the default
  # admin_from: [198.51.100.0/24]        # addresses whose admin operations it serves (default: none)
  # join_requests: false                 # serve join requests (joining without a code) here too
```

- **Which certificate.** `acme` gets a publicly trusted certificate for a host name whose DNS points straight at the server (not through a proxy that terminates TLS, such as Cloudflare's orange cloud). `self_signed` needs no host name: the server makes a P-256 key once (`data_dir/tls/key.pem`) and a certificate for it, renewed with the same key before it expires.
- **The pin.** A self-signed certificate is trusted through its key's **pin**, `sha256//<base64>` (the SHA-256 of the key, curl's `--pinnedpubkey` form; the server logs it at start). Every invite, install command and join link for an `https` `public_url` carries it (`--pin`, `PITLANE_SERVER_PIN`), the installer checks it with curl, and `machine join` keeps it in the agent config (`server_pin`). The agent, the CLI and the Mac app then talk to that key only, whatever the certificate says, so nothing on the way can stand in for the server. `pitlane login --pin` keeps it for the CLI; the CLI on a machine also takes its agent's pin for the same server. Deleting `key.pem` makes a new key: every machine then needs a new invite, so keep it with your backups (§9).
- **What the public listener serves.** Everything the main listener does, with three differences because anyone can reach it: requests without a token, and refused tokens, are rate-limited per source address; admin operations are refused unless the caller's address is in `tls.admin_from` (admins use the web UI behind its login, or the CLI on the server host); and join requests (joining without a code) are refused unless `tls.join_requests` is set. Joining with a code works. Bearer tokens are hashed, scoped and revocable, as everywhere.
- **Moving machines from a tailnet to it.** Keep `listen: tailscale` next to `tls` while machines move: both listen. On each machine re-run `pitlane machine join --skip-if-joined --server https://… --pin sha256//…` (or the installer with the new invite's command): the machine keeps its token and name and only changes its server. Then drop `listen: tailscale`.

### A tailnet (optional)

Without `tls`, the server listens only on its tailnet address (`listen: tailscale`) and loopback. A machine reaches it in one of two ways:

- **Shared node** (when people use their own Tailscale accounts). Each person keeps their own tailnet. In the Tailscale admin console of the server's tailnet, share the server machine with each person (Machines, the server, Share); they accept the share link in their own account. A shared node keeps its `100.x` address, so the tailnet-only listen check still holds. Restrict shared users to the Pitlane port with an ACL rule from `autogroup:shared` to `<server>:7420`, e.g. `{"action": "accept", "src": ["autogroup:shared"], "dst": ["<server>:7420"]}`.
- **One tailnet.** Every machine signs in to the server's tailnet. For unattended sign-in, create a **reusable, non-ephemeral** auth key, optionally tagged (e.g. `tag:pitlane-machine`, with an ACL that only lets that tag reach `<server>:7420`), and pass it to the installer in the environment: `TS_AUTHKEY=<key>` before `sh`. Why not ephemeral: an ephemeral node is removed whenever it goes offline, so a laptop that sleeps would rejoin under a new name every time, and ephemeral nodes count against Tailscale's ephemeral-node quota. An auth key only works in its own tailnet.

Only the machine joins a tailnet. Job containers never do; they reach the network through the machine (see **Network** in §5).

## 5. Add a machine

**On your computer** (admin token):

```sh
pitlane machine invite --label mac            # a one-time code (valid 24h, 1h with --prompt; --ttl), and the commands below
                                               # --cpus 6 --memory 16GiB put the machine's budget into them
```

It prints a one-line install command for the new machine:

```sh
curl -fsSLk --pinnedpubkey sha256//<pin> https://203.0.113.7/install.sh | PITLANE_JOIN_CODE=<code> sh -s -- \
  --server https://203.0.113.7 --pin sha256//<pin>
```

With a publicly trusted certificate (`acme`) it is plain `curl -fsSL https://pitlane.example.com/install.sh | … --server https://pitlane.example.com`; on a tailnet, `curl -fsSL http://pitlane.example.ts.net:7420/install.sh | … --server http://pitlane.example.ts.net:7420`. `-k` with `--pinnedpubkey` makes curl skip the CA check and check the key's pin instead.

Secrets go in the environment, not on the command line, where other processes on the machine could read them (`ps`): the join code as `PITLANE_JOIN_CODE`, a Tailscale auth key as `TS_AUTHKEY` (`… | PITLANE_JOIN_CODE=<code> TS_AUTHKEY=<key> sh -s -- …`). The installer unsets both before it runs anything else and hands the code to `pitlane machine join` in its environment. `--code` and `--ts-authkey` still work; `--code -` reads the code from stdin when the script is a file (piped to `sh`, stdin is the script).

A server with the public TLS listener is reachable from any machine with internet access, so the install command is all it needs. A server on a tailnet only cannot be reached before the machine is on that tailnet, so for it the invite also prints the ways onto the server's network:

- **(a) Tailscale first.** Install Tailscale and sign in (macOS: `brew install --cask tailscale-app`), then run the install command.
- **(b) With `gh`.** If `gh` is signed in on the machine, it fetches the installer from the release instead, and the installer sets up Tailscale itself: `gh release download vX.Y.Z -R <owner/name> -p install.sh -O - | PITLANE_JOIN_CODE=… [TS_AUTHKEY=…] sh -s -- --server … [--share-link URL]`. The invite prints this line when the server knows its release repository (`release_repo`, or the build's).
- **(c) Shared node.** In your own tailnet: accept the share link from the server's admin, then run the install command. `pitlane machine invite --share-link URL` puts the link into the `gh` line (b); the installer opens it and waits for the server.

**With a coding agent.** `pitlane machine invite --prompt` (and the **Add machine** dialog on the Machines page) gives the invite as a prompt to paste into a coding agent on the new machine. The agent runs the install command. It never answers the installer's questions itself: it tells you what the installer wants to install and re-runs it with `--yes` only once you agree. It asks you for sudo passwords and sign-ins, and uses the `gh` line when the server does not answer yet. The prompt holds the join code, so the agent's provider sees it; the code works once, and both the dialog and `--prompt` make it expire after 1 hour unless you pick another expiry (`--ttl`). The dialog shows the install command under the prompt, and the `gh` and join-only commands under **Other ways to join**.

**On the machine**, the installer:

1. detects the OS and CPU, and checks for Tailscale, a container runtime (OrbStack or Docker Desktop on macOS; Docker Engine or Podman's Docker socket on Linux) and, on macOS, Homebrew;
2. lists what is missing and asks before installing it (`--yes` skips the question). On macOS it runs `brew install --cask tailscale-app` and `brew install --cask orbstack`. It never installs Homebrew; without Homebrew it stops with manual instructions. On Linux it prints the official installers (`curl -fsSL https://tailscale.com/install.sh | sh`, `curl -fsSL https://get.docker.com | sh`) and runs them only with `--yes`;
3. signs in to Tailscale, with `TS_AUTHKEY` (one try; the key is never shown, a refused key stops the installer with Tailscale's answer) or interactively, waiting up to 5 minutes. It warns if the node is ephemeral, and opens `--share-link` in the browser;
4. starts OrbStack (or Docker Desktop, Docker, or Podman's socket) and waits until it answers;
5. waits for `<server>/healthz`, and says what to check if the server does not answer (share link, tailnet, address);
6. downloads `SHA256SUMS` and `SHA256SUMS.sig` from the server and verifies the signature with the release key it carries (see Trust); it refuses unsigned or badly signed files. If the installed pitlane matches `SHA256SUMS`, it is kept; otherwise it downloads `pitlane-<os>-<arch>` and verifies the checksum. It installs to `/usr/local/bin/pitlane` (with `sudo` if needed), or to `~/.local/bin` without write access or sudo, and says which;
7. on macOS with `--app` (a person's own Mac; build machines leave it out, the default), installs the Pitlane menu bar app ([macos-app.md](macos-app.md); releases ship it Developer ID signed and notarized) into `~/Applications/Pitlane.app`: it downloads `pitlane-macos-app.zip` and checks it against the signed `SHA256SUMS` exactly like the binary (a mismatch stops the installer before the join). An app that matches is kept. The app is optional: without a desktop session for you on the Mac, for a release from before the app, or when the zip does not download or unpack, the installer warns and goes on without it. `--no-app` is accepted and changes nothing;
8. runs `pitlane machine join --skip-if-joined` with `--name`, `--cpus`, `--memory`, `--label`, `--wait` and `--no-service` passed through, and the container runtime it checked as `--docker-host`, then `pitlane doctor`, and prints a summary. Without a join code, join asks for approval instead (see **Join with approval** below). An app newly installed with `--app` is opened once at the end.

Re-running it is safe. A pitlane that matches the server's `SHA256SUMS` is not downloaded again. `machine join --skip-if-joined` asks the server whether it still accepts the machine's agent token (`GET /v1/machine`, which changes nothing):

- **Accepted:** the join is kept and the code is not used. The agent config takes the server URL as given and the options passed (`--cpus`, `--memory`, `--label`, `--docker-host`, `--helper-image`). The machine keeps its joined name: a different `--name` is ignored with a warning (to rename, `pitlane machine leave` and join again).
- **Rejected** (the machine was removed, or this is another server), or **unknown** (the token is valid but the server has no record of its machine any more): the machine joins again with the code and keeps its `install_id`.
- **The server does not answer:** join fails and changes nothing.

**Host stats.** Every agent reports its whole machine every 15 s: CPU, load, memory and the disk jobs fill; on macOS also the OrbStack or Docker Desktop VM's size, which caps the jobs there. `pitlane machines` shows it in HOST (e.g. `63% cpu, 41.2GiB/57GiB, disk 29/926GiB free`; `stale` when the agent stopped reporting for a minute), and the Machines page shows it above Pitlane's budget. The budget is Pitlane's share only: a machine running out of memory because of other work is still a machine running out of memory. So by default (`respect_host_memory: on`) a Linux machine takes a job only when its host has room for the job's memory, everything else running there counted; the job waits with e.g. `host of build-box has 3.1GiB free, job needs 4GiB`. To schedule by budget alone, `pitlane settings set --respect-host-memory off`. macOS machines, machines without recent stats and agents too old to send them are scheduled by budget only; the budget (`--cpus`, `--memory`) remains how you leave room for other work you know about.

Either way, join then reinstalls the agent service, which restarts the agent on the current binary and config, and gets the helper image. `--dry-run` shows every step without changing anything. To remove Pitlane from a machine, run `uninstall.sh` from the release, or `pitlane machine leave` and delete the binary. On macOS `uninstall.sh` also removes the menu bar app, its login item, its token in the Keychain and its settings. Tailscale and OrbStack stay; it prints how to remove them. The server keeps listing the machine (offline, its token still valid) until an admin runs `pitlane machine remove <name>`; `uninstall.sh` says so, and when an admin token for the machine's own server is at hand it offers to run it (`--yes` runs it without asking). It only uses a token with the server it belongs to: `PITLANE_TOKEN` when `PITLANE_SERVER` is the machine's server, the `pitlane login` config when its server is, or, on the server host, `admin.token` over loopback when `public_url` is the machine's server.

**Disk.** The disk jobs fill is where the container runtime keeps images, volumes and containers. On Linux with a local engine that is the volume of Docker's data root, measured directly. When the runtime is a VM (Docker Desktop, OrbStack or colima on a Mac) or another host, that disk is the VM's, which fills up while the Mac still shows plenty free: the agent measures it every 5 minutes with a tiny container of a `pitlane-base` image already on the machine (this version's, else the newest, e.g. right after an upgrade; `df -kP /`, no network, read-only root, the agent's labels, at most 10 s, and the host report never waits longer; never pulled, so nothing is measured before the first job loaded the base image) and reports the host's own disk (its `work_dir` volume) beside it. A measurement older than 15 minutes is dropped, unless it was below twice `min_free_disk`: a disk too full to start the container on keeps its last low reading until a measurement succeeds. Under WSL2 (a Windows PC) the distro's virtual disk reports its own maximum (about 1 TB) but grows into the Windows drive, so the agent also reports that drive (`/mnt/c`) as the host's disk, named `Windows`, and the disk jobs fill counts at most its free space. `pitlane machines` shows both (`vm 8GiB, disk 4/60GiB free (critical), host 29/926GiB free`; `windows 12/476GiB free` on a PC), the Machines page has a bar for each (Docker and Mac, or Windows), and `machines.list` carries them in `host` (`disk_total`, `disk_free`, `host_disk_total`, `host_disk_free`, `host_disk_name`).

Below `min_free_disk` (setting, default `15GiB`; `0` turns it off) on the disk jobs fill, by a fresh sample, a machine **takes no new jobs**; running ones go on. A job only that machine could run waits with e.g. `mac-bob has 4GiB free disk, needs 15GiB`. `machines.list` marks it `disk_state: critical` (`low` below twice the floor, when it still takes jobs), the Machines page shows a red line on its card (orange when low), and STATE in `pitlane machines` reads `active (disk full: no new jobs)`. The server tells the agent the floor with each host report; while below it and idle, the agent runs its volume and image prune every 10 minutes instead of hourly and measures again right after. That prune then removes Pitlane's own mirror and cache volumes and `pitlane.local/` images unused for 24 hours (or `volume_retention`, when shorter), and older releases' `pitlane-base` images, so the next job may fetch or build again; it never touches other images, build cache or containers, which are yours (`docker system df` shows what takes the space). A machine going below the floor records `machine.disk_low`; one with room again (the floor plus 1 GiB, so a disk at the edge does not flap) records `machine.disk_ok`. A missing or stale measurement never holds a machine back. `pitlane settings set --min-free-disk 20GiB` changes the floor.

**Health.** Before every lease poll and with every host report, the agent pings its container runtime (3 s at most). When the runtime does not answer (Docker Desktop stopped or not started, a broken socket), the agent stops asking for jobs at once; once that lasts (3 failed checks in a row, or 15 s; a ping that times out is tried once more; at once for an agent that starts while it is down), it reports the error, so one slow ping on a busy VM changes nothing. The server then treats the machine as **unhealthy**: it takes no jobs, like a paused one, and a job only it could run waits with e.g. `mac-bob is unhealthy: Docker not responding: …`. `machines.list` carries the reason in `unhealthy`, the Machines page shows it in red on the card, STATE in `pitlane machines` reads `active (unhealthy: no jobs)` with the reason below the table, and the Mac app's This Mac row reads `unhealthy: no jobs`. The agent pings again every 5 s; the first report after the runtime answers (at most 15 s) makes the machine healthy again. Its host reports keep it online meanwhile, though it asks for no jobs (only while unhealthy: a healthy machine whose lease polls fail goes offline). The server records `machine.unhealthy` and `machine.healthy` once per change. An agent started while its runtime is down waits for it and reports itself unhealthy meanwhile, instead of exiting. On macOS and Windows, where Docker Desktop shares host paths with its VM, the agent also checks that a container can read a file it writes under its `work_dir`: at start, every 5 minutes, after the machine slept, and after a job failed with `bind source path does not exist`. When that fails (file sharing gone stale, typically after sleep) the machine is unhealthy at once with `Docker cannot see files in … (file sharing; restart Docker Desktop)`, and the first check that passes clears it.

**Infrastructure errors.** A job whose attempt ends in `error` before its command started (the runtime failed to create a container or volume, an image pull timed out, the mirror fetch broke) failed because of the machine, not the job. The agent marks such a report `infra`, and the server runs the job again on **another** machine: it keeps the failed attempt in the job's history and log (`[pitlane] infrastructure error on mac-bob: …; requeued for another machine (retry 1 of 2; the attempt does not count)`), emits `job.requeued` with `infra: true`, and excludes that machine for the rest of the job. At most `infra_retries` times (setting, default `2`; `0` turns it off: such a job ends in `error`, as before). When no other machine has the job's labels and room for its cost, the job ends in `error` at once (`… (no other machine can run it)`); while the machines left are busy, it waits with e.g. `failed on mac-bob with an infrastructure error; waiting for another machine`. A shard of a group is retried the same way, and the group only fails if the retry does. Errors the job causes itself are never retried, whichever machine runs them: a failing image build, an image that does not exist or is not readable, a missing Dockerfile or build context, no image for the machine's platform, a command the image does not have (Docker refuses to start the container; a job asking for more CPUs than the machine's runtime has is retried, on a bigger one), a service that never gets ready, the server refusing the checkout; nor is anything after the command started, nor a test failure. Agents older than this server send no `infra` flag, so their errors are not retried. `pitlane settings set --infra-retries 1` changes the limit.

**Quarantine.** A machine with infrastructure errors on three attempts in a row (any jobs) is **quarantined**: it takes no jobs for 15 minutes, then one trial job, run while it runs nothing else. If that job's command starts, the quarantine lifts; another infrastructure error doubles the wait (at most 2 hours). Jobs it claimed before the wait ended are no trial: their errors count, but do not double the wait. Any job whose command starts on the machine resets the count. `machines.list` carries `infra_errors` and `quarantine` (`reason`, `since`, `until`, `wait`, `trial`), STATE in `pitlane machines` reads `active (quarantined for 12m)` or `active (quarantined: next job is a trial)`, and the Machines page shows the last error with a **Lift quarantine** action. `pitlane machine resume NAME` (also the web UI and the Mac app) lifts it at once. The server records `machine.quarantined` and `machine.unquarantined`; the quarantine survives a server restart.

`machine join` exchanges the code for a machine token and writes `~/.config/pitlane/agent.yaml`. On macOS it then installs and loads a LaunchAgent (`~/Library/LaunchAgents/dev.pitlane.agent.plist`) that runs `pitlane agent` at login and restarts it if it exits; logs: `~/Library/Logs/pitlane-agent.log`. On Linux it installs a systemd unit `pitlane-agent.service`: a system unit when run as root, a user unit otherwise (then run `loginctl enable-linger $USER` so it runs without a login session). `--no-service` skips the service; run `pitlane agent` yourself. Without the installer, any copy of the binary joins the same way: `PITLANE_JOIN_CODE=… pitlane machine join --server …` (or `--code -` to read the code from stdin, or `--code CODE`).

### A join link: any computer, and Windows

With `join_url` set, every invite also carries a **join link** (`pitlane machine invite`, the **Add machine** dialog). Send it to the computer's owner. The page shows the one command for their system, and the computer needs no tailnet, no `gh` and nobody on your side:

- **Windows 10 (2004+) or 11:** one line in PowerShell as administrator. It turns on WSL2 and creates a Linux system of its own, named `pitlane`, in which the normal installer sets up Docker Engine and the agent (and Tailscale, for a server on a tailnet only). Nothing else is installed on Windows. A scheduled task runs it from startup as a hidden local account `pitlane`, so the machine works with nobody signed in. The first time, Windows may ask for a restart; after it, the same line again carries on. To remove it, run the same line with `$env:PITLANE_ACTION='uninstall';` in front. The agent is the Linux one, so jobs, upgrades and the sandbox work as on any Linux machine.
- **macOS and Linux:** the usual installer, fetched through the public address.

The code is in the link's fragment (`/join#code=…`), which browsers never send to a server. It works once, until it expires (`--ttl`). For a server with the public TLS listener, the page also carries the server's pin, and nothing on it mentions Tailscale.

`join_url` is any https address that serves the server's `/join` pages without a login: the public TLS listener itself, when its certificate is publicly trusted (`acme`: then `join_url` can equal `public_url`, and no tunnel rule is needed), or the tunnel's host name in front of `ui_listen`. A self-signed listener would make browsers warn, so with `self_signed` use the tunnel.

**Set it up** in `serve.yaml`:

```yaml
public_url: http://pitlane.example.ts.net:7420   # required with join_url: the page tells machines this address
join_url: https://pitlane.example.com     # the public address, e.g. the tunnel's host name (§6)
tailscale:                                 # optional: machines join the tailnet with no sign-in
  oauth_client_id: k123abcCNTRL
  oauth_client_secret_file: /etc/pitlane/tailscale-oauth.secret   # readable by the pitlane user only
  tags: [tag:pitlane-machine]
```

1. **The public address must reach `/join` without a login.** Through Cloudflare Access: add a second Access application for the same host name with the path `join`, and the policy action **Bypass** for **Everyone**. It covers `/join`, `/join/install.sh`, `/join/install.ps1`, `/join/join.js` and `POST /join/tailnet-key`. Everything else stays behind Access. On `ui_listen` the server serves nothing else without a login (no `/install.sh`, `/dl`, schema or machine operations).
2. **With `tailscale`,** the installer asks the server for an auth key right before `tailscale up`, with the join code. The server creates a one-time, pre-authorized, non-ephemeral key with your tags, valid 10 minutes. A join code gets at most 3 keys (a failed request to Tailscale does not count), and the server gives out at most 6 at once, then one per 10 minutes; a request without a valid code is refused before it counts. In the Tailscale admin console:
   - Access controls: own the tag and limit it to Pitlane:
     ```json
     "tagOwners": { "tag:pitlane-machine": ["autogroup:admin"] },
     "grants": [{ "src": ["tag:pitlane-machine"], "dst": ["<server>"], "ip": ["tcp:7420"] }]
     ```
     (with the older `acls` syntax: `{"action": "accept", "src": ["tag:pitlane-machine"], "dst": ["<server>:7420"]}`). A tagged device is not a user: it takes no seat, and with this rule it reaches only the server's port (without the rule, your tailnet's other rules decide, and the join page's claim that it reaches only the server is not true).
   - Settings, OAuth clients: a client with the **Auth Keys** write scope and the tag `tag:pitlane-machine`. Put its secret into the file, `chmod 600`, owned by `pitlane`.
   Without `tailscale`, the owner signs in to Tailscale once, interactively.
3. Restart the server. `pitlane machine invite` now prints the link first.

Removing such a machine: `pitlane machine remove NAME` on the server, and the device in the Tailscale admin console (Machines).

### Join with approval

A machine can also join without a code: an admin approves it once it has asked. Run the install command without `PITLANE_JOIN_CODE` (or `pitlane machine join --server URL` without `--code`):

```sh
curl -fsSL http://pitlane.example.ts.net:7420/install.sh | sh -s -- --server http://pitlane.example.ts.net:7420
```

The machine makes its own machine token, keeps it, and sends a join request (no token needed) with its name, budget, labels, platform, version, `install_id` and the token's SHA-256 hash; then it shows a verification code:

```
Waiting for approval… verification code KITE-4821

  Approve it in Pitlane (Machines → Pending) or with `pitlane machine approve KITE-4821`.
```

**On your computer** (admin token), the request shows its code without the digits (`KITE-····`): only the machine shows them. Read them off the machine, or have its owner read them to you, then approve with the whole code, or reject:

```sh
pitlane machine requests                       # pending requests: KITE-····, name, platform, budget, labels, source address, age
pitlane machine approve KITE-4821              # the code only, as read off the machine; --name, --cpus, --memory, --jobs, --label override what it asked for
pitlane machine reject KITE-4821               # or the request id
pitlane machine reject --source 100.64.0.7     # every undecided request from one address
```

In the web UI, admins see the same requests on the Machines page under **Pending**: the verification code in large type, the requested name, platform, budget, labels, source address and age, with **Approve** and **Reject**, and a menu to reject every request from that address. A request whose name a machine already has, or another request asks for, is flagged. Approving asks for the four digits of the code as the machine shows them (and optionally a name, CPUs, memory, maximum concurrent jobs and labels); the page sends the code as typed, so it cannot approve on its own. The list updates live.

Approve only with a code you read off the machine itself, or that its owner read to you; the list, the events and the API never show the digits. The digits are a check against mistakes and against approving on a page's or an agent's say-so, not a secret: there are 10,000 of them and approving has no attempt limit, so the admin token is what keeps others out. The request's name, platform, version and labels come from whoever asked and prove nothing; for an agent using MCP, `machines_requests` marks them untrusted and `machines_approve` takes only a verification code (request ids are refused).

The machine long-polls its request (up to `--wait`, default 30 minutes) with a secret only it holds. On approval its next poll creates the machine record exactly as an invite join does (same name rules: a taken name gets `-2`; same `machine.joined` event), with the token whose hash the request carried: the server never sees the token. Later polls answer joined again until the request expires, so a machine whose answer got lost (it slept, the network dropped) simply asks again. A request is polled at most twice at once (a newer poll ends the oldest), and the server holds at most 100 such polls. The machine then writes `agent.yaml` with the name, budget and labels the server approved, installs the service and pulls the helper image, as after an invite. A rejected or expired request fails the join, and nothing is written. Re-running the installer on a machine that has joined makes no request (`--skip-if-joined`); a new request from the same address with the same name (or install id) replaces its pending one, so stopping and re-running the installer leaves one request.

Limits: requests expire after 24 hours and are then deleted; at most 20 wait at once, at most 2 of them from one source address, and one address may ask 3 times at once, then 5 times an hour. Past that the server answers `busy`, before it reads the request. Every field a request carries has a strict format (name, platform like `darwin/arm64`, version `v1.2.3`, `dev` or a commit, labels like machine names, a size like `16GiB`); anything else is refused. The source address is the TCP peer of the request, so **do not put a reverse proxy in front of the main listener**: every request would come from the proxy's address and share its limits (`ui_listen`, which serves no join requests, is the place for a proxy). Every step is an event with its actor: `machine.requested`, `machine.approved`, `machine.rejected`, then `machine.joined`. To accept only invites, turn requests off: `pitlane settings set --join-requests off` (they are then refused with `join_requests_disabled`). Anyone who reaches the server can ask to join, so approve only codes you can match with the machine in front of you or its owner.

**The helper image comes from the server.** The agent's helper and base image is `pitlane-base:<its version>`. Right after joining, `machine join` gets it the way the agent does: it downloads `pitlane-base-linux-<arch>.tar` from the server's `/dl/`, checks it against the release's signed `SHA256SUMS` and loads it. No registry and no login are involved. If the server has no base image tars (`pitlane release fetch` on the server puts them there), join prints that fix and still completes. `pitlane doctor` checks the same thing (`helper image`) without downloading: the image is present, or the server serves it. A development build (version `dev` or a commit) builds `pitlane-base:<version>` from its own binary instead; that needs a static linux binary of the runtime's architecture (`CGO_ENABLED=0 GOOS=linux GOARCH=<arch> go build ./cmd/pitlane`), else the job fails naming that fix, or set `helper_image` to an image you built (`docker build -t pitlane-base:dev .` in a checkout). Project images built with `build:` come from the server the same way; images a project pulls (`image:`, services) are pulled anonymously, falling back to the `docker` CLI and its stored credentials. Give OrbStack's or Docker Desktop's VM at least the memory you budget for Pitlane.

- **Budget** (`--cpus`, `--memory`) is what Pitlane may use at once, not what the laptop has. Leave room for yourself. Jobs only start when their cost fits the free budget.
- **Concurrent jobs.** To cap one machine at two jobs, pass `--jobs 2` to `pitlane machine join` or set `budget: {cpus: 6, memory: 16GiB, jobs: 2}` in its `agent.yaml` and restart the agent. Omit `jobs` (or use `0` in the file) for no job count limit. Each running job takes one slot, including each shard. Its service containers share that slot. CPU, memory and class limits still apply. When all slots are in use, another machine can take the next job or it waits. Lowering the limit leaves running jobs alone.
- **Approving a limit.** `pitlane machine approve CODE --jobs N` sets the machine's own limit. Leave out `--jobs` to keep the request or use `--jobs 0` for unlimited. The **Approve** dialog accepts the same values. On an existing machine, `pitlane machine join --server URL --skip-if-joined --jobs N` updates the local setting.
- **Changing the job limit from the server.** Use **Edit budget** on the Machines page or `pitlane machine budget NAME --jobs 1`. Use a positive integer for the limit. To restore just the machine’s own job limit, run `pitlane machine budget NAME --jobs 0` or empty **Maximum concurrent jobs** and save. This keeps any CPU and memory override. You can include `--cpus 4 --memory 8GiB` in the same command. Changing only the job limit leaves CPU and memory alone, and changing that pair leaves the job limit alone. `--reset` clears all overrides. The scheduler enforces the limit even for older agents. `pitlane machines` includes the limit in BUDGET and remaining slots in FREE. Its JSON shows `budget.jobs` and `free_jobs` only when limited, including `free_jobs: 0` when full.
- **Changing the budget from the server.** An admin can set a machine's budget on the server even when it is offline. Use **Edit budget** in the machine's menu on the Machines page, `pitlane machine budget NAME --cpus 4 --memory 8GiB`, or the MCP tool `machines_set_budget`. That budget wins over the machine's own (`agent.yaml`) until it is reset (`pitlane machine budget NAME --reset`, or **Use the machine's own** in the dialog); the machine's own stays in `machine_budget` and applies again on reset. `pitlane machines` and `machines.list` show the budget in force; the page marks one set here. The agent learns it from the answer to its host stats (within 15 s) and asks for work up to it, so it can raise as well as lower what the machine runs. An agent of v0.4.0 or older asks for work only up to its own CPU and memory budget, so a server override can only lower those resources until the agent is upgraded. The server knows which agents apply it (their lease polls say `server_budget`; a machine that has not polled since its upgrade counts as old) and counts any other at the smaller of the two, per CPU and memory, which `budget` then shows; the dialog notes it. A budget above what the host has (its latest stats; the VM's size on macOS) is set with a warning: in the dialog, in the answer's `warnings` and on stderr from the CLI. `pitlane machine join --skip-if-joined --cpus …` changes the machine's own and warns while the server's wins; `pitlane doctor` on a machine with only the agent (no `pitlane login`) says so too. The server does not see a Linux slice's `MemoryMax` (below): raising the memory past it gets jobs killed in the slice, so raise both.
- **Labels.** The agent adds `linux` and the container architecture (`arm64` or `amd64`), because jobs run in Linux containers. Add your own (`--label mac`, `--label gpu`) for scopes with `requires`.
- **Sleep and network loss** stop the heartbeat. After the lease TTL (default 30 s), the job is requeued on another machine; after `max_attempts` (default 2) it is `lost`. The cut-off machine kills the job itself once the server answers that the lease is gone, or after four TTLs without a successful heartbeat, and a removed machine kills its jobs at its next heartbeat, so the same job does not keep running in two places for long. When the server itself stalls (a slow query or an overloaded host keeps it from taking heartbeats for a quarter of the TTL or more), it expires no lease for that time: every running lease gets a fresh TTL, the job's log says `the server stalled for …`, and the server's log warns `reaper: the server stalled`.
- **`agent.yaml`** also holds `helper_image` (default `pitlane-base:<the agent's version>`, loaded from the server; `machine join --helper-image` sets another, which is pulled; a custom image needs `bash`, `curl` and `timeout` for services' readiness checks, and the agent log warns once when they are missing), `docker_host` (`machine join --docker-host`, e.g. Podman's socket; the installer sets it to the runtime it checked), `work_dir`, `pids_limit` (processes per container, default 4096), `volume_retention` (default `14d`), `cgroup_parent` (below), `allow_unbounded_builds` (below) and `install_id`. Restart the agent after editing it.
- **`install_id`** is generated by `machine join` (kept when you join again on the same machine) and labels everything the agent creates (`dev.pitlane.install`). The agent only lists and removes containers, networks and volumes carrying both its name and this id. Containers or volumes from an agent version before install ids have no such label: Pitlane leaves them alone; remove them yourself once (`docker volume ls --filter label=dev.pitlane.agent=<name>`).
- **Memory cap.** The scheduler admits jobs by their measured memory and limits each container to a margin above it (`memory_limit_factor`, architecture §3), but between heartbeats the jobs of a machine can together still use more than its budget. For a hard cap, put every container the agent creates under one cgroup with the budget as its memory limit:
  - **Linux:** create a systemd slice and name it as `cgroup_parent` in `agent.yaml`. `pitlane doctor` warns on Linux while no `cgroup_parent` is set.

    ```sh
    sudo tee /etc/systemd/system/pitlane.slice <<'EOF'
    [Unit]
    Description=Pitlane jobs

    [Slice]
    MemoryMax=16G
    EOF
    sudo systemctl daemon-reload && sudo systemctl start pitlane.slice
    cat /sys/fs/cgroup/pitlane.slice/memory.max      # 17179869184
    echo 'cgroup_parent: pitlane.slice' >> ~/.config/pitlane/agent.yaml   # then restart the agent
    ```

    Set `MemoryMax` to the machine's memory budget (`--memory` at join). The slice is also what lets a Linux machine **build project images**: the runtime's classic builder takes no pids limit or capability drop, so the agent builds only under `cgroup_parent` (or with `allow_unbounded_builds: true` in `agent.yaml`, which it logs as a warning at every start); without either it loads the images other machines build. `pitlane doctor` shows the case (`image builds`) and the slice's `pids.max`. On macOS the runtime's VM is the cap, and builds are allowed. `TasksMax=` in the same slice caps the processes of everything below it, image builds included: their containers come from the runtime's classic builder, which takes no pids limit of its own (architecture §4, Images). With Docker's `systemd` cgroup driver (`docker info --format '{{.CgroupDriver}}'`) `cgroup_parent` must be a slice name like this; each container becomes a scope in the slice. A dash nests a slice in another: `pitlane-jobs.slice` is a child of `pitlane.slice`, at `/sys/fs/cgroup/pitlane.slice/pitlane-jobs.slice`, and `doctor` reads its `pids.max` there. With the `cgroupfs` driver it is a path under the cgroup root, and `pitlane.slice` is the directory systemd made for the slice, so the same line works; name a nested slice by its path (`pitlane.slice/pitlane-jobs.slice`). When the jobs together reach `MemoryMax`, the kernel kills a process inside the slice, not one of your other processes, and the job it belonged to ends.
  - **macOS** (OrbStack, Docker Desktop): containers run in the runtime's VM, so the VM's memory setting is the cap. Set it to the budget plus a little for the runtime itself; `cgroup_parent` is not needed.
- **Containers are hardened**: no `mount`, no device nodes, no raw sockets, `no-new-privileges` (so `sudo` in a job does not work) and at most `pids_limit` processes. Images that need more than `CHOWN DAC_OVERRIDE FOWNER SETUID SETGID KILL NET_BIND_SERVICE` will fail; run such steps at image build time.
- **Network.** Jobs run on a Docker bridge network and can reach the LAN, the tailnet and the Pitlane server, like any process on the machine. If jobs must not reach those, firewall the machine or the runtime's bridge network (e.g. drop traffic from the Docker bridge subnet to the tailnet and LAN ranges, allowing only what tests need). An isolated job network with egress control is not built yet.

### Cloud overflow workers

When the queue backs up for long, the server can start extra machines at a cloud provider, run jobs on them, and delete them once idle. Your own machines stay the base: only **overflow jobs** start a worker, the ones that none of your machines is predicted to start before they have waited `scale_up_when_wait_exceeds` (default `1h`; all the time a job has waited so far, earlier attempts' waits included, plus the prediction the queue shows, e.g. "starts ~3m on build-1"), or that none of them could run at all. Counting the time waited matters when a running job takes far longer than usual: the prediction then says "a few minutes" on every pass, and the jobs behind it would otherwise never count; and a job that lost its lease does not start waiting from zero. A worker that is up, though, takes the next queued job it can run at once, by priority, however long that job waited (class limits, labels and image rules still apply): a worker you pay for does not sit idle while jobs wait. Your own machines still come first for every job (machine choice). `jobs.list` marks overflow jobs with `overflow: true`. Ubicloud is the provider implemented so far; the config is per org.

A worker joins like any machine: it gets a one-time join code in its boot script and connects out to the public TLS listener (§4). So the server needs `tls` and an `https` `public_url`; without them nothing starts, and `pitlane cloud` says why. A worker accepts no inbound connections: on Ubicloud it runs in a private subnet whose firewall has no rules, and its SSH key is thrown away at creation.

```sh
cat > cloud.json <<'JSON'
{
  "enabled": true,
  "max_workers": 2,
  "providers": [{
    "name": "ubicloud",
    "kind": "ubicloud",
    "ubicloud": { "project_id": "pj...", "location": "eu-central-h1" }
  }]
}
JSON
pitlane cloud config set cloud.json
pitlane cloud credential ubicloud < token.txt   # or type it; read from stdin, stored sealed
pitlane cloud                                    # workers, the last decision, boot times
```

The credential (a Ubicloud personal access token) is sealed with `cloud.key` in `data_dir` and never shown again: `pitlane cloud config` prints only `credential_set`. A config put without a credential keeps the stored one, as long as the provider's endpoint (`ubicloud.api_url`) stays the same; the endpoint must be `https`. A provider that still has workers, VMs or a bake cannot be removed, nor its kind or account settings changed: turn overflow off, wait until `pitlane cloud` shows none there, then change it.

**When a worker starts.** Every 15 s the server looks at the queued jobs a provider's workers could run (a worker has the labels `cloud`, the provider's name and the provider's `labels`; a job whose `requires` asks for something else never goes there). It counts only overflow jobs, however long the others have waited or however many wait. It fills the room of workers already starting or running first. Then it packs the rest onto as few VMs as it can, and picks the cheapest size that holds each VM's jobs. Providers are tried by `priority`, then by cost. At most `max_workers` workers run in all (default 2), and at most the provider's `max_workers` at that provider. After a start it waits `cooldown` (default `3m`) before starting more.

**When it goes.** A worker idle for the provider's `idle_timeout` (default `1m`: it bills by the minute, and a new one boots in under a minute from a baked image), and alive at least `min_lifetime` (default none), is drained if no waiting job fits it, and deleted once its jobs are done. A worker that has not joined within `boot_timeout` (default `10m`) is deleted, and the provider backs off (1 min, doubling to 30 min); its join code no longer works. A worker whose agent has not called in for 5 minutes counts as no room and is drained, and deleted once the server has requeued its jobs. `pitlane cloud remove NAME` deletes an idle one now, and drains a busy one (deleted once its jobs end); `--force` deletes it at once and requeues its jobs.

**Off and on without admin.** `pitlane cloud pause` (`cloud.pause`, operate scope) turns overflow off and keeps the rest of the config: the emergency stop for an operate token, a phone's for one, where `cloud config set` needs admin and the public address refuses admin. It always works, like a config put with `enabled: false`. `pitlane cloud resume` (`cloud.resume`, operate) turns the stored config on again, under the same checks as a put that turns it on.

**Nothing is left billing.** The loop reconciles what the provider holds with its records every pass, also after a restart or a crash: it owns the VMs whose name carries its prefix (derived from `cloud.key`), and gives a VM that no worker record owns a record of its own (draining) and deletes it. A worker goes through `creating`, `starting`, `joined`, `draining` and `gone`, only in that order, and every step checks the worker, its machine and the machine's running jobs in one transaction; `gone` is final, so no join, resume or late provider answer brings a worker back. Only a `joined` worker's machine gets jobs. It never deletes a VM whose machine runs a job: it drains the machine first (so it takes no new job), and deletes the VM only once the job has ended; `--force` first ends the jobs' leases and requeues them, so a late result from the old lease is refused. A delete or lookup the provider fails leaves the worker draining and counted against `max_workers` and `max_cpus` (it still costs money), nothing new starts meanwhile, and the next pass tries again; `pitlane cloud` and the worker's card show its `last_error`. A start without a clear answer (a timeout), or one a restart cut off, keeps the worker's record and its slot for 15 minutes (`pitlane cloud` says until when, and why); a VM is taken as gone only when a lookup by its ID or name says so, never because one listing lacks it, and one the provider is still deleting counts until it is gone. A config change that would lower a cap below the workers there, or remove a provider (or change its account) that still has workers, bake VMs or VMs, or has an unconfirmed one, or gave one up less than an hour ago (a VM may still appear), or cannot be listed now, is refused with what to do; one Ubicloud project takes one provider; turning overflow off with its providers kept always works, and is the emergency stop. Turned off (`enabled: false`), it starts nothing and its workers take no new job; it deletes idle workers, drains busy ones and deletes them once their jobs end, then deletes the provider's own resources (Ubicloud: the workers' subnet and firewall), and then checks again every 5 minutes. A server shutting down ends a running bake, and the bake deletes its VM; one cut off by a crash is deleted by the loop after the restart. Resources without the prefix are never touched. Every deletion is listed under `deleted at the providers` in `pitlane cloud` (the last 20 since the server started) and logged.

**Boot time.** A worker from the stock image runs the installer (Docker, the binaries and the base image) before it joins. A server running a release can bake a machine image per release: a VM installs everything, verifies the signed checksums, powers off, and is captured. Workers then boot from it with a script that only joins. `pitlane cloud bake ubicloud` bakes it; until it is there, workers install at boot. With overflow on, a bake starts only while no queued job waits for a cloud worker and its VM fits the caps; otherwise it is refused, saying why, and nothing is made. Turning overflow off is always accepted, also during a bake, whose VM it follows until it is gone. The bake's VM (a `standard-2` on Ubicloud) is listed in `pitlane cloud` with kind `bake` (on the Machines page: *image build*), in the history too, and counts against `max_workers` and `max_cpus` like a worker: a bake that does not fit is refused, saying what holds the caps. It is deleted when the bake ends, failed or not; if that delete fails it stays `draining` with its `last_error` and the server retries. `pitlane cloud remove NAME` stops a running bake. Before upgrading from a version without bake records, let any running bake end: that bake's VM has no record. `pitlane cloud --json | jq '[.providers[] | select(.bake // "" | startswith("baking"))] | length'` must print `0`. After the upgrade, also leave each provider as it is (not removed, not moved to another account) for an hour after the last bake that failed or was cut off by a restart under the older version: its VM may still appear, and only a configured provider finds and deletes it. The older version shows a failed bake in `pitlane cloud --json` as `providers[].bake` starting with `bake of` and ending in its time, and every bake end as a `cloud.baked` event with `error` when it failed (`pitlane events --type cloud.baked --json`); a server restart during a bake counts as failed at the restart. Before going back to such a version, let every bake VM be gone: with overflow on, that version counts one as a worker with room for queued jobs until its `boot_timeout`. `pitlane cloud --json | jq '[.workers[] | select(.bake and .state != "gone")] | length'` must print `0` (in `pitlane cloud`: no row of kind `bake` other than `gone`). Going back to a version without prepared disks also needs no queued job pinned to a machine, which that version would give to any machine: `pitlane jobs --state queued --json | jq '[.[] | select(.pin)] | length'` must print `0` (a build's end cancels its job). `pitlane cloud` shows each worker's `BOOT` (creation to join) and `FIRST JOB` (creation to its first lease); the `cloud.worker_removed` event carries the hours and cost.

**Prepared disks.** A project can have a disk that already holds what its jobs fetch and build: its images, cache volumes and snapshot copy, and with `keep_mirror: true` its git mirror. Give it a `warm` block naming a scope that fills them (`warm: { scope: warm }`, a scope without shards), build the release image, then run `pitlane cloud warm build ubicloud P`. The server takes the newest commit of P with a passed job here (run, not a cached result) that P's `vcs` confirms is on the trusted ref, the rule for snapshot writers; nothing else goes on the disk. It reads the ref's newest 100 commits in one request, so among the newest 500 passed jobs a commit of the ref is found however many checks of other branches passed after it; only for an older one does it look at the newest 20 other passed commits one by one (those in the server's git mirror are asked about). A commit the host does not know (checked before it was pushed) is skipped; a failure to ask the host (no access, a missing ref, the network) refuses the build with that error. A VM boots from the release image with a record of its own (kind `bake`; *image build · P* on the Machines page), counted in the caps and refused like a bake; one build at a time per provider. It joins as a machine of its own (its record then `joined`, the only state a job may be pinned to) and runs the warm scope at that commit as its only job, pinned to it: no cached result, no extra env or command, the snapshot cache read-only. Then it removes the agent's config and token, the join code, the logs, the job's workspace, volumes and containers, the git mirror, and cloud-init's state and the machine id, and keeps the Docker images, cache volumes and snapshot copy. The mirror holds the history of every commit up to the build's, so it stays only with `keep_mirror: true`; without it a worker's first checkout fetches the whole history (a full bundle). Last, it checks that none of what it removed is left (the agent's config, the job's files, cloud-init's user-data, the logs, any container, job volume or, without `keep_mirror`, mirror volume) and that there is no Docker login: if anything is, it prints the paths or names, never what they hold, on the serial console, and the build fails without a capture. Then it discards the free blocks of `/` (`fstrim`), so the files it deleted and closed (the mirror, the job's bundle, the token) are not left in the captured disk's unused space, as far as the provider's disk honours the discard; a disk that cannot discard fails the build. Cache volumes and the snapshot copy keep whatever the warm scope writes into them, git data included. Then it powers off. Changing `keep_mirror` takes effect with the next build; a version already built keeps what it holds until it is replaced or deleted. Its disk is captured only if the server's record shows that job passed on that VM at that commit, on its last attempt. The server follows the job, not the VM: any other end, or the job going back to the queue (yielded, preempted, out of memory), ends the build at once; it is bounded by the scope's timeout plus 20 minutes. However it ends, its VM and machine go and its job is cancelled. One version is kept: once a new one is ready the others are deleted; a failed build deletes nothing. No version is deleted while a worker that booted from it is not gone: it is kept, no new worker boots from it, and the loop deletes it once its workers are gone (a `cloud.warm_dropped` event, cause `replaced` or `deleted`; the `cloud.baked` event lists it under `kept`). That mark is held in memory: after a restart such a version stays until the next build or delete. `pitlane cloud` lists each version (ready, size in MiB as the provider bills it, commit) and a build running or failed (`--json`: `providers[].warm`); every build end is a `cloud.baked` event with the project, commit, version, size and the versions deleted. `pitlane cloud warm delete ubicloud P` deletes every version (one in use as above); a listing that failed shows as an error of its own (`list_error`).

**Booting from a prepared disk.** Only with the provider's `warm_boot: true` (off by default, and in any config saved before the setting): off, every worker boots from the release image, while prepared disks are still built, listed and deleted as above, and `pitlane cloud` says `warm_boot off` under them (`--json`: `providers[].warm_boot`). It is part of the cloud config (`pitlane cloud config set`), so it survives a restart, and a change applies to workers started by the loop's passes after it (one pass already under way uses the old value); a worker already booted from a disk runs on as it is. Building a disk with it off, checking the version, and only then turning it on keeps every worker off a version until it is checked. Going back to a release without the setting ignores it there: that release boots workers from a ready version, so delete the versions first (`pitlane cloud warm delete`) if they must not be used. With it on, a new worker boots from the newest ready version, built with the server's release, of the prepared disk of the project most of its jobs belong to (the first by name on a tie); else from the release image as above. It uses the loop's listing of the versions (every 10 minutes, and after each build or delete); a create lists them itself only when that listing is missing, waiting 3 s at most, or failed over a minute ago. When listing fails, the worker boots from the release image and `pitlane cloud` notes why. A version is dropped when a worker booted from it does not join within `boot_timeout` (or its VM fails before it joins), or when the provider refuses to boot from it but takes the release image for the same worker in the same pass: it is deleted at the provider (a `cloud.warm_dropped` event with its `cause`, and listed under *deleted at the providers*; the worker's reason names the version, e.g. `did not join within 10m0s; prepared disk … of web dropped (it may only have been slow)`), no worker boots from it again, and a failed delete is noted and retried each pass. The server keeps that mark in memory: after a restart, a broken version not yet deleted costs one more `boot_timeout`. `pitlane cloud` shows each worker's `IMAGE`: `prepared PROJECT`, `release` or `stock` (`--json`: `image` is the version's ref, `warm` the project). A worker from a project's prepared disk counts as having run that project lately, so the scheduler prefers it for that project's jobs.

**Start time.** `pitlane cloud starts [--limit N]` prints, for the latest workers that took a job, the time from the VM's creation to its first job's command, split into `BOOT` (creation to join), `LEASE` (join to the first lease), `SETUP` (the lease to the job's `services` phase, or to `running` without services: images, fetch, checkout) and `SERVICES` (to `running`), and the medians for prepared disks and the release (or stock) image. It reads the worker records (`created_at`, `joined_at`, `first_lease_at`, `warm`, `image` in `pitlane cloud --json`) and the newest 1000 `job.phase` events (`pitlane events --type job.phase --json`: the event's `machine` is the worker, `data.phase` one of `setup`, `services`, `running`). A machine reports its phase with each heartbeat, so a phase's time is late by up to one heartbeat. `--json` prints the rows (seconds).

| Field | Default | |
| --- | --- | --- |
| `enabled` | `false` | |
| `max_workers` | 2 | all providers together |
| `scale_up_when_wait_exceeds` | `1h` | a job counts, and a cloud worker may take it, only when your machines are predicted to start it after it has waited longer than this, the time it waited so far included (or, with no prediction, such as a job held by its class limit, once it has waited this long) |
| `cooldown` | `3m` | |
| `min_lifetime` | `0` | |
| provider `priority` | 0 | lower first |
| provider `max_workers` | the global cap | |
| provider `max_cpus` | none | the vCPUs of its workers together, e.g. the account's quota (Ubicloud: VmVCpu, 32 for a new project); a smaller size that fits is used, else none |
| provider `idle_timeout`, `boot_timeout` | `1m`, `10m` | |
| provider `warm_boot` | `false` | new workers boot from a ready prepared disk of their jobs' project (Booting from a prepared disk); off, from the release image |
| provider `sizes` | the provider's list | names to allow, with optional `cost_per_hour` and `limits` (class limits of a worker of that size, e.g. `{"full": 2}`, standing in for the settings limits on it; a change applies to running workers too) |
| `ubicloud.location` | `eu-central-h1` | |
| `ubicloud.machine_image` | `pitlane-worker` | the name of the image baked per release; workers boot from `<name>@<release>` |
| `ubicloud.boot_image` | `ubuntu-noble` | the stock image baking and the fallback start from |
| `ubicloud.bake` | `true` | `false`: never bake; workers install everything at boot |

## 6. Web UI

`pitlane serve` serves a web UI at `/` on the same address as the API (`http://pitlane.example.ts.net:7420/`). Log in by pasting a token: a personal admin token, a `submit` or `operate` token for people who run jobs, or a `read` token (`pitlane token create NAME --scope read`) for people who only watch: it sees every page and live logs, with env values hidden (keys shown, values as `••••`), and the UI offers it no actions (what `read` sees: architecture.md §6). Machine tokens cannot log in.

- **What it shows.** **Work** (pull requests and branches by stage, with checks, reviews, their jobs and the next release; see "GitHub for the Work view" below), the queue (running jobs; queued jobs by predicted start, each with why it waits and e.g. "starts ~3m on build-1"; recent jobs; filters by state, project, label and text; grouping by a label, branch or repo, e.g. `/?group=pr`; counts and a 24 h chart), each job with its title, description, branch and agent session, live log (ANSI colours, search, follow, download), attempts, outputs and its cost declared, learned, scheduled and measured, the **Agents** page (agent sessions and their jobs), machines with their capacity, projects with their version history, diffs and a YAML editor, **Profiles** (learned against declared cost per scope), the event log, settings, tokens and usage. <kbd>⌘K</kbd> jumps to a job by id or title; `g q`, `g w`, `g a`, `g m`, `g p` go to the queue, work, agents, machines and projects; `j`/`k`, Enter and `c` work in the queue.
- **Same operations as the API.** The UI is a client of the public `/v1` API. Every button calls an operation with the logged-in token's scopes, so the UI can do nothing a token could not do with the CLI. A `submit` token sees no admin pages, a `read` login sees every page and no action, and the server refuses what they may not do (403) if requested directly.
- **Live.** Pages update from the event stream; the job log streams as it is written.
- **Sessions.** Logging in (`POST /v1/session`) stores a session (only a hash of its id) for 30 days after the last visit, in an HttpOnly, SameSite=Strict cookie: `pitlane_session` over plain http on the tailnet, and `__Host-pitlane_session` (Secure, `Path=/`, no `Domain`) over TLS and always on `ui_listen`, since the tunnel in front of it terminates TLS. Forwarded-protocol headers (`X-Forwarded-Proto`, `Cf-Visitor`) are not trusted on the main address. The cookie authenticates the API for the browser; every state-changing request also sends the session's CSRF token (`X-Pitlane-CSRF`), and cross-site requests are refused. **Log out** ends the session; revoking the token ends all of its sessions at once.
- **Add a machine** on the Machines page creates an invite and shows its one-line install command (the join code goes in `PITLANE_JOIN_CODE`), the ways onto the server's network, and the `gh` and join-only variants; set `public_url` in `serve.yaml` so it shows the address machines should use.

The UI is embedded in the binary (`web/dist`, built from `web/` and committed); there is nothing else to deploy, and it loads nothing from other sites. Its Content-Security-Policy allows scripts only from the server. To change the UI, edit `web/src`, then `make ui` and commit `web/dist`; `cd web && PITLANE_DEV_SERVER=http://127.0.0.1:7420 npm run dev` serves it with live reload against a running server.

### Hosted-runner equivalent cost

**Admin → Savings** (`pitlane savings`, `savings.report`) shows what the runs would have cost on hosted CI runners, less what your machines cost. Each run that started and finished, and was not served from the result cache, is priced at the smallest runner of each provider with at least its declared CPUs and memory. Its run time is rounded up to whole minutes. Two windows are shown: the last 30 days, and the whole history. Runs outlive job retention as daily totals, so the whole history keeps counting.

The built-in providers are Linux x64 list prices, with the date they were checked. Replace them with `pitlane savings config set FILE`, starting from the JSON that `pitlane savings config` prints. To give a machine's monthly cost, run `pitlane savings machine build-1 1900 CZK`. A cost in another currency needs a rate: `pitlane savings rate CZK 21` means 21 CZK per USD. A machine with no cost counts as free. Machine costs are prorated by day, starting from the first recorded run.

### Keeping the approvals queue current

**Pending** skips requests whose evidence is from an older commit. Open **All** to find them and see drafts. Ask the agent to request approval again with current evidence. When sync sees a PR close or merge, it withdraws that PR’s pending request automatically.

For an early request, an admin can select **Withdraw** on the card and optionally leave a reason. The requesting token or an admin can also run `pitlane approvals withdraw --project web-app --pr 42 --reason "Preview is incomplete"`. This keeps the attachments and history in the same round without recording a decision or posting a comment.

### GitHub for the Work view

The **Work** page (`pitlane work`, `pitlane release next`, `work.list`, `releases.next`) shows each project's pull requests and branches by stage (building, testing, failed, ready, merged, released) and the next release. Pitlane's own jobs alone give it the branches it ran jobs for; for pull requests, checks, reviews and releases, connect the project to its repository and give the server a token.

1. **A fine-grained personal access token**, read-only, for the repositories of your projects (GitHub → Settings → Developer settings → Fine-grained tokens). Repository permissions, all **Read-only**:
   - **Metadata** (always on),
   - **Contents** (tags, commits, comparisons for releases),
   - **Pull requests** (pull requests and their reviews),
   - **Checks** (check runs; without it the sync counts commit statuses only, and `doctor` says so),
   - **Commit statuses**.

   Set an expiry you will notice: `doctor` warns from 14 days before it.
2. **The token file**, owned by the server's user and readable by it only (mode 0600): the server refuses any other, and `doctor` says why. The token is never sent through the API or stored in the database:

   ```sh
   sudo install -m 0600 -o pitlane -g pitlane /dev/null /etc/pitlane/github.token
   sudoedit /etc/pitlane/github.token          # paste the token
   echo 'github_token_file: /etc/pitlane/github.token' | sudo tee -a /etc/pitlane/serve.yaml
   sudo systemctl restart pitlane
   ```

   The server reads the file at every sync, so replacing its content rotates the token without a restart.
3. **`vcs` in the project** (`pitlane project apply`):

   ```yaml
   vcs:
     provider: github                  # the only provider so far
     repo: example-org/app
     default_branch: main              # default main
     release:
       convention: release-please      # or conventional-commits, or tags
       tag_pattern: "v*"               # release tags; e.g. "web-v*" in a monorepo
   ```
4. `pitlane doctor` checks the token (present, its expiry), and for each project that its repository and check runs are readable.

The server polls; it takes no webhooks, so it needs only outbound HTTPS to `api.github.com`. It reads open pull requests every minute and closed ones (of the last 14 days) and the release every 5 minutes; opening the Work page refreshes the open pull requests (at most every 15 s), and the rest when it is over a minute old. Requests are conditional (ETags): an unchanged answer costs nothing of the token's hourly rate limit. Below 50 requests left, or when GitHub asks it to wait, the sync pauses until the limit resets and the page says so. Without a token, or with one GitHub refuses, the page says "GitHub not connected" and shows Pitlane's own jobs.

`github_api_url` in serve.yaml replaces `https://api.github.com`: for GitHub Enterprise Server (`https://github.example.com/api/v3`), and for tests against a stand-in. It must be an absolute https URL without credentials, query or fragment (plain http is accepted only for a loopback address).

**Who sees pull requests.** A project's pull requests (the Work page, `work.list`, `releases.next`, also over MCP) are shown to the `operate` scope and above by default: titles, authors and branches of a private repository are not for every `read` login. Set `expose: read` in the project's `vcs` to show them to every login. A `read` login opening Work for a project it may not see is told so; with no project to see, the page is not in its sidebar.

**Approvals from a label, and decisions on the pull request.** `approval_label: needs-owner-ui` in the project's `vcs` asks for an approval of each pull request that gets that label (its title is the summary), so a person can ask too, not only agents. To post each decision as a comment on its pull request, give the server a **second** fine-grained token with **Pull requests: Read and write** (or Issues: write) for those repositories, in its own file (mode 0600, the server's user, as above) named by `github_write_token_file` in serve.yaml. It is used for that comment only; without it the server never writes to GitHub. The comment lists the decision's marks (numbered, with each one's screenshot and text, as code: no links or mentions), as many as fit under GitHub's size limit, never images: the marked screenshots stay on the server, for the agent and the UI.

**Issues from pull requests.** For a project with issues, the sync links each issue a pull request mentions (`WEB-12` in its title, description or head branch) and, when the pull request merges, sets `done` the issues it closes: "Fixes WEB-12", "Closes: WEB-12", "Resolves WEB-12" (also fix/fixed, close/closed, resolve/resolved) or the id in the head branch (`feat/WEB-12-login`), when it merges into the default branch after the issue was filed or imported. A plain mention or a negated one ("I don't think this fixes WEB-12") only links; ids in URLs, HTML comments (PR template placeholders) or code are ignored. Both are by `vcs` in the issue's activity; nothing is written to GitHub. Details: architecture, "Issues".

A repository with more than 1000 open (or recently closed) pull requests is read in part, most recently updated first: the page and `doctor` say "more pull requests than the sync reads".

### The UI through a tunnel, behind Cloudflare Access

To reach the UI from outside the tailnet (a phone, a colleague without Tailscale), put it behind a tunnel with single sign-on. Pitlane serves the UI and `/v1` on a second, loopback-only address for the tunnel, and logs people in from the identity provider's signed assertion. Machines and the CLI keep using the tailnet address.

```yaml
# serve.yaml
public_url: http://pitlane.example.ts.net:7420   # machines join here; needed to add machines through the tunnel
ui_listen: 127.0.0.1:3391              # loopback only; anything else is refused
auth:
  cloudflare_access:
    team_domain: example.cloudflareaccess.com
    audience: <AUD tag of the Access application>
    default_scope: read                # everyone the Access policy lets in: read, env values hidden
    scopes:                            # who gets more, by email (or group: see below)
      admin:
        emails: [owner@example.com]
    # apply_on_main: false             # true: also honour Access on the main (tailnet) address
```

1. **Access application.** In Cloudflare Zero Trust, add a self-hosted application for the UI's hostname (e.g. `pitlane.example.com`) with a policy that admits your people. Copy its Application Audience (AUD) tag into `audience`; `team_domain` is your team's `<team>.cloudflareaccess.com`.
2. **Tunnel.** On the server host: `cloudflared tunnel login`, `cloudflared tunnel create pitlane`, `cloudflared tunnel route dns pitlane pitlane.example.com`, then point the hostname at `ui_listen` in `/etc/cloudflared/config.yml` and install the service (`sudo cloudflared service install`):

   ```yaml
   tunnel: <tunnel id>
   credentials-file: /etc/cloudflared/<tunnel id>.json
   ingress:
     - hostname: pitlane.example.com
       service: http://127.0.0.1:3391
     - service: http_status:404
   ```
3. Restart `pitlane serve` and open `https://pitlane.example.com/`. Access signs you in; the UI shows your email and "signed in via Cloudflare Access" in the user menu, and **Log out** ends the Access session (`/cdn-cgi/access/logout`).

What Pitlane checks: the `Cf-Access-Jwt-Assertion` header (or the `CF_Authorization` cookie) must be an RS256 token signed by one of the team's keys, for `audience`, issued by `https://<team_domain>`, and within `exp` and `nbf`. The email header Access also sends is never trusted on its own. The person is then a logged-in user named by the email, with the highest scope that lists the email or one of its groups, else `default_scope`; without one they get 403.

- **Scopes.** Each scope lists `emails:` and `groups:`; a plain list (`admin: [owner@example.com]`) is read as emails. Access puts no groups in its token by default: only when the identity provider's groups are configured as a custom OIDC claim or SAML attribute, and then best effort, since Access trims custom claims past about 1 KB, so a person in many groups may arrive without them. List people who need `operate` or `admin` by email; use groups only for scopes it is fine to miss.
- **Signing keys.** They come from `https://<team_domain>/cdn-cgi/access/certs` (`certs_url` overrides it; it must be https, except on a loopback address for tests). They are refreshed in the background after an hour, and fetched when a token names an unknown key, one fetch at a time and at most once every 10 s, the first one included: a request whose key is known never waits, and an unknown key during those 10 s is refused at once. If the keys cannot be refreshed for 24 h, Pitlane stops trusting them and refuses every Access login (logged once as an error) until a fetch succeeds; token logins keep working.

- **Access on `ui_listen` only.** Access logins count on `ui_listen`, where the tunnel points. The main (tailnet) address ignores the assertion unless `apply_on_main: true`, for a proxy in front of it.
- **Access wins over a token session there.** A bearer token still wins over everything. But on `ui_listen` a valid Access login names the caller even when the browser still holds a token session (a shared browser): the menu says "signed in via Cloudflare Access", and the token session is ignored there, not ended. Without an assertion a token login (`POST /v1/session`) works on `ui_listen` as anywhere. Writes need the CSRF token of `GET /v1/session` and must come from the UI's own origin, since the browser sends the assertion on its own.
- **Approvals are decided through Access.** With Access configured, only a person's Access identity may decide an approval (`approvals.decide`): a token login, also an `operate` or `admin` one, is refused with `person_required` and keeps working for everything else. So give the people who decide `operate` (or `admin`) here, by email, and decide from the `ui_listen` URL (the main address too only with `apply_on_main`, from a browser without a token session there, which would win). Without Access, the UI's token login decides, and `pitlane doctor` warns that an agent holding an operate token could too.
- **What `read` sees.** Everyone Access admits gets `default_scope`. With `read` they see every page, live logs and outputs, but env values (project, scope, service and submit env) are shown as `••••`; tokens are admin only. Logs and outputs are not redacted: a job that prints a secret shows it to `read`.
- **Adding machines.** An invite created through the tunnel uses `public_url`; without it, the server refuses ("set public_url in serve.yaml so machines know the server's tailnet address"), since the tunnel's host serves no installer.
- **Only the UI.** `ui_listen` serves the UI and the `/v1` operations people use. Every `/v1` call there needs a login; the installer, downloads, `/healthz`, `/v1/schema`, joining and machine operations are not served on it, so machines cannot use the tunnel.
- `ui_listen` without `auth` serves the same, with token login only.

### Pair a phone

A phone pairs once and then has a token of its own. In the web UI, signed in as yourself, `devices.pair_start` gives a one-time code (10 minutes) and a `pitlane://pair?server=…&code=…` link to show as a QR code. The server in it is the public TLS address (`public_url`) when the server has one, since a proxy login in front of the web UI is no place for an app; the pin rides along for a self-signed certificate. Pairing needs the public TLS listener: started through the tunnel without one, it is refused. The phone sends the code to `devices.pair` (no token; on the public listener it counts against the limit for calls without one) and gets its token, shown once. Typed codes may be in lower case, without the dash, and with O for 0.

- The device's token is named `device:<id>`: what the phone does is done, and recorded, as that. Its scope is yours at most operate, so a phone never holds admin; a read-only person's phone is read-only. On every call it is held to what its person holds now: revoking your token (which also removes your devices and waiting codes), or taking your email out of serve.yaml `auth`, ends it; a lower scope lowers it. For a person the proxy signs in, that is the scope serve.yaml gives the email itself or the default, not one a group gives (a phone's calls carry no groups): someone whose only access is a group cannot pair a phone until their email is mapped.
- A device's token is not a person: it opens no web session, so it never starts a pairing or decides an approval.
- Only a person's web session starts a pairing (where a proxy logs people in, only a person it signed in), never a bearer token: an agent may hold any token. At most 5 unused codes wait per person.
- `devices.list` shows your devices (a device sees itself, an admin all, except on the public listener from outside `tls.admin_from`). `devices.revoke`, by you, the device itself or an admin, ends its token and push registration at once; so does `tokens.revoke` of its token.
- The phone registers for push with its own token (`devices.update`: its APNs token, `sandbox` for an Xcode build or `production`, and what it is told about). The push token is never shown again.

### The owner decides when: pause and schedule

Whoever sits at a machine can keep it from taking jobs, without any server token. On the machine:

```sh
pitlane availability                                     # what it does now
pitlane availability pause                               # no new jobs; running ones go back to the queue now
pitlane availability pause --finish                      # no new jobs; running ones finish
pitlane availability pause --for 2h                      # ends by itself (paused_until in the file)
pitlane availability resume
pitlane availability schedule "Sun-Fri 18:00-08:00, Sat-Sun"   # takes jobs only then, in local time
pitlane availability schedule "..." --on-stop finish     # when a window ends, let running jobs finish
pitlane availability schedule --clear
```

On a Mac with the menu bar app (a join link's Mac command installs it), This Mac at the top of its menu does the same without any sign-in ([the app](macos-app.md)). On Windows (the join link's installer) the owner gets a Pitlane icon next to the clock: green while it takes jobs, grey when paused, blue outside its working hours, orange when something needs attention. Its menu pauses (now, after the running jobs, for an hour, until 08:00), resumes, and sets working hours in a weekly grid (hours with minutes stay as text). It starts at the owner's sign-in (the task "Pitlane tray") and runs as the owner, not elevated; hiding it changes nothing. The same works as `pitlane pause`, `pitlane resume`, `pitlane schedule "…"` and `pitlane status` in any PowerShell or cmd window of the computer's owner, without administrator rights: both write `C:\ProgramData\Pitlane\control\availability.yaml`, which the Linux system reads through a read-only mount; it uses the Windows time zone.

The settings live in `availability.yaml` next to the agent's config (`availability_file` in `agent.yaml` moves it). The agent reads it every 15 seconds. A schedule is comma-separated entries of days (`Mon`, `Mon-Fri`, `Sat-Sun`, `daily`) and an optional `HH:MM-HH:MM`; a range that ends before it starts runs past midnight (`Sun-Fri 18:00-08:00` is every evening from Sunday to Friday until 08:00 the next morning, so with `Sat-Sun` it covers all nights and the weekend). When a window ends, running jobs go back to the queue by default, so the computer is free on time; a job stopped for the owner goes back to the queue at once and the attempt does not count against `max_attempts` (a server older than the agent requeues it when its lease expires, as a counted attempt). While the owner keeps it from working, the scheduler counts the machine offline: nothing waits for it. If `availability.yaml` does not read, the agent keeps its last setting (and takes no jobs if it never read it). `pitlane machines` and the Machines page show "paused by its owner" or "off schedule until …". An admin's drain, pause and budget (§7) still apply on top.

## 7. Drain, pause, remove

```sh
pitlane machines                    # state, host use, budget, free capacity, running jobs
pitlane machine drain mbp-alice    # finish running jobs, take no new ones
pitlane machine pause mbp-alice    # the same effect, for a short break
pitlane machine resume mbp-alice
pitlane machine budget mbp-alice --cpus 4 --memory 8GiB   # set its budget on the server (--reset: its own again)
pitlane machine remove mbp-alice   # forget it and revoke its token; its running jobs are requeued
```

`pitlane machines --json` and the Machines page show who last drained, paused or resumed a machine and when (`state_by`, `state_at`). `resume` also lifts a quarantine (§5, Quarantine).

To retire a machine: drain it, wait until `pitlane machines` shows no jobs on it, `remove` it, then on the machine run `pitlane machine leave`. This stops and removes the LaunchAgent or systemd unit and the agent config. Docker volumes (git mirrors and caches) stay; remove them with `docker volume ls -q --filter label=dev.pitlane.agent=mbp-alice | xargs docker volume rm`.

## 8. Upgrade

Upgrades do not stop the queue.

- **Server:** on the server host, `sudo GH_TOKEN="$(gh auth token)" pitlane upgrade [--version vX.Y.Z]`. It fetches and verifies the release (`release fetch`), installs its binary in place of the running one, and restarts the `pitlane` service. The restart takes a second or two, well inside the lease TTL, so running jobs carry on and agents and `pitlane wait` retry. `--no-restart` installs the binary without restarting the server. By hand: `release fetch`, replace the binary, `sudo systemctl restart pitlane`.
- **Machines** upgrade by themselves to the release the server holds. `release fetch` records its version in `VERSION` in the downloads dir; the server offers no release newer than its own, so machines start only once the server runs it. At most `upgrade_parallel` machines upgrade at a time (setting, default 1); the others keep taking jobs. An upgrading machine:
  1. downloads its platform's binary from the server, checks it against the signed `SHA256SUMS` and that it reports the release's version, all while still taking jobs (`downloading`);
  2. takes no new jobs and lets its running jobs finish (`draining`);
  3. tells the server, puts the binary in place of its own and starts it in the same process (`installing`; same pid, so systemd and launchd see no restart).

  Until a machine upgrades it keeps running jobs on its own release. The server keeps the previous releases' files (`release_keep`), so it loads its own base image, and it builds the project images keyed for its release's base (jobs submitted before the fetch). An image keyed for the new release's base (jobs submitted after the server restarted on it) it may not build (the server answers `base_mismatch`), and it hands the job back at once instead of waiting for a builder. When an upgrade of that machine is coming (the server holds a newer release and `agent_upgrades` is on, even if it is not its turn yet), the server requeues the job without counting the attempt, excluding the machine or spending an infrastructure retry, and does not offer it to that machine again until it runs another release: an upgraded machine runs it, or this one once it upgrades (the job shows "waiting for <machine> to upgrade"). So the machine neither loops on the job nor holds its drain. The hold lasts only while that upgrade is still coming: it ends when `agent_upgrades` is turned off, when the machine reports its upgrade failed, when the server no longer runs a release newer than the machine (e.g. fetched with `--no-restart`), and at the latest 3 hours (3 × the upgrade retry interval) after the first hand-back. The job then goes to that machine again; if it still may not build the image, the attempt ends as an infrastructure error as below. With no upgrade coming the attempt ends as an infrastructure error, which the server retries on another machine, without a strike toward the machine's quarantine; if no other machine could run it, the job ends in error. Agents from before this (v0.9.5 and older) report an infrastructure error instead of handing the job back; the server treats it the same way.

  A new release changes the key of every project image (they are built on the release's base), so the first jobs after a server upgrade need new images. A machine that may not build (a Linux machine without `cgroup_parent` or `allow_unbounded_builds`, for example a cloud worker; one that `build_labels` leaves out; one with its own `helper_image`) waits up to 10 minutes for another machine to build the image. If none does, it hands the job back: the attempt ends as an infrastructure error without a quarantine strike, and another machine runs the job (`infra_retries`, default 2; cloud overflow starts a new worker rather than counting on the one that handed it back). If no other machine can run it, the job ends with an error. So a job survives about half an hour while the machines that build upgrade and build.

  `pitlane machines` (VERSION) and the Machines page show each step. If an upgrade fails before it installs (for example, the agent cannot write its own binary because it was installed with sudo into `/usr/local/bin` while the agent runs as you), the machine never stops taking jobs, shows the error, and tries again an hour later. Re-run the install command to fix it. A machine that installed but does not come back on the new version keeps its turn, so a release that does not start stops the rollout at the first machine; fix that machine by hand (below), or restart the server to release its turn. `agent_upgrades off` cancels upgrades still downloading or draining and starts no new ones. Agents older than this feature are not upgraded: re-run the install command on them once. A development build (`v1.2.3+<commit>`) upgrades only to a newer release than the one it is built from; `dev` never does.
- **By hand**, for a machine: drain it, re-run the install command, then resume it. On a machine that already joined, the installer replaces the binary and `machine join` restarts the agent; the join code is not used, so an expired one works. Or replace the binary, restart the agent, and resume:
  - macOS: `launchctl kickstart -k gui/$(id -u)/dev.pitlane.agent`
  - Linux: `sudo systemctl restart pitlane-agent` (or `systemctl --user restart pitlane-agent`)

  On start the agent removes containers, networks and workspace volumes left over from jobs it no longer holds. It loads the new release's `pitlane-base` from the server for its first job. Project images built with `build:` are keyed by the base image too, so the first job of each project after an upgrade builds its image again.
- Check with `pitlane version` and `pitlane machines`.
- **The macOS menu bar app** is not upgraded with the agent: re-run the installer with `--app`.

## 9. Backup and restore

All state lives in `data_dir` (`/var/lib/pitlane`):

| Path | Contents |
| --- | --- |
| `pitlane.db` (+ `-wal`, `-shm`) | jobs with their outputs, projects and versions, settings, machines, tokens (hashed), events, the pull requests and release state synced for the Work view |
| `git/` | one bare mirror per project; snapshot commits of dirty work trees exist only here |
| `images/` | project images the machines built (`<org>/<project>/<key>/<platform>.tar` and `.json`); machines can build them again, so a backup may skip them |
| `caches/` | synced cache entries (`<org>/<project>/<cache>/<name>`); machines push them again, so a backup may skip them |
| `logs/` | job logs |
| `admin.token` | the bootstrap admin secret |
| `cloud.key` | seals the cloud providers' credentials: without it they must be entered again |
| `csrf.key` | keys the CSRF tokens of people logged in through `auth` (without it, they reload the UI once) |
| `tls/` | the public listener's self-signed key and certificate (`tls.self_signed`): without `key.pem` the server makes a new key, and every machine pinned to the old one needs a new invite |
| `acme/` | the ACME account and certificates (`tls.acme`); fetched again if lost |

Online backup (safe while the server runs; SQLite's backup API respects WAL):

```sh
sudo install -d -o pitlane -m 0750 /var/backups/pitlane
sudo -u pitlane sqlite3 /var/lib/pitlane/pitlane.db ".backup '/var/backups/pitlane/pitlane.db'"
sudo tar -C /var/lib/pitlane -czf /var/backups/pitlane/files.tgz git logs admin.token csrf.key $(test -f /var/lib/pitlane/cloud.key && echo cloud.key) $(test -d /var/lib/pitlane/tls && echo tls)
```

Offline backup: `systemctl stop pitlane`, copy the whole `data_dir`, `systemctl start pitlane`.

Restore: stop the server, put the files back in `data_dir` (owned by `pitlane`), and start it. Machines keep working: their tokens are in the database.

## 10. Disk use

What grows, and what bounds it (settings via `pitlane settings`, agent fields in `agent.yaml`):

- **Job logs** (`logs/`): at most `log_max` per job (setting, default `32MiB`, all attempts together). The server keeps the first `log_max` bytes, then writes one `[pitlane] log truncated at N bytes` line and drops the rest of the job's output; its own lines (requeued, passed, …) still follow. Write long reports to `$PITLANE_OUT` instead, which has its own cap (`outputs_max`).
- **Finished jobs** (database rows with their outputs, and their log files): kept for `retention` (setting, default `30d`; `0` keeps everything). Once an hour the server deletes jobs that ended longer ago and logs one summary line. Queued and running jobs are never deleted. A deleted job's run time is kept in a daily total for the savings report. Events (the audit log) are kept.
- **Job outputs** (in the database, in a table of their own, `job_outputs`): at most the scope's `outputs_max` per job (default `1MiB`), kept with the job for `retention`, or shorter with `outputs_retention` (setting, e.g. `7d`; default `0`: as long as the job). Then the hourly pass deletes the outputs of jobs that ended longer ago; the jobs and their logs stay, and show no outputs. Those of a passed job stay at least `cache_ttl`, while it may answer later jobs. A cache hit keeps its own copy, by its own age. If `cache_ttl` is raised later, a job whose outputs are gone answers no later one. The first pass after setting it deletes one job's outputs at a time, with rests, so it may take some minutes. Outputs are meant for small results: at several MiB per job they are most of the database file and of its backup. Only `outputs.get` reads them. Large files belong in a synced cache or an image, not in outputs. The pages of deleted outputs are used again, but the file does not shrink by itself.
- **Upgrading from v0.12 or older**, which kept outputs in the job's row: the server moves them in the background after its first start (`moving job outputs out of the job rows` in the log, then `moved … jobs=N took=…`), newest jobs first, one job per transaction. It answers meanwhile, outputs can be read all along, a restart goes on where it was, and the file grows by a few MiB, not by a second copy. After a downgrade, v0.12 runs as before but shows no outputs for jobs already moved (nor for their cache hits); they are back after the next upgrade, for a hit made meanwhile as long as the job it was cached from is kept. A job whose outputs cannot be moved is logged with its `seq` and tried again at the next start; the others go on.
- **Git mirrors** (`git/`): in the same pass, the server drops a mirror's record of every commit that no stored job uses and that nobody has uploaded, negotiated or submitted within `retention`, then runs `git gc --prune=now` on that mirror (only on Pitlane's own mirrors, only when it dropped something). Ancestors of kept commits stay.
- **Images** (`images/`): each image a project builds is stored once per key and platform, as the `docker save` tar of the whole image (base layers included, so typically a few hundred MiB). An upload is refused above `image_max` (default `8GiB`). Once an hour the server deletes images not used (submitted, built or loaded) within `image_retention` (default `14d`; `0` keeps every image), but always keeps each project's newest `image_keep` keys per platform (default 3), images being built and images a queued or running job needs. `images_total_max` (default `50GiB`; `0` no cap) caps them all together: past it, after each upload and hourly, the least recently used go first (again never one an unfinished job needs). Unfinished uploads are cleared at start and after 6 hours. Plan for about `image_keep` × platforms × image size per project, plus what changed within `image_retention`, within `images_total_max`; `pitlane doctor` shows the disk images take and each project's last build, `pitlane images` lists them, and `pitlane images delete <key>` removes one (the next job that needs it builds it again).
- **Synced caches** (`caches/`): the entries machines push from the `sync` directory of a shared cache after a passed job (architecture §4, Synced caches). One entry is at most `cache_entry_max` (default `1GiB`); all together are capped by `cache_sync_max` (default `20GiB`; `0` no cap): past it, after each upload and hourly, the least recently used go first (an entry counts as used when it is stored or served). Machines hold their own copies in their cache volumes, kept for `volume_retention`. `pitlane caches` lists them per project (entries, size, last used) and `pitlane doctor` shows the disk they take. To drop a project's, delete its directory under `caches/`.
- **Approval attachments** (`attachments/`): screenshots and videos agents attach for approval (architecture §11), and to issues (§12, under the same caps; approval retention never deletes an issue's). One file is at most `attachment_max` (default `25MiB`), one project's at most `attachments_project_max` (default `2GiB`), all of them `attachments_total_max` (default `10GiB`); an upload past a cap is refused, never evicting evidence (`0` lifts a project or total cap). Once an hour the server deletes approvals decided, or whose pull request closed or merged, more than `approval_retention` ago (default `14d`; `0` keeps them), and drafts untouched that long, with their files; and files no approval names once 6 hours old. A decision with marks on screenshots (architecture §11) keeps a copy of each marked screenshot with the marks drawn on it, a PNG next to the original: these copies count against `attachments_project_max` and `attachments_total_max` like uploads (a copy that would not fit is not kept; the decision and its marks are), and go with the approval (or the screenshot, when it is deleted). `pitlane doctor` shows the disk they take.
- **Pull requests** (the Work view): merged and closed ones are deleted 14 days after they closed, and anything no sync wrote for 7 days (a project whose `vcs` was removed) in the same hourly pass, whatever `retention` says.
- **Machines:** each agent keeps a git mirror volume per project (`pitlane-git-<hash>`) and the project's shared cache volumes (`pitlane-cache-<hash>`; per-job caches go with their job). It removes those no job has used for `volume_retention` (agent config, default `14d`; `0` keeps them), checking hourly while it runs no job, and at start. While its disk is below `min_free_disk` it checks every 10 minutes and removes those unused for 24 hours (or `volume_retention`, when shorter; also when it is `0`), images included. When each was last used is kept in `volumes.json` in the agent's `work_dir`. It only considers volumes labelled with its own name and `install_id` and `dev.pitlane.mirror=1` or `dev.pitlane.cache=1`; other images and anything else are left to you. Images it built or loaded (`pitlane.local/<org>/<project>:<key>`) stay on the machine for the next job; their tags go once unused for `volume_retention` too, by exact tag (the image itself only when nothing else holds it). Mirror and cache volumes named after the project by earlier versions (`pitlane-git-<project>`, `pitlane-cache-<project>-<name>`) carry the same labels, so they are removed the same way once unused for `volume_retention`. In the same pass (unless `volume_retention` is `0`) it removes the base images of releases older than its own (`pitlane-base:<release>`, loaded for an earlier release's jobs, a few hundred MiB each), by exact tag: an image stays while a project image built on it or a container holds it. Its own release's, `pitlane-base:latest`, a development build's and newer releases' (another agent on the same runtime, mid-upgrade) stay.

## 11. Troubleshooting

Start with `pitlane doctor`: on the server it checks the database, disk space, git, projects, online machines, the clock and, with the Work view connected, the GitHub token and repositories. On a machine it also checks the agent config, the Docker socket and Tailscale. Every failing check prints a `next` step.

| Symptom | Check | Usual fix |
| --- | --- | --- |
| Job stays `queued` | `pitlane jobs` shows why in REASON (`needs 5 CPU`, `needs label arm64`, `full class at limit on every machine`, `hukot runs 1 full and its host is not quiet (load 12.3)`, `held for #3`, `starts ~3m on build-1`, `waiting for a free job slot on NAME`); `pitlane machines`: is any machine online and `active`, with enough `free_cpus`/`free_memory`, a free job slot if limited, and HOST memory to spare? | Resume or add a machine, lower the scope's cost, raise the budget, add the label; for host memory, free memory on that machine, wait, or `--respect-host-memory off` |
| Machines look busy but run little | `pitlane profiles`: declared costs far above the measured ones (`doctor` warns) | Lower the cost in the project config; the scheduler already packs by the measured cost after 3 passed runs |
| Machine shows offline | On it: `pitlane doctor`, the agent log, `tailscale status`, `docker info` | Start OrbStack/Docker, sign in to Tailscale, restart the agent |
| Installer: the server does not answer | `tailscale status`: is the server shared with you, or are you in its tailnet? | Accept the server's share link (own tailnet) or sign in to the server's tailnet; check the URL (`public_url`) |
| Installer: no `pitlane-<os>-<arch>` to download | `pitlane doctor` on the server (`downloads`) | `pitlane release fetch` on the server |
| `machine token` fails in `pitlane doctor` | `pitlane machines` on your computer: was the machine removed? | Re-run the installer with a new invite code; it joins again |
| `helper image` fails in `pitlane doctor` | `pitlane doctor` on the server (`downloads`): are the `pitlane-base-linux-*.tar` files there? | `pitlane release fetch` on the server; the server and the machine must run the same release |
| Job `error`, reason `image build failed: …` | The job log's `[pitlane] build:` lines | Fix the Dockerfile; a build that needs more time gets `build_timeout` (setting) |
| A job waits with `[pitlane] image … is building on <machine>` | That machine's job log | Nothing: it loads the image once that build is uploaded; if that job ends or its machine goes away, the build lease ends with the job's lease and another machine builds |
| Job requeued or `error`: `image … is not built, and no machine that may build it did` | Which machines may build (`pitlane doctor` on each: `image builds`); are they online, or upgrading? | Give one machine `cgroup_parent` (§5), or let the building machines finish their upgrade; the job is handed to another machine up to `infra_retries` times |
| Job `error` with a pull reason | `docker pull <image>` on that machine | Build the image from the repository instead (`build:`, §3); or make the image pullable from that machine, for its architecture (`linux/arm64` on Apple silicon) |
| Job requeued or `lost` | The job log has `[pitlane] … lost the lease; requeued` | The machine slept or lost the network; raise `max_attempts` or keep it awake |
| Job requeued with `[pitlane] out of memory at …; retrying with …` | The job (or a service, `[pitlane] service db: out of memory …`) used more than its learned memory × `memory_limit_factor`; it runs again at its declared memory (the attempt does not count) | Nothing, if it is rare. If it repeats for a scope, raise `memory_limit_factor` or `memory_headroom`; `pitlane settings set --memory-limit-factor 0` restores the declared limits |
| `pitlane machines`: `active (unhealthy: no jobs)` | The reason below the table (`Docker not responding: …`); on the machine, `docker info` | Start Docker Desktop, OrbStack or the Docker service; the machine takes jobs again within one report (about 15 s) |
| `pitlane machines`: `active (quarantined for 12m)` | The reason below the table, and the jobs with `[pitlane] infrastructure error on …` | Fix the runtime on that machine (`docker info`, free disk, restart Docker), then `pitlane machine resume NAME`; or wait for its trial job |
| Job `error` with `(no other machine can run it)` | Its log: `[pitlane] infrastructure error on …` | Every machine with its labels failed it before its command started: fix those machines (above), then submit it again (`pitlane retry GROUP --shard I` for a shard) |
| A job waits with `mac-bob has 4GiB free disk, needs 15GiB` | The disk that machine's jobs fill (on a Mac the Docker VM's; on a Windows PC, capped by the Windows drive's free space) has less free than `min_free_disk`; it takes no new jobs until there is room | Free space in the runtime: `docker system df`, then `docker image prune`, `docker builder prune` (on a low disk Pitlane prunes only its own volumes and images, those unused for 24 hours), or grow the VM's disk (under WSL2, free space on the Windows drive). The machine takes jobs again once a measurement shows room: on Linux at its next report (about 15 s), on a VM within 5 minutes (right after the agent's own prune) |
| Job `failed` with `out of memory` (exit 137) | It needs more than its declared memory | Raise the scope's `cost.memory` |
| Job `error`: `service db not ready after 60s (last check: …)` | The last check's result (`exit 127`: the command is missing from the service's image; `HTTP 302`: redirects are not followed; `did not finish within 10s`: the command hangs) and the service's last log lines in the job log | Fix the service or its check (`http` runs inside the service, so `localhost` is the service; `tcp` connects to its name); raise `ready.timeout` for a slow start, up to the job's timeout |
| Job `error`: `service db exited before it was ready (exit N)` or `service db out of memory` | The service's last log lines in the job log | Fix the service's image, command or env |
| Agent log: `warning: helper image … lacks bash, curl` | `helper_image` in `agent.yaml` | Use `pitlane-base`, or add the programs to your helper image |
| Log ends in `[pitlane] log truncated` | The job printed more than `log_max` | Print less, write reports to `$PITLANE_OUT`, or raise `log_max` |
| Work page: "GitHub not connected" | `pitlane doctor` (`github token`, `github <project>`) | Set `github_token_file` and check the file is readable by the server's user; give the token read access to the repository (§6) |
| Work page: "Work is not shown to this login", or `forbidden` from `work.list` | The project's `vcs.expose` (default `operate`) | Use an operate login, or set `vcs.expose: read` in the project |
| `doctor`: "github_token_file is open to the group or others" or "belongs to uid" | `ls -l` the file | `chmod 600` it and `chown` it to the server's user |
| Work page: checks counted from commit statuses only | `pitlane doctor` warns "check runs are not readable" | Grant the token **Checks: read** |
| `forbidden` | `pitlane tokens` | Use a token with the right scope |
| `commit_missing` from an adapter | | Upload first (`git.negotiate` + `git.upload`), or use `pitlane submit --snapshot`/`--commit` |
| Server does not start | `journalctl -u pitlane` | `listen` must be a tailnet or loopback address; Tailscale must be up (`tailscale ip -4`) |
| Leftover containers | `docker ps -a --filter label=dev.pitlane.agent=<machine>` | Restart the agent; it sweeps everything it no longer holds |

Logs: server `journalctl -u pitlane`; agent `~/Library/Logs/pitlane-agent.log` (macOS) or `journalctl -u pitlane-agent` (Linux); a job `pitlane logs <job> -f`; state changes `pitlane events -f`.
