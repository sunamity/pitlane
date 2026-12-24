package cloud

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/build"
)

// Join is what a worker's boot script joins with.
type Join struct {
	Server string // the server's public https URL
	Pin    string // its key pin when self-signed (sha256//...), else ""
	Code   string // one-time join code
	Name   string
	CPUs   float64
	Mem    int64
	Labels []string
}

func (j Join) flags() string {
	var b strings.Builder
	fmt.Fprintf(&b, " --server %s", api.ShellQuote(j.Server))
	if j.Pin != "" {
		fmt.Fprintf(&b, " --pin %s", api.ShellQuote(j.Pin))
	}
	fmt.Fprintf(&b, " --name %s --cpus %s --memory %s", api.ShellQuote(j.Name), strconv.FormatFloat(j.CPUs, 'f', -1, 64), api.ShellQuote(api.FormatSize(j.Mem)))
	for _, l := range j.Labels {
		fmt.Fprintf(&b, " --label %s", api.ShellQuote(l))
	}
	return b.String()
}

// curlTLS is curl's options for the server: its pin instead of the CA check when self-signed.
func curlTLS(pin string) string {
	if pin == "" {
		return ""
	}
	return " -k --pinnedpubkey " + api.ShellQuote(pin)
}

// scriptHead starts a boot script: its output goes to bootLog, and con copies its stdin to the
// serial console, which the provider keeps for debugging. The script never holds the console
// open: the serial getty hangs it up at boot, which killed a script writing there. cloud-init
// runs it without HOME, where the agent's config would land relative to /.
const scriptHead = `#!/bin/sh
trap '' HUP
export HOME=/root
exec >>` + bootLog + ` 2>&1
con() { cat >/dev/ttyS0 2>/dev/null || true; }
`

const bootLog = "/var/log/pitlane-boot.log"

// JoinScript joins a worker booted from a baked image: pitlane, Docker and the base image are on
// disk, so it only exchanges the code for a machine token and starts the agent. Its output ends
// on the serial console.
func JoinScript(j Join) string {
	return scriptHead + "echo pitlane: joining\n" + joinLine(j, "") + "tail -n 20 " + bootLog + " | con\n"
}

// joinLine exchanges j's one-time code for a machine token (pitlane machine join, with extra
// before the flags). Never traced: the code is a secret until it is used.
func joinLine(j Join, extra string) string {
	return "PITLANE_JOIN_CODE=" + api.ShellQuote(j.Code) + " /usr/local/bin/pitlane machine join" + extra + j.flags() + "\n"
}

// bakeEnd ends a bake's script once its disk is ready: no failure trap, no trace, BakeDone on
// the serial console, and power off, after which the provider captures the disk.
const bakeEnd = `sync
trap - EXIT
set +x
printf '\n%s\n' ` + BakeDone + ` | con
poweroff
`

// InstallScript joins a worker booted from a stock image: the server's installer installs Docker
// and pitlane first (about a minute more than JoinScript).
func InstallScript(j Join) string {
	return scriptHead + "echo pitlane: installing\n" +
		"curl -fsSL" + curlTLS(j.Pin) + " " + api.ShellQuote(j.Server+"/install.sh") + " | PITLANE_JOIN_CODE=" + api.ShellQuote(j.Code) +
		" sh -s --" + j.flags() + " --yes\n" +
		"tail -n 20 " + bootLog + " | con\n"
}

// BakeScript prepares a worker image for release on linux-amd64: Docker, then pitlane and its base
// image from the server's downloads of that release, both checked against the signed
// SHA256SUMS. It ends by printing BakeDone (or its log's last lines and BakeFailed) on the serial console
// and powering off.
func BakeScript(server, pin, release string) string {
	dl := api.ShellQuote(server + "/dl/" + release)
	return scriptHead + `set -eux
trap 'set +x; { tail -n 25 ` + bootLog + `; echo ` + BakeFailed + `; } | con' EXIT
export DEBIAN_FRONTEND=noninteractive
curl -fsSL https://get.docker.com | sh
systemctl enable docker
D=$(mktemp -d); cd "$D"
for f in SHA256SUMS SHA256SUMS.sig pitlane-linux-amd64 pitlane-base-linux-amd64.tar; do
curl -fsSL` + curlTLS(pin) + ` -o "$f" ` + dl + `/"$f"; done
echo ` + api.ShellQuote(build.ReleaseNamespace+" "+build.ReleaseSigningKey) + ` >signers
ssh-keygen -Y verify -f signers -I ` + build.ReleaseNamespace + ` -n ` + build.ReleaseNamespace + ` -s SHA256SUMS.sig <SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS
install -m 0755 pitlane-linux-amd64 /usr/local/bin/pitlane
docker load -i pitlane-base-linux-amd64.tar
cd /; rm -rf "$D"
cloud-init clean --logs --machine-id || cloud-init clean --logs
rm -f ` + bootLog + `
` + bakeEnd
}

