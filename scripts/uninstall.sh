#!/bin/sh
# Pitlane machine uninstaller: stops and removes the agent service and its config
# (`pitlane machine leave`), then deletes the pitlane binary. On macOS it also quits and removes
# the Pitlane menu bar app with its login item, its token in the Keychain and its settings.
# Tailscale, the container runtime and Docker volumes stay; it prints how to remove them.
#
#   sh uninstall.sh [--yes] [--dry-run]
#
# The server keeps listing the machine until an admin runs `pitlane machine remove <name>`. If an
# admin token for the machine's own server is at hand (PITLANE_TOKEN with PITLANE_SERVER, or the
# `pitlane login` config, naming that server; or this host's admin.token when that server runs
# here), it offers to do that too (--yes: does it).
#
# For tests only: PITLANE_BIN_DIR (where pitlane is installed; then only there), PITLANE_SERVE_YAML
# (the server's serve.yaml instead of /etc/pitlane/serve.yaml), PITLANE_APPS_DIR (instead of
# /Applications).

set -u

usage() {
	cat <<'EOF'
Usage: uninstall.sh [--yes] [--dry-run]

  --yes       do not ask before removing (also removes the machine on the server, given an
              admin token)
  --dry-run   show what would be removed; change nothing
  -h, --help  this help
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

run() {
	if [ "$DRY_RUN" = 1 ]; then
		say "    [dry-run] $*"
		return 0
	fi
	"$@" </dev/null
}

confirm() {
	[ "$YES" = 1 ] && return 0
	[ "$DRY_RUN" = 1 ] && return 0
	if ! (: </dev/tty) 2>/dev/null; then
		die "no terminal to ask on; re-run with --yes"
	fi
	printf '%s [y/N] ' "$1" >/dev/tty
	answer=''
	read -r answer </dev/tty || answer=''
	case $answer in
	y | Y | yes | Yes | YES) return 0 ;;
	esac
	return 1
}

# ask QUESTION: like confirm, but without a terminal (and without --yes) the answer is no. A dry
# run shows what a yes would do.
ask() {
	[ "$YES" = 1 ] || [ "$DRY_RUN" = 1 ] && return 0
	(: </dev/tty) 2>/dev/null || return 1
	confirm "$1"
}

# yaml_value FILE KEY: a top-level scalar of a flat YAML file (agent.yaml, serve.yaml).
yaml_value() {
	sed -n "s/^$2:[[:space:]]*//p" "$1" 2>/dev/null | head -n 1 |
		sed "s/[[:space:]][[:space:]]*#.*\$//; s/[[:space:]]*\$//; s/^[\"']//; s/[\"']\$//"
}

# norm_url URL: a server URL as the CLI normalizes it (http:// if no scheme, no trailing /).
norm_url() {
	nu=$1
	case $nu in
	'' | *://*) ;;
	*) nu=http://$nu ;;
	esac
	while :; do
		case $nu in
		*/) nu=${nu%/} ;;
		*) break ;;
		esac
	done
	printf '%s\n' "$nu"
}

