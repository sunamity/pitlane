package api

import "regexp"

// HeaderAccepted carries LogReply.Accepted on a 409 conflict from machine.log (offset beyond what
// the server holds), so the agent can resend from that offset. An empty heartbeat at offset 0 also
// returns the accepted count.
const HeaderAccepted = "X-Pitlane-Accepted"

// EvMachineInvited is emitted when machines.invite creates a join code (never the code itself).
const EvMachineInvited = "machine.invited"

// InviteResult is what machines.invite returns: the invite plus the server URL a machine should
// join (serve.yaml public_url, or the URL the request came in on) and ready commands.
type InviteResult struct {
	Invite
	Server string `json:"server"`
	// InstallCommand installs pitlane and joins, on a machine that already reaches the server:
	// curl -fsSL <server>/install.sh | PITLANE_JOIN_CODE=<code> sh -s -- --server <server>.
	InstallCommand string `json:"install_command"`
	// GHInstallCommand fetches the installer from the GitHub release instead, for a machine that
	// is not on a tailnet with the server yet but has gh signed in. Empty when the server knows no
	// release repository (serve.yaml release_repo).
	GHInstallCommand string `json:"gh_install_command,omitempty"`
	// JoinCommand joins with a pitlane binary that is already installed.
	JoinCommand string `json:"join_command"`
	// Steps are the ways to get a new machine onto the server's network, for people.
	Steps []string `json:"steps"`
	// Warning is set when the server URL will not work from another machine (loopback).
	Warning string `json:"warning,omitempty"`
}

// DownloadFiles are the only names downloads.get serves (GET /dl/{file}): the release binaries,
// the base image per platform (a docker-save tar machines load, so no registry is needed), the
// release's installer, the signature of their checksums and the checksums (last). `pitlane
// release fetch` puts them into the server's downloads_dir; GET /install.sh prefers that
// installer over the embedded one.
var DownloadFiles = []string{"pitlane-darwin-arm64", "pitlane-darwin-amd64", "pitlane-linux-arm64", "pitlane-linux-amd64",
	BaseImageFile(ImagePlatforms[0]), BaseImageFile(ImagePlatforms[1]), "install.sh", "SHA256SUMS.sig", "SHA256SUMS"}

var releaseVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`)

// IsReleaseVersion reports whether v is a release tag (v1.2.3, v1.2.3-rc.1) rather than a
// development build ("dev", a commit hash).
func IsReleaseVersion(v string) bool { return releaseVersion.MatchString(v) }
