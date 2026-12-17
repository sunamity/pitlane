#!/bin/sh
# Pitlane machine installer: makes this Mac or Linux box a Pitlane machine with one command.
#
#   curl -fsSL http://pitlane.example.ts.net:7420/install.sh |
#     PITLANE_JOIN_CODE=<code from `pitlane machine invite`> sh -s -- --server http://pitlane.example.ts.net:7420
#
# Without a join code the machine asks to join: it shows a verification code and waits until an
# admin approves it (`pitlane machine approve CODE`).
#
# Secrets (the join code, a Tailscale auth key) are taken from the environment, so they never
# show on a command line (ps); this script hands the code to `pitlane machine join` the same way.
#
# It checks for Tailscale and a container runtime (and Homebrew on macOS), installs what is
# missing after asking, signs in to Tailscale, starts the runtime, waits for the server, downloads
# pitlane from the server, joins, and runs `pitlane doctor`. On a person's Mac, --app also
# installs the Pitlane menu bar app into ~/Applications and opens it (build machines leave it
# out, the default). Re-running it is safe. Run with --help for the options.
#
# Trust: the server's SHA256SUMS must carry a valid signature (SHA256SUMS.sig) by the release
# key below, checked with ssh-keygen -Y verify, before the binary's checksum is compared. This
# script itself comes from wherever you fetched it: piped from the server, you trust the server
# for it; `gh release download` fetches it from the GitHub release. To check a downloaded copy
# against the release signature: sh install.sh --verify-only --server URL.
#
# For tests only: PITLANE_BIN_DIR (install directory), PITLANE_APPS_DIR (instead of
# /Applications), PITLANE_INSTALL_SOCKETS (colon-separated Docker sockets to try instead of
# DEFAULT_SOCKETS), PITLANE_INSTALL_POLL and PITLANE_INSTALL_TIMEOUT (seconds).

set -u

# The release signing key: the trust root for the downloads. It equals
# internal/build.ReleaseSigningKey (a test keeps them equal); a new key comes with a new release.
RELEASE_KEY='ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIIjgmaXJsizk8HaCJYmZTwVkPW4t1928DCGf3a6dKXKv pitlane-release'
RELEASE_NS=pitlane-release

usage() {
	cat <<'EOF'
Usage: [PITLANE_JOIN_CODE=CODE] install.sh --server URL [options]

  PITLANE_JOIN_CODE   (environment) the one-time join code from `pitlane machine invite`.
                      Without one, the machine asks to join, shows a verification code and
                      waits for an admin to approve it (`pitlane machine approve CODE`)
  PITLANE_JOIN_URL    (environment) the server's public address, from a join link: with a join
                      code and no TS_AUTHKEY, the installer asks it for a one-time Tailscale
                      auth key (when the server gives them out) and signs in with it
  TS_AUTHKEY          (environment) sign in to Tailscale with this auth key instead of a
                      browser. Use a reusable, non-ephemeral key of YOUR OWN tailnet (an auth key
                      only works there), optionally tagged, e.g. tag:pitlane-machine. An
                      ephemeral node is removed whenever the machine sleeps or goes offline.

  --server URL        the Pitlane server, e.g. https://pitlane.example.com
  --pin PIN           the server's TLS key pin from the invite (sha256//...), for a server with
                      a self-signed certificate: only the server holding that key is trusted
                      (default: PITLANE_SERVER_PIN)
  --code CODE         the join code as an argument (visible to other processes: prefer
                      PITLANE_JOIN_CODE). --code - reads it from stdin (not when piped to sh)
  --name NAME         machine name (default: the host name)
  --cpus N            CPUs jobs may use at once (default: all)
  --memory SIZE       memory jobs may use at once, e.g. 16GiB (default: half the RAM)
  --label L           machine label, for scopes with `requires` (repeatable)
  --wait DURATION     without a join code: how long to wait for the approval (default 30m)
  --ts-authkey KEY    the Tailscale auth key as an argument (prefer TS_AUTHKEY)
  --share-link URL    Tailscale share link to the server machine, from the server's admin, for
                      when your machine is in another tailnet: opened in the browser to accept
  --yes               install missing prerequisites without asking
  --no-service        do not install the agent service; run `pitlane agent` yourself
  --app               macOS: also install the Pitlane menu bar app into ~/Applications and open
                      it (for a person's Mac; skipped without a logged-in desktop session)
  --no-app            do not install the menu bar app (the default; accepted for old scripts)
  --dry-run           show what would happen; change nothing
  --verify-only       only check this script file, and the server's SHA256SUMS, against the
                      release signature, then exit (needs --server; not with a piped script)
  --insecure-skip-signature
                      install although SHA256SUMS is unsigned or its signature does not verify
                      (development builds only: the binary is then only as trusted as the server)
  -h, --help          this help

Nothing is installed without your consent. Homebrew is never installed by this script.
EOF
}

say() { printf '%s\n' "$*"; }
step() { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}
have() { command -v "$1" >/dev/null 2>&1; }
dry() { [ "$DRY_RUN" = 1 ]; }

# run executes a command (stdin closed, so it cannot eat a piped script), or shows it in a dry run.
run() {
	if dry; then
		say "    [dry-run] $*"
		return 0
	fi
	"$@" </dev/null
}

# as_root runs a command as root: directly, or with sudo.
as_root() {
	if [ "$(id -u)" = 0 ]; then
		run "$@"
	elif have sudo; then
		run sudo "$@"
	else
		die "root is needed for: $*; install sudo or run this as root"
	fi
}

# confirm asks a yes/no question on the terminal (the script itself may be on stdin).
confirm() {
	[ "$YES" = 1 ] && return 0
	if dry; then
		say "    [dry-run] would ask: $1 [y/N]"
		return 0
	fi
	if ! (: </dev/tty) 2>/dev/null; then
		die "no terminal to ask on; re-run with --yes to agree to: $1"
	fi
	printf '%s [y/N] ' "$1" >/dev/tty
	answer=
	read -r answer </dev/tty || answer=
	case $answer in
	y | Y | yes | Yes | YES) return 0 ;;
	esac
	return 1
}