// WarmScript builds a prepared disk on a VM booted from the release image (WarmBaker.BakeWarm).
// It joins as a machine of its own with j's one-time code (Docker, pitlane and the base image are
// on disk) and runs the agent in the foreground until the server has the result of its one job,
// the project's warm scope pinned to it (whether it passed is the server's to judge: the capture
// checks its record). Then it keeps what a worker reuses (Docker images, cache volumes, the
// snapshot copy, and the git mirror with keepMirror) and removes the rest: the agent's config and
// machine token, the job's workspace, volumes and containers, the git mirror without keepMirror,
// the logs, and cloud-init's state and the machine id, so a worker booted from the disk runs its
// own boot script under an identity of its own. Last, warmScan checks that all of it is gone, and
// warmTrim discards the free blocks it left. It ends as BakeScript does: BakeDone and poweroff,
// or BakeFailed when a step, the scan or the trim failed.
// The code is never traced.
func WarmScript(j Join, keepMirror bool) string {
	labels := warmDropped(keepMirror)
	var vols string
	for _, l := range labels { // one call each: docker ANDs label filters
		vols += "docker volume ls -qf label=" + l + " | xargs -r docker volume rm\n"
	}
	return scriptHead + `set -eu
trap '{ tail -n 25 ` + bootLog + ` || :; echo ` + BakeFailed + `; } | con' EXIT
echo pitlane: joining
` + joinLine(j, " --no-service") + `set -x
/usr/local/bin/pitlane agent --once
docker ps -aq | xargs -r docker rm -fv
` + vols + `docker network prune -f
journalctl --rotate --vacuum-time=1s || true
rm -rf /var/log/journal/*` + warmRemoved("") + `
cloud-init clean --logs --machine-id || { cloud-init clean --logs; : >/etc/machine-id; }
` + warmScan("", labels) + warmTrim + bakeEnd
}

// warmTrim discards the filesystem's free blocks, once the journal holds the removals, so what
// was deleted and closed (the mirror's history, the bundle, the token) is not in the captured
// disk's unused space; it first closes the boot log, deleted but still open. A disk that cannot
// discard fails the build.
const warmTrim = "exec >/dev/null 2>&1\nsync\nfstrim / || { echo pitlane: fstrim failed | con; exit 1; }\n"

// warmDropped lists the labels of the volumes a prepared disk must not keep.
func warmDropped(keepMirror bool) []string {
	if keepMirror {
		return []string{api.LabelJob}
	}
	return []string{api.LabelJob, api.LabelMirror}
}

// warmRemoved lists, under root, what WarmScript removes by path: the agent's config and token
// and the job's files, its log (which held the join) and cloud-init's user-data. Each starts with
// a space.
func warmRemoved(root string) string {
	return paths(root, "/root/.config/pitlane", "/root/.pitlane/agent/jobs", "/root/.pitlane/agent/probe",
		"/root/.pitlane/agent/image-*.tar", "/var/log/pitlane*", "/var/lib/cloud/instance*")
}

// warmAbsent lists what the scan also requires gone, though WarmScript removes it only through
// cloud-init clean or never has it: cloud-init's logs and seed, and a Docker login.
func warmAbsent(root string) string {
	return paths(root, "/var/log/cloud-init*", "/var/lib/cloud/seed/*/user-data", "/root/.docker/config.json")
}

func paths(root string, ps ...string) (s string) {
	for _, p := range ps {
		s += " " + root + p
	}
	return s
}

// warmScan is WarmScript's last check before the capture, of the disk under root ("" in a
// script; a directory in tests): it fails the build if anything of warmRemoved or warmAbsent, a
// container, or a volume labelled with one of labels is still there. It prints only paths and
// volume or container names to the console, never what a file holds; a Docker call that fails
// fails it too.
func warmScan(root string, labels []string) string {
	listed := "docker ps -aq"
	for _, l := range labels {
		listed += "&&docker volume ls -qf label=" + l
	}
	return `l=
for p in` + warmRemoved(root) + warmAbsent(root) + `; do [ ! -e "$p" ] && [ ! -L "$p" ] || l="$l $p"; done
v=$(` + listed + `) || v="(docker failed)"
[ -z "$l$v" ] || { echo pitlane: left on disk:$l $v | con; exit 1; }
`
}
