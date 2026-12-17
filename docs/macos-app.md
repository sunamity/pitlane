# The macOS menu bar app

Pitlane.app puts your Pitlane server in the macOS menu bar: the approvals waiting for you, the jobs running and just finished, and this Mac's machine, with notifications when something needs you. It talks to the server's API with a token of its own; the web UI stays the place for everything else (rows and notifications open it). The app never decides approvals: it opens them in the web UI, where you decide as yourself.

Requirements: macOS 13 (Ventura) or later, Apple silicon or Intel (one universal app), and a network path to the server (its public TLS address, or the tailnet), as for the CLI.

## Install

**On a Mac that is also a machine** (your own Mac that runs jobs): add `--app` to the [machine installer](operations.md#5-add-a-machine)'s command (`… | sh -s -- --server … --app`). It then installs the app into `~/Applications/Pitlane.app` and opens it once. It downloads `pitlane-macos-app.zip` from the server and checks it against the release's signed `SHA256SUMS`, exactly like the `pitlane` binary: a mismatch stops the installer. Any other trouble with the app (no zip on the server, a zip that does not unpack) is a warning, and the machine is set up without it. Re-running the installer with `--app` replaces the app only when the release has a new one. Without `--app` (the default, for build machines) there is no app; `--no-app` is still accepted and changes nothing. The app needs a desktop: when you have no desktop session on the Mac (a build machine reached over SSH with nobody logged in), `--app` is skipped with a warning. The installer runs as you, not root, for the app: it goes into your home folder.

**On any other Mac** (yours, which runs no jobs), take the zip from your server, which serves the release files to anything that reaches it, and check it against the signed list like the installer does:

```sh
server=http://pitlane.example.ts.net:7420
cd "$(mktemp -d)"
curl -fsSLO "$server/dl/pitlane-macos-app.zip" -O "$server/dl/SHA256SUMS" -O "$server/dl/SHA256SUMS.sig"
# the release key, as scripts/install.sh carries it (RELEASE_KEY line)
printf 'pitlane-release %s\n' "$(curl -fsSL "$server/install.sh" | sed -n "s/^RELEASE_KEY='\(.*\)'\$/\1/p")" > allowed_signers
ssh-keygen -Y verify -f allowed_signers -I pitlane-release -n pitlane-release -s SHA256SUMS.sig < SHA256SUMS
grep ' pitlane-macos-app.zip$' SHA256SUMS | shasum -a 256 -c
ditto -x -k pitlane-macos-app.zip ~/Applications/
open ~/Applications/Pitlane.app
```

The key fetched from the server proves only that the files match what the server holds; for a check against the key itself, compare it with `RELEASE_KEY` in `scripts/install.sh` of the repository. The zip is also on each GitHub release.

**Gatekeeper.** A released app is signed with Pitlane's Apple Developer ID and notarized by Apple, with the ticket stapled to it. So it opens without a Gatekeeper prompt however it was downloaded: through the installer, with `curl` as above, or with a browser from the GitHub release page. To check a copy:

```sh
spctl -a -vv ~/Applications/Pitlane.app      # accepted, source=Notarized Developer ID
codesign -dv ~/Applications/Pitlane.app      # Authority=Developer ID Application: …, flags=0x10000(runtime)
```

A build of your own (`build-app.sh` without the signing secrets) and a release built without them are signed ad hoc only. A browser's download of such a zip is quarantined and macOS refuses to open it ("cannot be opened because the developer cannot be verified" or "is damaged"): verify the zip as above, then right-click the app, Open, and confirm, or remove the attribute with `xattr -dr com.apple.quarantine ~/Applications/Pitlane.app`. A file `curl` fetched carries no quarantine attribute, so it opens either way.

A server whose release predates the app has no `pitlane-macos-app.zip`: run `pitlane release fetch` on the server for a newer release (it is optional there, and `pitlane doctor` does not ask for it).

## Sign in

Click the icon (a P), then the gear, or Sign in…. The app asks for:

- **Server**: the address the CLI uses, e.g. `http://pitlane.example.ts.net:7420`. When `pitlane login` or `pitlane machine join` ran on this Mac, the app fills it in from `~/.config/pitlane`.
- **Token**: a token of its own (the Settings window shows this command, with a copy button). On a computer with an admin token:

  ```sh
  pitlane token create macbook-menubar --scope operate
  ```

  The secret is shown once; paste it into the app. The app keeps it in the login Keychain (service `dev.pitlane.menubar`), never in a file. **Use the pitlane CLI's login** fills in the CLI's token instead, which works, but a token of its own can be revoked alone (`pitlane token revoke macbook-menubar`) and names the app in the audit trail.
- **Web UI address** (optional): when people use the web UI through a tunnel ([operations §6](operations.md#the-ui-through-a-tunnel-behind-cloudflare-access)), its https address; rows and notifications open pages there. Empty: the server's own address.

The app sends its token as a bearer token with each request and opens no web session.

What the token's scope allows (Settings lists it, and greys out with the reason what it does not allow):

| the app | needs |
|---|---|
| show jobs and machines, notify about jobs | `read` |
| show approvals and notify about them | `read`, for projects without `vcs`; for a project with `vcs`, its `vcs.expose` scope (default `operate`) |
| notify about merged pull requests and releases (the Work view) | the project's `vcs.expose` scope (default `operate`) |
| cancel any job | `operate` |

So `operate` is the scope to give it. `read` is enough to watch jobs and machines, and the approvals of projects that set `vcs.expose: read` or have no `vcs`. `submit` adds nothing: it cancels only the token's own jobs, and the app submits none.

**Approvals open in the browser.** The app never decides an approval. A row's **Review…** button, a click on the row, and an approval notification (clicking it, or its **Open** button) all open that approval in the web UI (`/approvals?project=<project>#approval-<id>`, at the web UI address when you set one). There you decide as yourself, signed in the way the web UI asks: with a person's token, or through the proxy login (Cloudflare Access) when the server has one. It works the same with or without Cloudflare Access, and the decision is recorded under your name, not the app's token.

**Plain http and App Transport Security.** macOS lets apps use plain `http://` only to some hosts. Pitlane.app allows it to `*.ts.net` names (MagicDNS on the tailnet, which WireGuard encrypts), to `localhost`, `.local` names, names without a dot and IP addresses. For any other host, e.g. `http://pitlane.example.com:7420`, macOS blocks the connection: the app says so ("macOS blocks plain http to … (App Transport Security): use https, or the server's *.ts.net name") instead of just showing offline. Use the server's https address (its public TLS listener), or its `*.ts.net` address.

**A self-signed server.** For a server whose TLS certificate is self-signed (serve.yaml `tls.self_signed`), the app trusts the key the Mac's own pitlane configs pin for that server: `server_pin` in `~/.config/pitlane/agent.yaml` (written by `pitlane machine join --pin`, which the installer runs) or in `config.yaml` (`pitlane login --pin`). Any other key is refused. With neither, macOS's own checks apply, and a self-signed certificate is refused.

**The Keychain after an update.** Released apps are signed with the same Developer ID, so macOS sees an update as the same app and the token stays readable. An ad hoc signed build (one of your own, or a release from before the app was signed) is a different app each time, and macOS may not hand the token saved by one build to another; that also happens once when you move from such a build to a signed release. The app never waits on a Keychain prompt for it: when it cannot read the token, the menu and Settings say so and ask you to sign in again (paste the token, or make a new one). If saving then fails because the old item is still there, delete it and sign in again:

```sh
security delete-generic-password -s dev.pitlane.menubar
```

## The menu

- **Header**: `Pitlane · <server host>`, online, connecting or offline (with the reason and Retry), and the gear for Settings (⌘,).
- **Waiting for you**: pending approvals, newest first: the title, who asked (the agent, else the token), the project and the pull request or branch. **Review…** (or a click on the row) opens that approval in the web UI, where you decide.
- **Running**: queued and running jobs (running first, longest-running first): project, scope, branch, how long, and a cancel button. Clicking opens the job's page with its live log.
- **Recent**: the last five finished jobs, ✓ or ✗, how long ago.
- **This Mac**: when this Mac runs jobs (`~/.config/pitlane/agent.yaml` exists), its owner's controls, at the top and without any sign-in: whether it takes jobs now ("Takes jobs", "Paused until 15:00", "Outside working hours until 18:00"), **Pause** (now, with running jobs going back to the queue; after the running jobs finish; for 1 hour; until 08:00), **Resume**, and **Working hours…**: any time, nights and weekends, or the hours marked in a week grid (hours with minutes are edited as text), and whether running jobs finish or go back to the queue when the hours end. The app runs the `pitlane availability` command (it looks for `pitlane` in `/usr/local/bin`, `/opt/homebrew/bin` and `~/.local/bin`), which writes `availability.yaml` for the agent ([operations](operations.md#the-owner-decides-when-pause-and-schedule)). Signed in to that server, the machine's row follows: state, CPU, memory and disk (the disk jobs fill, which is the Docker VM's, then the Mac's own: `disk 4.3 GiB free · Mac 29 GiB free`; below twice the server's `min_free_disk` it reads `disk low:` first, below it `disk full:`, and the Mac takes no new jobs until there is room; `unhealthy: no jobs` when Docker does not answer, and `quarantined until 15:40` or `quarantined: next job is a trial` after infrastructure errors in a row ([operations](operations.md), Health and Quarantine)). With a token that has the `operate` scope, that row also has **Pause on server** / **Resume on server**: the server's own pause, an admin's hold that the owner's Resume does not lift (the same as the web UI and `pitlane machine pause`). Either pause keeps jobs off the Mac. While the Mac is quarantined, the button is **Lift quarantine** (the same as `pitlane machine resume`).

  A friend's Mac that joined through a [join link](operations.md#a-join-link-any-computer-and-windows) gets the app with it (the link's Mac command passes `--app`) and needs no sign-in: the menu shows only This Mac, with a quiet "Sign in to see the server's jobs…".
- **Open Pitlane** (⌘O) opens the web UI; **Quit** (⌘Q).

The icon is the P alone when nothing runs, with a dot while your jobs run, with a red dot when your last finished job failed (until you open the menu), dimmed when offline, and the number of approvals waiting next to it.

## Your jobs

Pitlane records which token submitted a job (`submitted_by`), not which person. So "your jobs" are the jobs submitted by:

- the app's own token,
- the pitlane CLI's login on this Mac (`~/.config/pitlane/config.yaml`), which is what your shell, and the coding agents you start from it, submit with,
- and any other token names you add in Settings (Also mine), e.g. the token of an agent that runs elsewhere for you.

Names compare without case. **Only my jobs** (the default) shows and notifies about those; **All jobs** about everyone's (a job of another token shows its name).

## Notifications

macOS asks once whether Pitlane may notify. Each kind can be turned off in Settings:

| notification | default |
|---|---|
| an approval waits for you, with an Open button | on |
| your job failed (also lost or error) | on |
| your job passed | off |
| a pull request merged | on |
| a release was published | on |
| this Mac stopped taking jobs (its agent went offline) | off |
| this Mac is low on disk: below the server's `min_free_disk`, it takes no new jobs (`machine.disk_low`; once per drop) | on |

Clicking a notification opens its page in the web UI; an approval's notification opens that approval, as its Open button does. An approval's notification goes away when it is decided. A cancelled job notifies nobody (someone chose it). Events older than ten minutes, e.g. replayed after the Mac slept, update the menu but do not notify. Merges and releases come from each project's Work view (projects with `vcs`), so they need a token that may read it (`vcs.expose`, default `operate`); the app compares it when the server says it changed.

## How it stays current

The app reads the lists once (`jobs.list`, `approvals.list`, `machines.list`), then follows the server's event stream (`GET /v1/events`, server-sent events) and reads again what an event changed. It starts the stream after the newest event, and when the connection drops it reconnects with backoff (1 s doubling to a minute) and `Last-Event-ID`, so it misses nothing in between. The server pings every 15 seconds; a stream silent for 45 seconds counts as dead. It also reads this Mac's machine every 30 seconds (going offline has no event) and everything every 5 minutes.

## Launch at login

Settings, General, **Launch at login** registers the app as a login item (System Settings, General, Login Items). When macOS asks for your approval, Settings says so and opens that page.

## Uninstall

`uninstall.sh` from the release (the same one that removes a machine) removes the app on macOS: it quits it, removes its login item, deletes `~/Applications/Pitlane.app` (and `/Applications/Pitlane.app`), its token in the Keychain and its settings. By hand:

```sh
~/Applications/Pitlane.app/Contents/MacOS/Pitlane --unregister-login-item
pkill -x Pitlane
rm -rf ~/Applications/Pitlane.app
security delete-generic-password -s dev.pitlane.menubar
defaults delete dev.pitlane.menubar
```

Revoke its token on the server: `pitlane token revoke macbook-menubar`.

## Limits

- One server at a time.
- No automatic updates: the machine installer with `--app` updates it on a machine; elsewhere, download the new zip. With an unsigned (ad hoc) build you may have to sign in again after an update (the Keychain, above).
- It does not decide approvals; it opens them in the web UI.
- Plain http only to `*.ts.net`, local names and IP addresses (App Transport Security, above).
- "Your jobs" are by token name (above); a token shared by several people counts for each of them.
- Merged pull requests and releases are noticed only while the app runs (it compares the Work view before and after).
- The app shows no logs; the rows open the web UI for them.

## Building it

The app is a Swift package in [`macos/`](../macos): `PitlaneCore` (Foundation only, the API client, the event stream, state and notification rules, tested with XCTest) and `PitlaneMenuBar` (the SwiftUI app). With Xcode on macOS 13+:

```sh
cd macos
swift test                          # the core's tests
integration/run.sh                  # against a real pitlane serve (needs Go)
./build-app.sh                      # dist/Pitlane.app and dist/pitlane-macos-app.zip (ad hoc signed)
./build-app-test.sh                 # build-app.sh's signing choices, as a dry run (any OS)
```

`build-app.sh` signs ad hoc unless `CSC_LINK` is set; with the six variables below it signs with the Developer ID, notarizes and staples, as a release does. `build-app.sh --sign-only dist/Pitlane.app --dry-run` prints what it would run for the variables set, without running anything or printing a secret.

### For maintainers: signing and notarization

The release workflow (`release.yml`, job `macos-app`) passes these repository secrets to `build-app.sh`:

| secret | what it is |
|---|---|
| `CSC_LINK` | base64 of a `.p12` holding the **Developer ID Application** certificate and its private key |
| `CSC_KEY_PASSWORD` | the password of that `.p12` |
| `APPLE_TEAM_ID` | the team ID (10 characters), the one in the certificate's name `Developer ID Application: <name> (<team ID>)` |
| `APPLE_API_KEY_ID` | the key ID of an App Store Connect API key, for `notarytool` |
| `APPLE_API_ISSUER` | that key's issuer ID (a UUID) |
| `APPLE_API_KEY_P8_BASE64` | base64 of that key's `AuthKey_<key ID>.p8` file |

With them, `build-app.sh` imports the `.p12` into a temporary keychain, signs the executable and then the bundle (`codesign --force --options runtime --timestamp`, the hardened runtime, no entitlements), submits the zipped app with `xcrun notarytool submit --wait` (printing `notarytool log` when Apple refuses it), staples the ticket, checks it with `stapler validate`, `spctl --assess --type execute -vv` (it must say `source=Notarized Developer ID`) and `codesign --verify --strict`, and zips the stapled app. The keychain and the key file are removed on exit, and no secret value is printed. The released `pitlane-macos-app.zip` is that zip, listed in the signed `SHA256SUMS` like every release file. Without `CSC_LINK` a release still goes out, signed ad hoc, with a warning on the run; with `CSC_LINK` but another secret missing, it fails, naming it.

To make them (an Apple Developer Program membership, as the Account Holder or an Admin):

- **The certificate.** In Xcode, Settings, Accounts, Manage Certificates, add a *Developer ID Application* certificate (or create one at developer.apple.com, Certificates, from a certificate signing request made with Keychain Access). In Keychain Access, under *My Certificates*, right-click *Developer ID Application: …* (with its private key under it), Export, as a `.p12` with a password. Then `base64 -i Certificates.p12 | pbcopy` for `CSC_LINK`, and the password for `CSC_KEY_PASSWORD`. The team ID is in the certificate's name and at developer.apple.com, Membership details.
- **The API key.** In App Store Connect, Users and Access, Integrations, App Store Connect API, Team Keys, generate a key with the **Developer** role. Note its key ID and the issuer ID shown above the list, and download `AuthKey_<key ID>.p8` (only once possible). Then `base64 -i AuthKey_<key ID>.p8 | pbcopy` for `APPLE_API_KEY_P8_BASE64`.
- `gh secret set CSC_LINK -R <owner/repo>` (and so on) stores each; the values never go into the repository.

**Testing them before a release.** The manual workflow `macos-sign` (`.github/workflows/macos-sign.yml`) builds the app from a branch or tag, signs, notarizes and staples it exactly as a release does, and uploads the zip as the artifact `pitlane-macos-app-notarized`; it publishes nothing. Run it from Actions, macos-sign, Run workflow (choose the branch or tag, and optionally the version to stamp in), or:

```sh
gh workflow run macos-sign.yml -R <owner/repo> --ref main [-f version=v0.9.0-rc.1]
gh run download -R <owner/repo> -n pitlane-macos-app-notarized <run id>
```

Unlike a release it never falls back to ad hoc: a missing secret fails it, naming which. The CI workflow (`ci.yml`) never uses these secrets: pull requests, forks included, build an ad hoc signed app.

**Renewing.** A Developer ID Application certificate lasts five years; apps signed and timestamped before it expires keep opening. Export the new one and replace `CSC_LINK` and `CSC_KEY_PASSWORD`. A revoked API key: generate another and replace the three `APPLE_API_*` secrets.

The core's tests decode the server's recorded answers (`macos/Tests/PitlaneCoreTests/Fixtures`); `go test ./internal/server -run TestMacOS` checks that they still match the server, and `PITLANE_UPDATE_MACOS_FIXTURES=1` rewrites them.