# wait_for WHAT SECONDS COMMAND... polls COMMAND until it succeeds or SECONDS have passed.
wait_for() {
	wf_what=$1
	wf_max=${PITLANE_INSTALL_TIMEOUT:-$2}
	shift 2
	wf_end=$(($(date +%s) + wf_max))
	wf_say=0
	while ! "$@"; do
		wf_now=$(date +%s)
		[ "$wf_now" -ge "$wf_end" ] && return 1
		if [ "$wf_now" -ge "$wf_say" ]; then
			say "    waiting for $wf_what (up to $(((wf_end - wf_now + 59) / 60)) min) ..."
			wf_say=$((wf_now + 30))
		fi
		sleep "$POLL"
	done
}

# with_timeout SECONDS COMMAND... runs COMMAND and stops it after SECONDS: with timeout(1),
# or, on macOS, which has none, with perl's alarm (it survives the exec). Without either it
# runs without a limit.
with_timeout() {
	if have timeout; then
		timeout "$@"
	elif have perl; then
		perl -e 'alarm shift; exec @ARGV or exit 127' "$@"
	else
		shift
		"$@"
	fi
}

need_value() {
	[ $# -ge 2 ] || die "$1 needs a value (see --help)"
}

parse_args() {
	# Secrets from the environment; options below override them. They are unset again so that
	# nothing this script starts (brew, official installers) inherits them.
	CODE=${PITLANE_JOIN_CODE:-} TSKEY=${TS_AUTHKEY:-} JOIN_URL=${PITLANE_JOIN_URL:-} PIN=${PITLANE_SERVER_PIN:-}
	unset PITLANE_JOIN_CODE TS_AUTHKEY PITLANE_JOIN_URL PITLANE_SERVER_PIN
	SERVER='' NAME='' CPUS='' MEMORY='' LABELS='' SHARE_LINK='' WAIT=''
	YES=0 NO_SERVICE=0 WANT_APP=0 DRY_RUN=0 VERIFY_ONLY=0 SKIP_SIG=0
	while [ $# -gt 0 ]; do
		case $1 in
		--*=*) # --opt=value is --opt value
			po_opt=${1%%=*} po_val=${1#*=}
			shift
			set -- "$po_opt" "$po_val" "$@"
			;;
		esac
		case $1 in
		--server) need_value "$@" && SERVER=$2 && shift ;;
		--pin) need_value "$@" && PIN=$2 && shift ;;
		--code) need_value "$@" && CODE=$2 && shift ;;
		--name) need_value "$@" && NAME=$2 && shift ;;
		--cpus) need_value "$@" && CPUS=$2 && shift ;;
		--memory) need_value "$@" && MEMORY=$2 && shift ;;
		--label) need_value "$@" && LABELS=${LABELS:+$LABELS,}$2 && shift ;;
		--wait) need_value "$@" && WAIT=$2 && shift ;;
		--ts-authkey) need_value "$@" && TSKEY=$2 && shift ;;
		--share-link) need_value "$@" && SHARE_LINK=$2 && shift ;;
		--yes | -y) YES=1 ;;
		--no-service) NO_SERVICE=1 ;;
		--app) WANT_APP=1 ;;
		--no-app) WANT_APP=0 ;;
		--dry-run) DRY_RUN=1 ;;
		--verify-only) VERIFY_ONLY=1 ;;
		--insecure-skip-signature) SKIP_SIG=1 ;;
		-h | --help)
			usage
			exit 0
			;;
		*) die "unknown option: $1 (see --help)" ;;
		esac
		shift
	done
	[ -n "$SERVER" ] || die "--server is required (see --help)"
	[ "$VERIFY_ONLY" = 1 ] && [ "$SKIP_SIG" = 1 ] && die "--verify-only checks the signature; it cannot skip it"
	if [ "$CODE" = - ]; then
		# Piped (curl ... | sh), stdin is this script: there is no code to read.
		if [ ! -f "$0" ] || ! grep -q '^RELEASE_KEY=' "$0" 2>/dev/null; then
			die "--code - reads stdin, but stdin is this script (piped to sh): pass the code as PITLANE_JOIN_CODE=<code> before sh"
		fi
		CODE=
		read -r CODE || [ -n "$CODE" ] || die "--code -: no join code on stdin"
	fi
	case $SERVER in
	http://* | https://*) ;;
	*://*) die "--server must be an http:// or https:// URL" ;;
	*) SERVER=http://$SERVER ;;
	esac
	while :; do
		case $SERVER in
		*/) SERVER=${SERVER%/} ;;
		*) break ;;
		esac
	done
	case $SHARE_LINK in
	'' | https://*) ;;
	*) die "--share-link must be an https:// URL" ;;
	esac
	case $PIN in
	'') ;;
	sha256//*)
		case $SERVER in
		https://*) ;;
		*) die "--pin is for an https:// server" ;;
		esac
		case ${PIN#sha256//} in
		*[!A-Za-z0-9+/=]* | '') die "--pin $PIN is not sha256// followed by base64" ;;
		esac
		;;
	*) die "--pin must look like sha256//<base64> (from the invite)" ;;
	esac
}

# scurl is curl to the server. With a pin, curl skips the CA check (-k) and checks the server's
# key against the pin instead, so only the server holding that key is trusted.
scurl() {
	if [ -n "$PIN" ]; then
		curl -k --pinnedpubkey "$PIN" "$@"
	else
		curl "$@"
	fi
}

