# Screens

`pitlane screens` takes screenshots of a project's routes or stories at your work tree, uncommitted changes included, in seconds. A **screens machine** keeps warm copies of the project (**slots**). Each slot has its dependencies installed and its dev server running. A request's change arrives as a patch on its base commit and goes to one free slot. A headless Chrome captures every target in parallel. No job, container or build is involved.

```sh
pitlane screens --route /dashboard/invoices --state empty --baseline origin/main
```

| flag | |
|---|---|
| `--route PATH`, `--story ID` | what to capture (repeatable) |
| `--state S` | the app's data state, passed to the app in a header (repeatable; default `default`) |
| `--theme light\|dark`, `--device desktop\|mobile` | repeatable; default both. `desktop` is 1440x960, `mobile` is 390x844 |
| `--mode auto\|fixtures\|db` | `auto` picks `db` when the change touches `db_paths`, otherwise `fixtures` |
| `--baseline REF` | compare each picture with the same target at REF: `diff_pct`, plus a diff picture |
| `--flow FILE` | JavaScript run in each page before its capture, as the body of an async function (click, type, wait) |
| `--no-cache`, `--out DIR`, `--wait S`, `--json` | skip the cache; save the pictures; seconds to wait (default 120, at most 600); print the JSON result |

Exit codes:

- `0`: every picture was taken.
- `1`: some pictures failed; their errors are listed.
- `2`: an error, including `screens_timeout`.
- `5`: unavailable. `no_screen_worker` means no screens machine is online. `screens_warming` means none has the project warm yet; one is being warmed, so retry in a minute or take the screenshots another way.

The HTTP API is `POST /v1/screens` (`screens.capture`); the pictures come from `GET /v1/artifacts/{id}`. The MCP tool is `pitlane_screens`. `pitlane attach --artifact art_…` puts a picture in an approval round without downloading it.

## How a capture runs

1. The CLI sends the merge base of `HEAD` and `--base` (default `origin/main`) to the server, uploading it if missing. The change (tracked and untracked files) goes as a `git diff --binary`, gzip+base64.
2. The server looks up each picture in the cache. The key hashes the project, its spec version, the target, the mode, the flow, the base commit and the patch, or the target's `closure_hash` when the caller passes one. Found pictures return at once.
3. The rest go to the screens queue as one **run**. A screens machine with a free, warm slot of the project takes the run. The slot fetches the commit if it lacks it, resets to it and applies the patch. It waits `settle_ms` for the dev server's file watcher. It creates the run's database in `db` mode. Then it captures every target in parallel and uploads the pictures.
4. The server stores the pictures (`<data>/screens/<org>/`, kept 14 days after their last use) and computes the diffs with the baseline. It answers with the timings: `patch_sync`, `compile`, `data_setup`, `capture` and `diff_and_upload`.

## Many requests at once

Agents may ask at the same time. Nothing a request changes reaches another:

- **One slot per run.** A run holds its slot exclusively, from the checkout until after the reset. A machine takes a run only while it has a free slot, and at most one run per free slot. The run's deadline is what is left of its request's wait. A machine that stops reporting a run it holds (it polls every second while busy) loses it after 15 s, and the run goes back to the head of the queue. An agent that restarts kills the dev servers its slots left running, recorded in each slot's state file with their start time, and hard-resets those slots first. One agent at a time may use a work dir (a lock file).
- **First in, first out.** Runs beyond the free slots wait in a queue on the server, oldest first. This is the screens queue, not the job scheduler: runs take seconds, need a warm slot and are answered in the same request. Each answer carries `queue_position` (runs ahead when it was queued), `wait_estimate_ms` and `queued_ms` (how long it actually waited). `GET /v1/screens/queue?project=P` (`screens.queue`) shows the wait beforehand, and `pitlane screens` prints it on stderr when runs are ahead. A request that is not taken within its wait fails with `screens_timeout` and the queue it saw.
- **Reset after every run.** The slot runs `git reset --hard <base>` and `git clean -fd`, and removes the ignored files its patch added. It then checks that `git status` shows nothing, and asks the dev server's `health_path` again. The dev server sees the files go back and drops what it built from them. If the reset, the check or the health check fails, the slot is recycled: its servers are stopped, its worktree is made again, and its dev server is started again before the slot takes another run.
- **A fresh browser context per picture.** Every capture has its own browser context, with its own cookies, storage and cache, opened for it and disposed after it. `auth_seed` runs in each one. When the dev server reloads a page while it is being captured (a file watcher that saw the patch late), the capture starts over.
- **Timeouts free the slot.** When a request's wait runs out, the machine's run reaches its deadline at the same moment. The run stops its captures, which closes their contexts, then resets the slot and releases it. An upload after that is refused (`stale_lease`), which also stops the run.
- **Identical pictures are taken once.** When two requests ask for pictures with the same cache key at the same time, one takes them and the other waits for them. If the first fails, the second takes them itself. `no_cache` requests neither wait for nor share pictures. Different patches have different keys, so they never share a picture.