# find_admin: is there an admin token for the machine's own server? A token is only ever sent
# to the server it belongs to:
#   1. PITLANE_TOKEN, when PITLANE_SERVER is the machine's server;
#   2. the `pitlane login` config, when its server is the machine's server (and no PITLANE_*);
#   3. the admin.token of a server on this host whose public_url is the machine's server, over
#      that server's loopback address.
# It checks the token with the server's token list (admin only, changes nothing) and sets
# ADMIN_SERVER and ADMIN_TOKEN.
find_admin() {
	ADMIN_SERVER='' ADMIN_TOKEN=''
	[ -n "$BIN" ] && [ -n "$MNAME" ] && [ -n "$MSERVER" ] || return 1
	want=$(norm_url "$MSERVER")
	login=${HOME:-/nonexistent}/.config/pitlane/config.yaml
	conf=${PITLANE_SERVE_YAML:-/etc/pitlane/serve.yaml}
	if [ -n "${PITLANE_TOKEN:-}" ] && [ "$(norm_url "${PITLANE_SERVER:-}")" = "$want" ]; then
		ADMIN_SERVER=$want ADMIN_TOKEN=$PITLANE_TOKEN
	elif [ -z "${PITLANE_SERVER:-}${PITLANE_TOKEN:-}" ] && [ "$(norm_url "$(yaml_value "$login" server)")" = "$want" ]; then
		ADMIN_SERVER=$want ADMIN_TOKEN=$(yaml_value "$login" token)
	elif [ "$(norm_url "$(yaml_value "$conf" public_url)")" = "$want" ]; then
		data=$(yaml_value "$conf" data_dir)
		[ -n "$data" ] || data=/var/lib/pitlane
		port=$(yaml_value "$conf" port)
		[ -r "$data/admin.token" ] || return 1
		ADMIN_SERVER=http://127.0.0.1:${port:-7420} ADMIN_TOKEN=$(cat "$data/admin.token" 2>/dev/null)
	else
		return 1
	fi
	[ -n "$ADMIN_TOKEN" ] || return 1
	# A machine retired after it left the network: do not wait on a server that does not answer.
	if have curl && ! curl -fsS --max-time 5 -o /dev/null "$ADMIN_SERVER/healthz" </dev/null 2>/dev/null; then
		return 1
	fi
	PITLANE_SERVER=$ADMIN_SERVER PITLANE_TOKEN=$ADMIN_TOKEN "$BIN" tokens --json >/dev/null 2>&1 </dev/null
}

# remove_on_server removes the machine from its server with an admin token, if there is one and
# the user agrees; otherwise it says how. It sets REMOVED=1 when the server forgot the machine.
remove_on_server() {
	REMOVED=0
	[ -n "$MNAME" ] || return 0
	step "The server ${MSERVER:-(unknown)} still lists this machine as $MNAME"
	say "    Its token stays valid and it shows as offline until an admin runs:"
	say "      pitlane machine remove $MNAME"
	if ! find_admin; then
		say "    (No admin token for that server here, or it does not answer: run it where you are logged in as an admin.)"
		return 0
	fi
	ask "An admin token for $MSERVER is available. Remove $MNAME from the server now?" || {
		say "    Not removed on the server."
		return 0
	}
	if [ "$DRY_RUN" = 1 ]; then
		say "    [dry-run] pitlane machine remove $MNAME (server $MSERVER)"
		return 0
	fi
	if PITLANE_SERVER=$ADMIN_SERVER PITLANE_TOKEN=$ADMIN_TOKEN "$BIN" machine remove "$MNAME" </dev/null; then
		REMOVED=1
	else
		warn "pitlane machine remove $MNAME failed; an admin can run it later"
	fi
}

# APP_ID is the menu bar app's bundle id: its settings domain and its Keychain service.
APP_ID=dev.pitlane.menubar

# find_apps lists every Pitlane.app the installer (~/Applications) or a person (/Applications)
# put in place, one per line.
find_apps() {
	for a in "${HOME:-/nonexistent}/Applications/Pitlane.app" "${PITLANE_APPS_DIR:-/Applications}/Pitlane.app"; do
		[ -d "$a" ] && printf '%s\n' "$a"
	done
}

# remove_apps quits the menu bar app, unregisters its login item (the app does that itself:
# Pitlane --unregister-login-item), deletes it, and forgets its token (Keychain) and settings.
remove_apps() {
	[ -n "$APPS" ] || return 0
	printf '%s\n' "$APPS" | while IFS= read -r a; do
		[ -n "$a" ] || continue
		step "Removing the menu bar app $a"
		if [ -x "$a/Contents/MacOS/Pitlane" ]; then
			run "$a/Contents/MacOS/Pitlane" --unregister-login-item || warn "could not remove its login item; remove it in System Settings, General, Login Items"
		fi
		if have pkill; then run pkill -x Pitlane || true; fi
		if [ -w "$(dirname "$a")" ]; then
			run rm -rf "$a"
		elif have sudo; then
			run sudo rm -rf "$a"
		else
			warn "cannot remove $a: no write access and no sudo"
		fi
	done
	if have security; then
		run security delete-generic-password -s "$APP_ID" >/dev/null 2>&1 || true
	fi
	if have defaults; then
		run defaults delete "$APP_ID" >/dev/null 2>&1 || true
	fi
	run rm -f "${HOME:-/nonexistent}/.config/pitlane/macos-app.sha256"
}