detect_platform() {
	case $(uname -s) in
	Darwin) OS=darwin ;;
	Linux) OS=linux ;;
	*) die "unsupported OS $(uname -s): Pitlane machines run macOS or Linux" ;;
	esac
	case $(uname -m) in
	arm64 | aarch64) ARCH=arm64 ;;
	x86_64 | amd64) ARCH=amd64 ;;
	*) die "unsupported CPU $(uname -m): Pitlane machines are arm64 or amd64" ;;
	esac
	# A shell under Rosetta reports x86_64 on Apple silicon; install the native binary.
	if [ "$OS" = darwin ] && [ "$ARCH" = amd64 ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null)" = 1 ]; then
		ARCH=arm64
	fi
	APPS=${PITLANE_APPS_DIR:-/Applications}
	ORIG_PATH=$PATH
	# Where Homebrew, OrbStack, Docker Desktop and earlier installs put their CLIs; a piped
	# script often runs with a minimal PATH.
	PATH=$PATH:/usr/local/bin:/opt/homebrew/bin:${HOME:-/nonexistent}/.orbstack/bin:${HOME:-/nonexistent}/.docker/bin:${HOME:-/nonexistent}/.local/bin
	export PATH
	POLL=${PITLANE_INSTALL_POLL:-5}
	[ "$POLL" -ge 1 ] 2>/dev/null || POLL=1
	# The Docker API sockets to try, in order (OrbStack, Docker Desktop, Docker Engine, Podman).
	DEFAULT_SOCKETS="${HOME:-/nonexistent}/.orbstack/run/docker.sock:${HOME:-/nonexistent}/.docker/run/docker.sock:/var/run/docker.sock"
	DEFAULT_SOCKETS="$DEFAULT_SOCKETS:${XDG_RUNTIME_DIR:-/run/user/$(id -u)}/podman/podman.sock:/run/podman/podman.sock"
	SOCKETS=${PITLANE_INSTALL_SOCKETS-$DEFAULT_SOCKETS}
	RUNTIME='' DOCKER_HOST_FLAG=''
}

# ---- server ----

server_ok() { scurl -fsS --max-time 5 -o /dev/null "$SERVER/healthz" </dev/null 2>/dev/null; }

# public_tls: the server is an https address outside a tailnet (its public TLS listener). An
# https *.ts.net address (tailscale serve) still needs the tailnet.
public_tls() {
	[ -n "$PIN" ] && return 0
	case $SERVER in
	https://*.ts.net | https://*.ts.net:* | https://*.ts.net/*) return 1 ;;
	https://*) return 0 ;;
	esac
	return 1
}

server_help() {
	say "The server $SERVER does not answer."
	if public_tls; then
		# Over the internet: no network to join first.
		scurl -sS --max-time 10 -o /dev/null "$SERVER/healthz" </dev/null 2>"$TMPD/healthz.err"
		[ -s "$TMPD/healthz.err" ] && say "    $(cat "$TMPD/healthz.err")"
		if grep -q 'pinned public key' "$TMPD/healthz.err" 2>/dev/null; then
			say "  - The server's key is not the one in the invite: another server answers at this address,"
			say "    or the server changed its key. Ask the server's admin for a new invite."
		elif grep -qi 'certificate' "$TMPD/healthz.err" 2>/dev/null; then
			say "  - The server's certificate is not publicly trusted: use the whole command from the invite,"
			say "    which passes the server's key pin (--pin sha256//...)."
		fi
		say "  - Check that this machine can open outgoing connections to $SERVER (a firewall or proxy?)."
		say "  - Check the address: \`pitlane machine invite\` prints the server's URL (serve.yaml public_url)."
		return 0
	fi
	say "  - Your own Tailscale account (another tailnet than the server's): ask the server's admin for"
	say "    a Tailscale share link to the server machine, open it, accept, then re-run this command"
	say "    (or pass --share-link URL and this script opens it for you)."
	say "  - The server's tailnet: check that \`tailscale status\` lists the server machine."
	say "  - Check the address: \`pitlane machine invite\` prints the server's URL (serve.yaml public_url)."
}

# wait_server waits until the server answers. A dry run ends here if it does not: there is
# nothing to download.
wait_server() {
	if server_ok; then
		step "Server $SERVER answers"
		return 0
	fi
	server_help
	if dry; then
		say "    [dry-run] would wait for $SERVER/healthz"
		say "    [dry-run] would download SHA256SUMS, SHA256SUMS.sig and pitlane-$OS-$ARCH from $SERVER/dl/, verify, install and join"
		if [ "$OS" = darwin ] && [ "$WANT_APP" = 1 ]; then say "    [dry-run] would download pitlane-macos-app.zip, verify it and install Pitlane.app into ~/Applications"; fi
		step "Dry run done: nothing was changed."
		exit 0
	fi
	wait_secs=120
	[ -n "$SHARE_LINK" ] && wait_secs=600
	wait_for "$SERVER/healthz" "$wait_secs" server_ok || die "the server $SERVER does not answer; fix the above, then re-run this command (it is safe to re-run)"
	step "Server $SERVER answers"
}

# ---- Tailscale ----

find_tailscale() {
	TS=
	if have tailscale; then
		TS=$(command -v tailscale)
	elif [ "$OS" = darwin ] && [ -x "$APPS/Tailscale.app/Contents/MacOS/Tailscale" ]; then
		TS=$APPS/Tailscale.app/Contents/MacOS/Tailscale
	fi
}

tailscale_installed() {
	find_tailscale
	[ -n "$TS" ] || { [ "$OS" = darwin ] && [ -d "$APPS/Tailscale.app" ]; }
}

# ts_status reads `tailscale status` of this node into TS_JSON and its backend state into
# TS_STATE (empty when the backend does not answer).
ts_status() {
	TS_JSON=$("$TS" status --json --peers=false </dev/null 2>/dev/null)
	TS_STATE=$(printf '%s\n' "$TS_JSON" | sed -n 's/^[[:space:]]*"BackendState":[[:space:]]*"\([A-Za-z]*\)".*/\1/p' | head -n 1)
}