`TestScreensConcurrencyStress` (`internal/agent`) proves this end to end. It sends 8 requests at once, each with a different diff, to 2 slots. It checks that every picture shows its own request's change, that no more than 2 runs ran at once while the other 6 waited in the queue, and that the slots are clean afterwards. `TestScreensViteStress` does the same on a Vite app of 300 modules (run it with `PITLANE_SCREENS_BENCH=1`).

## The project's `screens:` block

```yaml
screens:
  web_dir: web
  dev_cmd: bunx vite --host 127.0.0.1 --port {port} --strictPort
  install_cmd: bun install --frozen-lockfile
  health_path: /
  fixture_env: {APP_SCREEN_FIXTURES: "1"}
  db_template: app_screens_seed
  db_paths: ["supabase/migrations/**", "**/*.server.ts"]
```

| key | |
|---|---|
| `dev_cmd` | starts the dev server that stays up in each slot; `{port}` (also `$PORT`) is its port on 127.0.0.1. Required |
| `web_dir` | where the commands run, relative to the repository (default `.`) |
| `install_cmd`, `install_on` | installs dependencies when a slot is made and whenever an `install_on` file changes (default: `package.json` and the usual lockfiles, at the root and in `web_dir`); the dev server then restarts |
| `health_path` | fetched until it answers below 500, for up to 5 minutes (default `/`). A request is not given up while the dev server compiles its first answer |
| `storybook_cmd`, `story_path` | a story server, started when a story is first asked for; `story_path` defaults to `/iframe.html?id={story}&viewMode=story` |
| `auth_seed` | a path opened in each capture's context before the page, to set the cookies a signed-in page needs |
| `env`, `fixture_env` | set on the servers; `fixture_env` in `fixtures` mode only |
| `db_template`, `db_paths` | `db` mode: each run gets `CREATE DATABASE job_scr_… TEMPLATE <db_template>` on the machine's Postgres, dropped after it. `PITLANE_SCREENS_POSTGRES` on the server is the DSN, and the database's name comes in a header. `auto` picks `db` when the patch touches a `db_paths` glob |
| `headers`, `query` | sent with every request of a capture; `{state}`, `{theme}` and `{db}` are replaced. Default headers: `X-Pitlane-Screen-State`, `X-Pitlane-Screen-Theme` and, in `db` mode, `X-Pitlane-Screen-Db` |
| `ready_selector`, `wait_for` | CSS selectors that must match an element before a route's capture (e.g. the loaded sidebar). Not used for stories |
| `loading_selector` | what a route shows while it loads: no visible element may match it at the capture. Default: `[aria-busy="true"]`, `[data-loading]` (unless `"false"`), `[class*="animate-pulse"]` skeletons (also `motion-safe:animate-pulse`) and `[role="progressbar"]` without `aria-valuenow`. Setting it replaces the default. Not used for stories |
| `ready_timeout_ms` | how long a route or story may take to become ready (default 15000, at most 60000) |
| `prime_routes` | routes each slot opens once its dev server is up, so their modules are compiled before a capture needs them; the routes captured lately are primed too (at most 16) |
| `settle_ms` | milliseconds to wait after writing a patch (default 200) |

