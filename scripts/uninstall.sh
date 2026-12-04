#!/bin/sh
# Pitlane machine uninstaller: stops and removes the agent service and its config
# (`pitlane machine leave`), then deletes the pitlane binary. Tailscale, the container runtime
# and Docker volumes stay; it prints how to remove them.
#
#   sh uninstall.sh [--yes] [--dry-run]
#
# For tests only: PITLANE_BIN_DIR (where pitlane is installed; then only there).

set -u

usage() {
	cat <<'EOF'
Usage: uninstall.sh [--yes] [--dry-run]

  --yes       do not ask before removing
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

	if [ -n "$bins" ]; then
		say "This removes the Pitlane agent service and its config from this machine, and:"
		printf '%s\n' "$bins" | sed 's/^/  /'
	else
		say "No pitlane binary found; only the agent service and config (if any) can be removed."
	fi
	confirm "Remove Pitlane from this machine?" || die "nothing removed"

	if [ -n "$BIN" ]; then
		step "pitlane machine leave"
		run "$BIN" machine leave || warn "pitlane machine leave failed; remove the agent service yourself (see docs/operations.md)"
	fi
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
	say "  - On the server, the machine stays listed until an admin runs: pitlane machine remove <name>"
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