ts_running() {
	ts_status
	[ "$TS_STATE" = Running ]
}

# ts_ready: the Tailscale backend answers (in any state); the macOS app takes a moment to start.
ts_ready() {
	ts_status
	[ -n "$TS_STATE" ]
}

# ts runs the Tailscale CLI; on Linux it needs root to change settings.
ts() {
	if [ "$OS" = linux ] && [ "$(id -u)" != 0 ]; then
		run sudo "$TS" "$@"
	else
		run "$TS" "$@"
	fi
}

# warn_ephemeral: best effort, an Ephemeral flag in the Self block of the last ts_status.
warn_ephemeral() {
	if printf '%s\n' "$TS_JSON" |
		awk '/^  "Self": \{/ { s = 1 } s && /^  \}/ { s = 0 } s' | grep -q '"Ephemeral":[[:space:]]*true'; then
		warn "this machine joined Tailscale as an ephemeral node: it is removed whenever it goes offline (sleep), so it would come back under a new name. Sign in again with a reusable, non-ephemeral auth key: $TS logout, then re-run with TS_AUTHKEY=KEY before sh."
	fi
}

setup_tailscale() {
	find_tailscale
	if [ "$OS" = darwin ] && [ -d "$APPS/Tailscale.app" ]; then
		run open -a Tailscale
		find_tailscale
		if [ -n "$TS" ] && ! dry; then
			wait_for "the Tailscale app to start" 60 ts_ready || true
		fi
	fi
	if [ -z "$TS" ]; then
		dry && {
			say "    [dry-run] would sign in to Tailscale"
			return 0
		}
		die "the Tailscale CLI is not found; install Tailscale and re-run"
	fi
	if ts_running; then
		step "Tailscale: signed in"
		warn_ephemeral
		return 0
	fi
	[ -z "$TSKEY" ] && [ -n "$JOIN_URL" ] && [ -n "$CODE" ] && fetch_tskey
	if [ -n "$TSKEY" ]; then
		step "Signing in to Tailscale with the auth key (not shown)"
		if dry; then
			say "    [dry-run] $TS up --auth-key=file:<temporary file holding the key>"
		else
			wait_for "the Tailscale service to start" 60 ts_ready || die "Tailscale does not answer; check \`$TS status\`, then re-run"
			keyfile=$TMPD/tskey
			(umask 077 && printf '%s\n' "$TSKEY" >"$keyfile")
			if ! ts up --auth-key="file:$keyfile" --timeout=60s >"$TMPD/tsup.out" 2>&1; then
				rm -f "$keyfile"
				sed 's/^/    /' "$TMPD/tsup.out" >&2
				die "tailscale up with the auth key failed; is the key valid, reusable, non-ephemeral and from your own tailnet?"
			fi
			rm -f "$keyfile"
		fi
	else
		step "Sign in to Tailscale"
		if [ "$OS" = darwin ]; then
			say "    Use the browser window that opens, or the Tailscale icon in the menu bar."
			say "    If macOS asks to allow a VPN configuration, allow it."
		else
			say "    Open the URL Tailscale prints below and sign in."
		fi
		ts up --timeout=300s || true
	fi
	dry && return 0
	wait_for "Tailscale to connect" 300 ts_running || die "Tailscale is not connected; check \`$TS status\`, then re-run"
	step "Tailscale: signed in"
	warn_ephemeral
}

# fetch_tskey asks the server's public address for a one-time Tailscale auth key for the join
# code (POST /join/tailnet-key), right before `tailscale up`: it is valid for minutes. The code
# goes in a file, not on curl's command line (ps). Without one, the sign-in is interactive.
fetch_tskey() {
	if dry; then
		say "    [dry-run] would ask $JOIN_URL for a Tailscale auth key for the join code"
		return 0
	fi
	case $JOIN_URL in https://* | http://127.0.0.1:* | http://localhost:*) ;; *)
		warn "PITLANE_JOIN_URL $JOIN_URL is not https; not asking it for a Tailscale key"
		return 0 ;;
	esac
	case $CODE in *[!A-Za-z0-9_-]*)
		warn "the join code has unexpected characters; not asking for a Tailscale key"
		return 0 ;;
	esac
	step "Getting a Tailscale auth key from $JOIN_URL"
	body=$TMPD/tskey-req out=$TMPD/tskey-resp
	(umask 077 && printf '{"code":"%s"}' "$CODE" >"$body")
	if curl -fsS --max-time 60 -X POST -H 'Content-Type: application/json' --data-binary "@$body" -o "$out" "$JOIN_URL/join/tailnet-key" </dev/null 2>"$TMPD/tskey.err"; then
		TSKEY=$(sed -n 's/.*"auth_key" *: *"\([^"]*\)".*/\1/p' "$out")
	fi
	if [ -z "$TSKEY" ]; then
		msg=$(sed -n 's/.*"message" *: *"\([^"]*\)".*/\1/p' "$out" 2>/dev/null)
		warn "no Tailscale auth key from the server (${msg:-$(cat "$TMPD/tskey.err" 2>/dev/null)}); sign in to Tailscale instead"
	fi
	rm -f "$body" "$out"
}

open_share_link() {
	[ -n "$SHARE_LINK" ] || return 0
	step "Accept the share of the server machine: $SHARE_LINK"
	if [ "$OS" = darwin ] && have open; then
		run open "$SHARE_LINK"
	elif have xdg-open && [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ]; then
		run xdg-open "$SHARE_LINK"
	else
		say "    Open it in a browser signed in to your Tailscale account and accept."
	fi
}

# ---- container runtime ----