A capture waits for the page's load event, for Chrome's network idle (no request open for 500 ms, WebSockets aside), for fonts, then until the page is **ready**: the ready selectors match and no loading marker is visible. When a marker was visible, the capture also waits until the page has shown none for 250 ms and no request has been open for 300 ms since. Then it waits two frames and takes the screenshot, which draws a fresh frame. Right after it, the ready check runs again: a page whose loading markers came back in between (a refetch) is waited for and taken again, at most twice. A page that is not ready within `ready_timeout_ms` is opened again. If it is still not ready, its picture fails with what was still loading, for example `the page was not ready within 15s, nor within 15s after opening it again: still loading: 2 visible elements div.bg-accent.motion-safe:animate-pulse ([class*="animate-pulse"])`. The command then exits 1. A placeholder picture is never returned as a success. Animations and transitions are off, and `prefers-reduced-motion` is set.

A story is ready by Storybook's own state instead: its current render has completed (loaders, play function and animations done), or, for a Storybook without that state, its preview shows the story. The project's `ready_selector`, `wait_for` and loading markers are for the app's routes and are not applied to stories, since a story often shows a component's loading state on purpose. A story that fails to render fails at once with Storybook's error, for example `the story failed to render: Cannot read properties of undefined`; an unknown story id fails with `Storybook has no story at this URL`.

The servers run with `PITLANE_SCREENS=1`, `PITLANE_SCREENS_MODE` (`fixtures` or `db`), `PORT` and a short list of the agent's variables (`PATH`, `HOME`, `USER`, `LANG`, `TZ`, `TMPDIR` and a few more), plus `screens_env` and the spec's. The agent's token and runtime settings are not passed.

## Setting up a screens machine

Screens are off on every machine unless its `agent.yaml` sets `screens_slots`. Use a machine that is always on: a machine that already runs jobs is fine (below). A cloud overflow worker will not do: it is deleted when idle, so it never stays warm.

**Trust.** Slots run the project's dev server as **host processes** of the agent's user, not in containers, so that a patch is on screen in a second or two. Give `screens_slots` only to machines you would let run the project's code outside a container: a dedicated VM or user.

What it needs:

- `git`, and the project's toolchain on `PATH` (node or bun).
- A headless Chrome. The agent looks for `chrome-headless-shell`, then Chromium and Google Chrome, then Playwright's download cache. `npx @puppeteer/browsers install chrome-headless-shell@stable` or `npx playwright install chromium-headless-shell` installs one; `screens_chrome` names it explicitly.
- For `db` mode, a Postgres the agent's user may create databases on, holding the project's template database.

`agent.yaml`:

```yaml
screens_slots: 2            # warm slots per project (0 or absent: off; at most 16)
screens_tabs: 4             # captures at once across slots (default 4)
screens_chrome: ""          # the browser binary, if it is not found
screens_postgres: postgres://screens@127.0.0.1/postgres   # db mode; omit for fixtures only
screens_env:                # added to every slot command (e.g. the toolchain's PATH)
  PATH: /home/screens/.bun/bin:/usr/local/bin:/usr/bin:/bin
```

Alternatively, pass `pitlane agent --screens-slots 2`. Restart the agent after changing it. The agent log then shows `screens: taking screens runs, 2 slots per project`. The first request for a project answers `screens_warming` and queues a warm-up. Every slot is then made and installed, and its dev server started, in the background and one slot after another: on a busy machine two dev servers compiling at once each take twice as long, and the first slot up is what lets captures start. The warm-up has no deadline from the request: each slot gets 5 minutes for its dev server to answer, and 3 tries. A slot counts as warm once its dev server answers and its prime routes are open. Later requests take a second or two per picture.

The machine remembers each project's last spec, commit and captured routes (`projects/<project>/known.json`). When the agent starts, every slot of those projects is warmed the same way, without waiting for a request. A capture that finds only cold slots free while another slot is up or warming waits for that slot. It does not start a dev server itself; the cold slot is warmed meanwhile.

Slots live in `<work_dir>/screens/projects/<project>/`: a bare mirror, plus `slot-N` worktrees with their own dependencies. Budget the disk for `screens_slots` copies of the project's `node_modules`. Dev server logs go to `slot-N-dev.log` beside them.

### A Linux machine that also runs jobs (the agent as root)

Screens runs beside jobs on the same agent. Slots are not containers, so a few things differ from jobs:

- **Memory and CPU.** Slot processes run in the agent's own service (`pitlane-agent.service`), not under `cgroup_parent`, so the job budget does not count them. A large Vite app's dev server can hold 1–3 GiB. Add Chrome (about 0.5–1 GiB with 4 tabs) and, in `db` mode, Postgres. Lower the job budget's `memory` by roughly `screens_slots` × the dev server's size, plus 2 GiB. A capture uses a few CPUs for a second or two.
- **Root.** Chrome runs with `--no-sandbox` when the agent is root, which is automatic. Postgres refuses to run as root, so run it as its own user. The agent only uses the `psql` client, over TCP:

  ```sh
  # Postgres 18 as the postgres user, a cluster of its own on 127.0.0.1:5439 (no default cluster on 5432)
  echo 'create_main_cluster = false' | sudo tee -a /etc/postgresql-common/createcluster.conf
  sudo apt-get install -y postgresql-18 postgresql-client-18
  sudo pg_createcluster 18 screens --port 5439 --start -- --auth-host=scram-sha-256
  sudo -u postgres psql -p 5439 -c "CREATE ROLE pitlane_screens LOGIN CREATEDB PASSWORD '…'"
  sudo -u postgres createdb -p 5439 -O pitlane_screens <db_template>   # then restore the project's seed into it
  # agent.yaml: screens_postgres: postgres://pitlane_screens:…@127.0.0.1:5439/postgres
  ```

  `CREATE DATABASE … TEMPLATE` needs the template without other connections, so point nothing else at it. At start, the agent drops the `job_scr_*` databases an earlier run left behind.
- **Ports.** Dev and story servers listen on free ports of 127.0.0.1, picked per start. There is nothing to open in a firewall.
- **PATH.** A system unit starts with a short `PATH`, so set the toolchain's directory in `screens_env.PATH` (e.g. `/root/.bun/bin:/usr/local/bin:/usr/bin:/bin`). Set `screens_chrome` to a fixed browser path too, so a Playwright cache update does not move it.
- **Host cleanup tools.** If the host runs a script that stops stray dev servers or Postgres instances, leave `<work_dir>/screens/` and the screens cluster out of its scope. Slot dev servers are children of the agent, in its service's cgroup. Each slot is a worktree of `<work_dir>/screens/projects/<project>/mirror.git`, at `<work_dir>/screens/projects/<project>/slot-N`. A stopped slot dev server is restarted within 15 s, but the next capture may wait for it.
- **Disk.** Each slot has its own install of the project's dependencies.

To turn screens off again, remove `screens_slots` from `agent.yaml` and restart the agent. It stops the slots' servers when it exits. `<work_dir>/screens/` can then be deleted.

### An Ubicloud VM

1. Create a VM (4 vCPUs and 8 GB are fine for 2 slots of a mid-size Vite app) and join it as a machine. Run the line `pitlane machine invite` prints, as a user of its own (`screens`).
2. Install the toolchain and Chrome as that user:

   ```sh
   curl -fsSL https://bun.sh/install | bash          # or node via your package manager
   npx @puppeteer/browsers install chrome-headless-shell@stable --path ~/.cache/chrome
   sudo apt-get install -y git fonts-noto-core fonts-noto-color-emoji   # fonts the pages use
   ```

3. Optional, for `db` mode: `sudo apt-get install -y postgresql`, then create a role with `CREATEDB` and restore the project's template database into it.
4. Add `screens_slots` (and `screens_env`, `screens_chrome` and `screens_postgres` as needed) to `~/.config/pitlane/agent.yaml`, then restart the agent with `systemctl --user restart pitlane-agent`, or the system unit if you joined as root.
5. Check the agent log and `pitlane screens --route / --project P` from a checkout.

### A Mac

1. Join the Mac as a machine (`pitlane machine invite`).
2. Installed Google Chrome or Chromium works; otherwise run `npx @puppeteer/browsers install chrome-headless-shell@stable`. Install bun or node.
3. Add `screens_slots` to `~/.config/pitlane/agent.yaml`. The LaunchAgent starts with a short `PATH`, so set the toolchain's directories in `screens_env.PATH` (e.g. `/opt/homebrew/bin:/Users/you/.bun/bin:/usr/bin:/bin`). Then restart the agent with `launchctl kickstart -k gui/$(id -u)/dev.pitlane.agent`.
4. For `db` mode, Postgres.app or Homebrew's postgresql, with `screens_postgres` set.

The owner's availability schedule applies: while the Mac is paused, it finishes the runs it has and takes no new ones.
