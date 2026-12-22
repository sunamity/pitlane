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
	fmt.Fprintf(&b, " --server %s", quote(j.Server))
	if j.Pin != "" {
		fmt.Fprintf(&b, " --pin %s", quote(j.Pin))
	}
	fmt.Fprintf(&b, " --name %s --cpus %s --memory %s", quote(j.Name), strconv.FormatFloat(j.CPUs, 'f', -1, 64), quote(api.FormatSize(j.Mem)))
	for _, l := range j.Labels {
		fmt.Fprintf(&b, " --label %s", quote(l))
	}
	return b.String()
}

// curlTLS is curl's options for the server: its pin instead of the CA check when self-signed.
func curlTLS(pin string) string {
	if pin == "" {
		return ""
	}
	return " -k --pinnedpubkey " + quote(pin)
}

// JoinScript joins a worker booted from a baked image: pitlane, Docker and the base image are on
// disk, so it only exchanges the code for a machine token and starts the agent. Its output goes
// to the serial console, which the provider keeps for debugging.
func JoinScript(j Join) string {
	return "#!/bin/sh\n! [ -w /dev/ttyS0 ] || exec >/dev/ttyS0 2>&1\necho pitlane: joining\n" +
		"PITLANE_JOIN_CODE=" + quote(j.Code) + " /usr/local/bin/pitlane machine join" + j.flags() + "\n"
}

// InstallScript joins a worker booted from a stock image: the server's installer installs Docker
// and pitlane first (about a minute more than JoinScript).
func InstallScript(j Join) string {
	return "#!/bin/sh\n! [ -w /dev/ttyS0 ] || exec >/dev/ttyS0 2>&1\necho pitlane: installing\n" +
		"curl -fsSL" + curlTLS(j.Pin) + " " + quote(j.Server+"/install.sh") + " | PITLANE_JOIN_CODE=" + quote(j.Code) +
		" sh -s --" + j.flags() + " --yes\n"
}

// BakeScript prepares a worker image for release on linux-amd64: Docker, then pitlane and its base
// image from the server's downloads of that release, both checked against the signed
// SHA256SUMS. It ends by printing BakeDone (or BakeFailed) on the serial console and powering off.
func BakeScript(server, pin, release string) string {
	dl := quote(server + "/dl/" + release)
	return `#!/bin/sh
! [ -w /dev/ttyS0 ] || exec >/dev/ttyS0 2>&1
set -eux
trap 'echo ` + BakeFailed + `' EXIT
export DEBIAN_FRONTEND=noninteractive
curl -fsSL https://get.docker.com | sh
systemctl enable docker
D=$(mktemp -d); cd "$D"
for f in SHA256SUMS SHA256SUMS.sig pitlane-linux-amd64 pitlane-base-linux-amd64.tar; do
curl -fsSL` + curlTLS(pin) + ` -o "$f" ` + dl + `/"$f"; done
echo ` + quote(build.ReleaseNamespace+" "+build.ReleaseSigningKey) + ` >signers
ssh-keygen -Y verify -f signers -I ` + build.ReleaseNamespace + ` -n ` + build.ReleaseNamespace + ` -s SHA256SUMS.sig <SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS
install -m 0755 pitlane-linux-amd64 /usr/local/bin/pitlane
docker load -i pitlane-base-linux-amd64.tar
cd /; rm -rf "$D"
cloud-init clean --logs --machine-id || cloud-init clean --logs
sync
trap - EXIT
echo ` + BakeDone + `
poweroff
`
}

// quote is a shell word.
func quote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:@%+=,") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