# sock_ok SOCKET: does a Docker API answer on this unix socket?
sock_ok() { [ -S "$1" ] && curl -fsS --max-time 5 --unix-socket "$1" -o /dev/null http://localhost/_ping </dev/null 2>/dev/null; }

# runtime_ok finds a container runtime that answers: $DOCKER_HOST, then SOCKETS, then the
# docker CLI (contexts). It sets RUNTIME (for people) and DOCKER_HOST_FLAG, the address the
# agent is given so it uses the runtime checked here. A runtime that answered once is kept.
runtime_ok() {
	[ -n "$RUNTIME" ] && return 0
	dh=${DOCKER_HOST:-}
	socks=${dh#unix://}:$SOCKETS # one word: IFS splits only the result of an expansion
	old_ifs=$IFS
	IFS=:
	for s in $socks; do
		IFS=$old_ifs
		case $s in
		'' | *://*) continue ;;
		esac
		if sock_ok "$s"; then
			RUNTIME="Docker API at $s" DOCKER_HOST_FLAG=unix://$s
			return 0
		fi
	done
	IFS=$old_ifs
	if have docker && with_timeout 20 docker info >/dev/null 2>&1 </dev/null; then
		RUNTIME="docker info" DOCKER_HOST_FLAG=$dh
		[ -n "$DOCKER_HOST_FLAG" ] ||
			DOCKER_HOST_FLAG=$(with_timeout 10 docker context inspect --format '{{.Endpoints.docker.Host}}' 2>/dev/null </dev/null) || DOCKER_HOST_FLAG=
		case $DOCKER_HOST_FLAG in
		unix://* | tcp://*) ;;
		*) DOCKER_HOST_FLAG= ;; # the agent cannot use it (ssh://, npipe://); it discovers its own
		esac
		return 0
	fi
	return 1
}

runtime_installed() {
	if [ "$OS" = darwin ]; then
		# A docker CLI alone runs no containers on a Mac; it needs a VM (an app, Colima, Podman).
		[ -d "$APPS/OrbStack.app" ] || [ -d "$APPS/Docker.app" ] || [ -d "${HOME:-/nonexistent}/Applications/OrbStack.app" ] || have colima || have podman
	else
		have docker || have dockerd || have podman
	fi
}

runtime_help() {
	if [ "$OS" = linux ] && [ -S /var/run/docker.sock ] && [ ! -w /var/run/docker.sock ]; then
		say "Docker runs, but $(id -un) may not use it. Either add yourself to the docker group"
		say "(sudo usermod -aG docker $(id -un), then log out and in) and re-run, or run this installer as root."
	elif [ "$OS" = linux ] && have podman; then
		say "For Podman, start its Docker-compatible socket: systemctl --user enable --now podman.socket"
	fi
}

setup_runtime() {
	if runtime_ok; then
		step "Container runtime: $RUNTIME"
		return 0
	fi
	if [ "$OS" = darwin ]; then
		if [ -d "$APPS/OrbStack.app" ] || [ -d "${HOME:-/nonexistent}/Applications/OrbStack.app" ]; then
			step "Starting OrbStack (finish its first-run window if one opens)"
			run open -a OrbStack
		elif [ -d "$APPS/Docker.app" ]; then
			step "Starting Docker Desktop"
			run open -a Docker
		fi
	elif have systemctl && have dockerd; then
		step "Starting Docker"
		as_root systemctl enable --now docker
	elif have systemctl && have podman; then
		step "Starting Podman's Docker-compatible socket"
		if [ "$(id -u)" = 0 ]; then
			run systemctl enable --now podman.socket
		else
			run systemctl --user enable --now podman.socket
		fi
	fi
	if dry; then
		say "    [dry-run] would wait until the container runtime answers"
		return 0
	fi
	if ! wait_for "the container runtime" 300 runtime_ok; then
		runtime_help
		die "no container runtime answers (tried docker info and the usual sockets); start it and re-run"
	fi
	step "Container runtime: $RUNTIME"
}

# ---- prerequisites ----

find_brew() {
	BREW=
	if have brew; then
		BREW=$(command -v brew)
	else
		for b in /opt/homebrew/bin/brew /usr/local/bin/brew; do
			[ -x "$b" ] && BREW=$b && return 0
		done
	fi
}

install_prerequisites() {
	need_ts=0 need_rt=0
	if [ "$REACHABLE" = 0 ] && ! tailscale_installed; then need_ts=1; fi
	runtime_ok || runtime_installed || need_rt=1
	[ $need_ts = 0 ] && [ $need_rt = 0 ] && return 0

	if [ "$OS" = darwin ]; then
		casks=
		[ $need_ts = 1 ] && casks="tailscale-app"
		[ $need_rt = 1 ] && casks="${casks:+$casks }orbstack"
		say "Missing on this Mac:"
		[ $need_ts = 1 ] && say "  - Tailscale (puts this Mac on a tailnet that reaches the server)"
		[ $need_rt = 1 ] && say "  - a container runtime: OrbStack (Docker Desktop works too)"
		find_brew
		if [ -z "$BREW" ]; then
			say ""
			say "Homebrew is not installed, and this script does not install it. Either install Homebrew"
			say "(https://brew.sh) and re-run this command, or install the apps yourself and re-run:"
			[ $need_ts = 1 ] && say "  Tailscale: https://tailscale.com/download/mac"
			[ $need_rt = 1 ] && say "  OrbStack:  https://orbstack.dev/download  (or Docker Desktop: https://docs.docker.com/desktop/setup/install/mac-install/)"
			exit 1
		fi
		# shellcheck disable=SC2086 # casks is a list of words
		confirm "Install them now with: brew install --cask $casks ?" || die "not installed; install them yourself and re-run"
		for c in $casks; do
			step "brew install --cask $c"
			run "$BREW" install --cask "$c" || die "brew install --cask $c failed"
		done
		return 0
	fi

	say "Missing on this machine:"
	[ $need_ts = 1 ] && say "  - Tailscale:  curl -fsSL https://tailscale.com/install.sh | sh"
	[ $need_rt = 1 ] && say "  - Docker:     curl -fsSL https://get.docker.com | sh    (or Podman with its docker socket)"
	if [ "$YES" != 1 ]; then
		say "These are the official installers. Run them yourself and re-run this command, or re-run with --yes to have this script run them."
		dry && return 0
		exit 1
	fi
	if [ $need_ts = 1 ]; then
		step "Installing Tailscale (official installer)"
		run sh -c 'curl -fsSL https://tailscale.com/install.sh | sh' || die "the Tailscale installer failed"
	fi
	if [ $need_rt = 1 ]; then
		step "Installing Docker (official installer)"
		run sh -c 'curl -fsSL https://get.docker.com | sh' || die "the Docker installer failed"
		if [ "$(id -u)" != 0 ]; then
			as_root usermod -aG docker "$(id -un)"
			say "Added $(id -un) to the docker group: log out and in, then re-run this command."
			dry || exit 0
		fi
	fi
}

check_tools() {
	have curl || die "curl is required"
	have sha256sum || have shasum || die "sha256sum or shasum is required"
	if [ "$SKIP_SIG" = 1 ]; then
		warn "--insecure-skip-signature: the release signature is NOT checked."
		warn "The pitlane binary is only as trustworthy as the server $SERVER and the network to it."
		warn "Use this for development builds only."
	else
		have ssh-keygen || die "ssh-keygen with -Y verify (a current OpenSSH client) is required to verify the release signature; install the OpenSSH client and re-run"
	fi
}

# ---- pitlane binary ----

sha256_of() {
	if have sha256sum; then
		sha256sum "$1" | awk '{ print $1 }'
	else
		shasum -a 256 "$1" | awk '{ print $1 }'
	fi
}

dl() { scurl -fsSL --retry 3 -o "$2" "$1" </dev/null; }

# verify_sig FILE SIG: SIG is a valid signature of FILE by the release key (RELEASE_KEY).
verify_sig() {
	printf '%s %s\n' "$RELEASE_NS" "$RELEASE_KEY" >"$TMPD/allowed_signers"
	ssh-keygen -Y verify -f "$TMPD/allowed_signers" -I "$RELEASE_NS" -n "$RELEASE_NS" -s "$2" <"$1" >"$TMPD/verify.out" 2>&1
}

# fetch_sums downloads SHA256SUMS and SHA256SUMS.sig from the server and verifies the signature
# (unless --insecure-skip-signature).
fetch_sums() {
	dl "$SERVER/dl/SHA256SUMS" "$TMPD/SHA256SUMS" || die "the server has no SHA256SUMS. On the server, run: pitlane release fetch (see docs/operations.md)"
	if [ "$SKIP_SIG" = 1 ]; then
		warn "NOT verifying the signature of SHA256SUMS (--insecure-skip-signature)"
		return 0
	fi
	dl "$SERVER/dl/SHA256SUMS.sig" "$TMPD/SHA256SUMS.sig" ||
		die "the server has no SHA256SUMS.sig, so its release files are unsigned; not installing. On the server, run: pitlane release fetch (a signed release). For a development build only: --insecure-skip-signature"
	if ! verify_sig "$TMPD/SHA256SUMS" "$TMPD/SHA256SUMS.sig"; then
		sed 's/^/    /' "$TMPD/verify.out" >&2
		die "the signature of SHA256SUMS from the server does not verify with the release key; not installing"
	fi
	say "    release signature verified (SHA256SUMS)"
}

# verify_only checks this script file against the signed SHA256SUMS of the server.
verify_only() {
	self=$0
	if [ ! -f "$self" ] || ! grep -q '^RELEASE_KEY=' "$self" 2>/dev/null; then
		die "--verify-only checks the script file itself: download it first, e.g. curl -fsSL -o install.sh $SERVER/install.sh && sh install.sh --verify-only --server $SERVER"
	fi
	step "Checking $self against the release signature of $SERVER"
	fetch_sums
	want=$(awk '$2 == "install.sh" || $2 == "*install.sh" { print $1; exit }' "$TMPD/SHA256SUMS")
	[ -n "$want" ] || die "SHA256SUMS on the server has no line for install.sh"
	got=$(sha256_of "$self")
	[ "$got" = "$want" ] || die "$self does not match the release (SHA256SUMS: $want, this file: $got)"
	say "    $self matches install.sh of the signed release"
	say "This check runs inside the script it checks; for an independent check, verify by hand (docs/operations.md, Trust)."
}

can_sudo() {
	have sudo || return 1
	sudo -n true 2>/dev/null </dev/null && return 0
	(: </dev/tty) 2>/dev/null
}

writable_dir() {
	if [ -d "$1" ]; then [ -w "$1" ]; else [ -d "$(dirname "$1")" ] && [ -w "$(dirname "$1")" ]; fi
}

choose_bin_dir() {
	SUDO_BIN='' BIN_WHY=''
	local_bin=${HOME:-/nonexistent}/.local/bin
	if [ -n "${PITLANE_BIN_DIR:-}" ]; then
		BIN_DIR=$PITLANE_BIN_DIR BIN_WHY="PITLANE_BIN_DIR"
	elif [ ! -e /usr/local/bin/pitlane ] && [ -x "$local_bin/pitlane" ]; then
		BIN_DIR=$local_bin BIN_WHY="where pitlane already is"
	elif writable_dir /usr/local/bin || [ "$(id -u)" = 0 ]; then
		BIN_DIR=/usr/local/bin
	elif can_sudo; then
		BIN_DIR=/usr/local/bin SUDO_BIN=sudo BIN_WHY="with sudo"
	else
		BIN_DIR=$local_bin BIN_WHY="/usr/local/bin is not writable and sudo is not available"
	fi
}

# install_binary installs pitlane-$OS-$ARCH from the server unless the installed pitlane
# already matches the server's SHA256SUMS.
install_binary() {
	asset=pitlane-$OS-$ARCH
	fetch_sums
	want=$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1; exit }' "$TMPD/SHA256SUMS")
	[ -n "$want" ] || die "SHA256SUMS on the server has no line for $asset; not installing"
	choose_bin_dir
	target=$BIN_DIR/pitlane
	BIN=$target
	if [ -f "$target" ] && [ "$(sha256_of "$target")" = "$want" ]; then
		step "pitlane is up to date: $target"
		return 0
	fi

	step "Downloading $asset from the server"
	dl "$SERVER/dl/$asset" "$TMPD/$asset" || die "the server has no $asset to download. On the server, run: pitlane release fetch (see docs/operations.md)"
	got=$(sha256_of "$TMPD/$asset")
	[ "$got" = "$want" ] || die "checksum mismatch for $asset (SHA256SUMS: $want, downloaded: $got); not installing"
	say "    checksum verified"
	chmod 0755 "$TMPD/$asset"
	step "Installing pitlane to $BIN_DIR${BIN_WHY:+ ($BIN_WHY)}"
	if dry; then
		say "    [dry-run] ${SUDO_BIN:+$SUDO_BIN }install $asset as $target"
		BIN=$TMPD/$asset
		return 0
	fi
	# Copy next to the target, then rename: a running agent keeps its old file.
	$SUDO_BIN mkdir -p "$BIN_DIR" </dev/null || die "cannot create $BIN_DIR"
	if ! { $SUDO_BIN cp "$TMPD/$asset" "$BIN_DIR/.pitlane.new.$$" &&
		$SUDO_BIN chmod 0755 "$BIN_DIR/.pitlane.new.$$" &&
		$SUDO_BIN mv -f "$BIN_DIR/.pitlane.new.$$" "$target"; } </dev/null; then
		$SUDO_BIN rm -f "$BIN_DIR/.pitlane.new.$$" </dev/null
		die "cannot install $target"
	fi
	say "    $("$target" version </dev/null)"
	case ":$ORIG_PATH:" in
	*":$BIN_DIR:"*) ;;
	*) warn "$BIN_DIR is not on your PATH; add it: export PATH=\"$BIN_DIR:\$PATH\"" ;;
	esac
}

