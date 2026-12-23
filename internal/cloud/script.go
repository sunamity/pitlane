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
// checks its record). Then it keeps what a worker reuses (Docker images, the git mirror, cache
// volumes, the snapshot copy) and removes the rest: the agent's config and machine token, the
// job's workspace, volumes and containers, the logs, and cloud-init's state and the machine id,
// so a worker booted from the disk runs its own boot script under an identity of its own. It ends
// as BakeScript does: BakeDone and poweroff, or BakeFailed with its log's last lines when a step
// failed. The code is never traced.
func WarmScript(j Join) string {
	return scriptHead + `set -eu
trap '{ tail -n 25 ` + bootLog + `; echo ` + BakeFailed + `; } | con' EXIT
echo pitlane: joining
` + joinLine(j, " --no-service") + `set -x
/usr/local/bin/pitlane agent --once
rm -rf /root/.config/pitlane /root/.pitlane/agent/jobs /root/.pitlane/agent/probe /root/.pitlane/agent/image-*.tar
docker ps -aq | xargs -r docker rm -f
docker volume ls -qf label=` + api.LabelJob + ` | xargs -r docker volume rm
docker network prune -f
journalctl --rotate --vacuum-time=1s || true
rm -rf /var/log/journal/* /var/log/pitlane* /var/lib/cloud/instances
cloud-init clean --logs --machine-id || { cloud-init clean --logs; : >/etc/machine-id; }
` + bakeEnd
}