main() {
	YES=0 DRY_RUN=0
	while [ $# -gt 0 ]; do
		case $1 in
		--yes | -y) YES=1 ;;
		--dry-run) DRY_RUN=1 ;;
		-h | --help)
			usage
			exit 0
			;;
		*) die "unknown option: $1 (see --help)" ;;
		esac
		shift
	done
	OS=$(uname -s)

	# Every place install.sh may have put pitlane (only PITLANE_BIN_DIR when that is set).
	bins=''
	if [ -n "${PITLANE_BIN_DIR:-}" ]; then
		set -- "$PITLANE_BIN_DIR/pitlane"
	else
		set -- /usr/local/bin/pitlane "${HOME:-/nonexistent}/.local/bin/pitlane"
	fi
	for b in "$@"; do
		[ -f "$b" ] && bins="${bins:+$bins
}$b"
	done
	if [ -z "$bins" ] && [ -z "${PITLANE_BIN_DIR:-}" ] && have pitlane; then
		bins=$(command -v pitlane)
	fi
	BIN=$(printf '%s\n' "$bins" | head -n 1)
	APPS=''
	[ "$OS" = Darwin ] && APPS=$(find_apps)

	if [ -n "$bins$APPS" ]; then
		say "This removes the Pitlane agent service and its config from this machine, and:"
		printf '%s\n' "$bins" "$APPS" | sed '/^$/d; s/^/  /'
	else
		say "No pitlane binary found; only the agent service and config (if any) can be removed."
	fi
	confirm "Remove Pitlane from this machine?" || die "nothing removed"

	# The machine's name and server, read before `machine leave` deletes its config.
	agent_cfg=${HOME:-/nonexistent}/.config/pitlane/agent.yaml
	MNAME=$(yaml_value "$agent_cfg" name)
	MSERVER=$(yaml_value "$agent_cfg" server)

	if [ -n "$BIN" ]; then
		step "pitlane machine leave"
		run "$BIN" machine leave || warn "pitlane machine leave failed; remove the agent service yourself (see docs/operations.md)"
	fi
	# Before the binary goes: it is what talks to the server.
	remove_on_server
	remove_apps
	printf '%s\n' "$bins" | while IFS= read -r b; do
		[ -n "$b" ] || continue
		step "Removing $b"
		if [ -w "$(dirname "$b")" ]; then
			run rm -f "$b"
		elif have sudo; then
			run sudo rm -f "$b"
		else
			warn "cannot remove $b: no write access and no sudo"
		fi
	done

	say ""
	say "Pitlane is removed from this machine. Left in place:"
	if [ "$REMOVED" = 1 ]; then
		say "  - Nothing on the server: $MNAME was removed from $MSERVER."
	else
		say "  - On the server ${MSERVER:-of this machine}, the machine stays listed until an admin runs: pitlane machine remove ${MNAME:-<name>}"
	fi
	say "  - Docker volumes (git mirrors, caches): docker volume ls --filter label=dev.pitlane.agent=<name>"
	say "    then: docker volume ls -q --filter label=dev.pitlane.agent=<name> | xargs docker volume rm"
	if [ "$OS" = Darwin ]; then
		say "  - Tailscale and OrbStack. To remove them too: brew uninstall --cask tailscale-app orbstack"
		say "    (leave the tailnet first with: tailscale logout)"
	else
		say "  - Tailscale and Docker. To remove them, use your package manager (e.g. sudo apt-get remove tailscale docker-ce),"
		say "    after leaving the tailnet with: sudo tailscale logout"
	fi
}

main "$@"