# ---- macOS menu bar app ----

# install_app installs Pitlane.app into ~/Applications from the server's pitlane-macos-app.zip
# when asked to (--app), verified against the signed SHA256SUMS exactly like the binary: a
# mismatch stops the installer. The app is optional, so anything else that goes wrong with it (no
# desktop session, a release from before the app, a failed download or unpack) is reported and
# the installer carries on. Releases sign the app with a Developer ID and notarize it, so
# Gatekeeper opens it either way; a file curl fetched carries no quarantine attribute anyway,
# so an ad hoc signed build opens without a prompt too. APP_NEW=1 when it was (re)installed: open_app
# then opens it once.
install_app() {
	APP_NEW=0 APP=''
	[ "$OS" = darwin ] && [ "$WANT_APP" = 1 ] || return 0
	if [ "$(id -u)" = 0 ]; then
		warn "not installing the menu bar app as root: run the installer as yourself for it"
		return 0
	fi
	# A menu bar app needs a desktop: a build machine reached over SSH with nobody logged in
	# has no GUI session for this user.
	if ! launchctl print "gui/$(id -u)" </dev/null >/dev/null 2>&1; then
		warn "not installing the menu bar app: $(id -un) has no desktop session on this Mac (log in at the screen, then re-run with --app)"
		return 0
	fi
	zip=pitlane-macos-app.zip
	want=$(awk -v f="$zip" '$2 == f || $2 == "*" f { print $1; exit }' "$TMPD/SHA256SUMS")
	if [ -z "$want" ]; then
		step "Menu bar app: not in the server's release (it predates the app); skipping"
		return 0
	fi
	app_dir=${HOME:-/nonexistent}/Applications
	marker=${HOME:-/nonexistent}/.config/pitlane/macos-app.sha256
	if [ -d "$app_dir/Pitlane.app" ] && [ "$(cat "$marker" 2>/dev/null)" = "$want" ]; then
		APP=$app_dir/Pitlane.app
		step "Menu bar app is up to date: $APP"
		return 0
	fi
	step "Downloading the menu bar app ($zip) from the server"
	if ! dl "$SERVER/dl/$zip" "$TMPD/$zip"; then
		warn "could not download $zip although the server's SHA256SUMS lists it; continuing without the menu bar app. On the server, run: pitlane release fetch"
		return 0
	fi
	got=$(sha256_of "$TMPD/$zip")
	[ "$got" = "$want" ] || die "checksum mismatch for $zip (SHA256SUMS: $want, downloaded: $got); not installing"
	say "    checksum verified"
	step "Installing Pitlane.app to $app_dir"
	if dry; then
		say "    [dry-run] unpack $zip as $app_dir/Pitlane.app"
		return 0
	fi
	# Unpacked next to the target (the same volume, so the moves below are renames), then
	# swapped in: the old copy aside, the new one in, the old one removed. A running copy keeps
	# running meanwhile; open_app quits it and starts the new one at the end.
	new=$app_dir/Pitlane.app
	stage=$app_dir/.pitlane-app.$$
	old=$app_dir/.Pitlane.app.old.$$
	rm -rf "$stage" "$old"
	unpacked=0
	if mkdir -p "$stage"; then
		if have ditto; then
			ditto -x -k "$TMPD/$zip" "$stage" </dev/null && unpacked=1
		else
			unzip -q "$TMPD/$zip" -d "$stage" </dev/null && unpacked=1
		fi
	fi
	if [ "$unpacked" = 0 ] || [ ! -d "$stage/Pitlane.app" ]; then
		rm -rf "$stage"
		warn "could not unpack Pitlane.app from $zip; continuing without the menu bar app"
		return 0
	fi
	if [ -e "$new" ] && ! mv "$new" "$old"; then
		rm -rf "$stage"
		warn "could not replace $new; continuing with the installed menu bar app"
		return 0
	fi
	if ! mv "$stage/Pitlane.app" "$new"; then
		if [ -e "$old" ]; then mv "$old" "$new"; fi
		rm -rf "$stage"
		warn "could not install $new; continuing without the new menu bar app"
		return 0
	fi
	rm -rf "$stage" "$old"
	mkdir -p "$(dirname "$marker")" && printf '%s\n' "$want" >"$marker"
	APP=$new APP_NEW=1
}

# open_app opens a newly installed menu bar app once. A copy still running from before the
# update is quit first (and given a few seconds to go), so open starts the new one instead of
# bringing up the old.
open_app() {
	[ "$APP_NEW" = 1 ] || return 0
	if have pkill && pkill -x Pitlane </dev/null 2>/dev/null; then
		i=0
		while [ "$i" -lt 5 ] && have pgrep && pgrep -x Pitlane </dev/null >/dev/null 2>&1; do
			sleep 1
			i=$((i + 1))
		done
	fi
	step "Opening Pitlane.app: its icon is in the menu bar"
	run open "$APP" || warn "could not open $APP; open it from Finder"
}

# ---- join ----

join() {
	set -- machine join --server "$SERVER" --skip-if-joined
	[ -n "$PIN" ] && set -- "$@" --pin "$PIN"
	[ -n "$NAME" ] && set -- "$@" --name "$NAME"
	[ -n "$CPUS" ] && set -- "$@" --cpus "$CPUS"
	[ -n "$MEMORY" ] && set -- "$@" --memory "$MEMORY"
	[ -n "$LABELS" ] && set -- "$@" --label "$LABELS"
	[ -n "$DOCKER_HOST_FLAG" ] && set -- "$@" --docker-host "$DOCKER_HOST_FLAG"
	[ "$NO_SERVICE" = 1 ] && set -- "$@" --no-service
	[ -n "$WAIT" ] && set -- "$@" --wait "$WAIT"
	if [ -n "$CODE" ]; then
		step "Joining: PITLANE_JOIN_CODE=<code> pitlane $*"
	else
		# No code: join asks to join, prints the verification code and waits for an admin. An
		# already joined machine (--skip-if-joined) makes no request.
		step "Joining with approval (no join code): pitlane $*"
		say "    Unless it has joined already, it shows a verification code below. Admins see only its word:"
		say "    give them the whole code, to approve in Pitlane (Machines, Pending) or with \`pitlane machine approve CODE\`."
	fi
	# The code goes in the environment of this one command, not on its command line.
	# join (re)installs the agent service, which restarts the agent on this binary and config.
	PITLANE_JOIN_CODE=$CODE
	export PITLANE_JOIN_CODE
	run "$BIN" "$@"
	join_rc=$?
	unset PITLANE_JOIN_CODE
	[ "$join_rc" = 0 ] || die "pitlane machine join failed (see above)"
}

summary() {
	if dry; then
		say "    [dry-run] $BIN doctor"
		step "Dry run done: nothing was changed."
		return 0
	fi
	step "pitlane doctor"
	if "$BIN" doctor </dev/null; then
		headline="Pitlane machine ready." doctor="all checks passed"
	else
		headline="Pitlane machine joined; fix the failed checks above." doctor="some checks failed: fix them, then run \`pitlane doctor\` again"
	fi
	if [ "$NO_SERVICE" = 1 ]; then
		service="not installed (--no-service): start it with \`$BIN agent\`"
	elif [ "$OS" = darwin ]; then
		service="LaunchAgent dev.pitlane.agent, log ~/Library/Logs/pitlane-agent.log"
	elif [ "$(id -u)" = 0 ]; then
		service="systemd unit pitlane-agent, logs: journalctl -u pitlane-agent"
	else
		service="systemd user unit pitlane-agent, logs: journalctl --user -u pitlane-agent (to run without a login: loginctl enable-linger $(id -un))"
	fi
	say ""
	say "$headline"
	say "  server:  $SERVER"
	say "  pitlane: $BIN"
	say "  agent:   $service"
	say "  doctor:  $doctor"
	if [ -n "$APP" ]; then say "  app:     $APP (menu bar; sign in with a token: docs/macos-app.md)"; fi
	say "  remove:  $BIN machine leave, then delete $BIN (or run uninstall.sh from the release)"
}

main() {
	parse_args "$@"
	detect_platform
	check_tools
	TMPD=$(mktemp -d "${TMPDIR:-/tmp}/pitlane-install.XXXXXX") || die "mktemp failed"
	trap 'rm -rf "$TMPD"' EXIT
	trap 'exit 130' INT TERM
	if [ "$VERIFY_ONLY" = 1 ]; then
		verify_only
		exit 0
	fi

	step "Pitlane installer: server $SERVER, this machine $OS/$ARCH${NAME:+, name $NAME}"
	dry && say "    dry run: nothing is installed or changed"

	REACHABLE=0
	if server_ok; then
		REACHABLE=1
		step "Server $SERVER answers already; Tailscale setup is not needed"
	elif public_tls; then
		REACHABLE=1 # reached over the internet: Tailscale would not help
	fi
	install_prerequisites
	if [ "$REACHABLE" = 0 ]; then
		setup_tailscale
		open_share_link
	fi
	setup_runtime
	wait_server
	install_binary
	install_app
	join
	summary
	open_app
}

main "$@"
