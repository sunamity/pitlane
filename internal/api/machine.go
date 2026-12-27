package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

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
	// ServerPin is the pin of the server's TLS key (sha256//<base64>, curl's --pinnedpubkey
	// format) when server is https with a self-signed certificate: the commands pass it on, and
	// the machine trusts only that key. Empty for a publicly trusted certificate or plain http.
	ServerPin string `json:"server_pin,omitempty"`
	// PublicTLS says machines reach server over the server's public TLS listener, from
	// anywhere: no tailnet to join first.
	PublicTLS bool `json:"public_tls,omitempty"`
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
	// AgentPrompt is the invite as a prompt for a coding agent on the new machine: run the install
	// command, ask before installing prerequisites, and the gh command when the server is not
	// reachable yet.
	AgentPrompt string `json:"agent_prompt,omitempty"`
	// Warning is set when the server URL will not work from another machine (loopback).
	Warning string `json:"warning,omitempty"`
	// JoinLink is a page on the server's public address (serve.yaml join_url) to send to the
	// person whose computer joins: it shows the one command for their system (Windows, macOS,
	// Linux) and needs no tailnet. The code rides in the link's fragment, which browsers do not
	// send to any server. Empty without join_url.
	JoinLink string `json:"join_link,omitempty"`
	// WindowsCommand installs on Windows (admin PowerShell), through the public address: the
	// agent runs in a WSL2 distro and keeps running with nobody logged in. Empty without join_url.
	WindowsCommand string `json:"windows_command,omitempty"`
	// PublicInstallCommand is InstallCommand through the public address, for a macOS or Linux
	// machine not on the tailnet yet. Empty without join_url.
	PublicInstallCommand string `json:"public_install_command,omitempty"`
	// TailnetKeys says whether the installer gets a Tailscale auth key from the server (serve.yaml
	// tailscale), so the machine joins the tailnet with no sign-in.
	TailnetKeys bool `json:"tailnet_keys,omitempty"`
}

// TailnetKeyRequest asks for a Tailscale auth key with an unused join code (join.tailnet_key).
type TailnetKeyRequest struct {
	Code string `json:"code"`
}

// TailnetKey is a one-time, pre-authorized, non-ephemeral, tagged Tailscale auth key for a
// machine that joins: it puts the machine on the server's tailnet. It expires in minutes.
type TailnetKey struct {
	AuthKey   string    `json:"auth_key"`
	ExpiresAt time.Time `json:"expires_at"`
}

// TailnetKeysPerInvite caps the Tailscale keys one join code gets (retries of a failed install).
const TailnetKeysPerInvite = 3

// EvMachineTailnetKey is emitted when the server got a Tailscale auth key for a join code
// (never the key or the code).
const EvMachineTailnetKey = "machine.tailnet_key"

// DownloadFiles are the only names downloads.get serves (GET /dl/{file}): the release binaries,
// the base image per platform (a docker-save tar machines load, so no registry is needed), the
// macOS menu bar app (MacAppFile), the release's installer, the signature of their checksums and
// the checksums (last). `pitlane release fetch` puts them into the server's downloads_dir; GET
// /install.sh prefers that installer over the embedded one.
var DownloadFiles = []string{"pitlane-darwin-arm64", "pitlane-darwin-amd64", "pitlane-linux-arm64", "pitlane-linux-amd64",
	BaseImageFile(ImagePlatforms[0]), BaseImageFile(ImagePlatforms[1]), MacAppFile, "install.sh", "SHA256SUMS.sig", "SHA256SUMS"}

// MacAppFile is the macOS menu bar app (Pitlane.app, zipped). Releases before it have none, so
// it is an OptionalDownload: `pitlane release fetch` takes a release without it, and the
// installer skips the app when SHA256SUMS has no line for it.
const MacAppFile = "pitlane-macos-app.zip"

// OptionalDownload reports whether a download file may be missing from a release.
func OptionalDownload(name string) bool { return name == MacAppFile }

var releaseVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`)

// IsReleaseVersion reports whether v is a release tag (v1.2.3, v1.2.3-rc.1) rather than a
// development build ("dev", a commit hash).
func IsReleaseVersion(v string) bool { return releaseVersion.MatchString(v) }

// Approve-on-join: a machine without a join code asks to join (machines.request, no token), shows
// a verification code, and long-polls its request (machines.request_status) with the request
// secret in HeaderRequestSecret. An admin approves (machines.approve) or rejects it. The first
// poll after the approval creates the machine and receives its token, once.

// HeaderRequestSecret carries the secret of a join request on machines.request_status.
const HeaderRequestSecret = "X-Pitlane-Request-Secret"

// Join request events. machine.requested has no actor (no token made the request); its data
// carries the verification code, name, platform and source address.
const (
	EvMachineRequested = "machine.requested"
	EvMachineApproved  = "machine.approved"
	EvMachineRejected  = "machine.rejected"
)

// Join request states. A pending request past its expiry reads as expired; a request whose
// machine took its token is joined; replaced is a pending request the same machine asked again for.
const (
	RequestPending  = "pending"
	RequestApproved = "approved"
	RequestJoined   = "joined"
	RequestRejected = "rejected"
	RequestExpired  = "expired"
	RequestReplaced = "replaced"
)

// JoinAsk asks to join without a code (machines.request, no auth).
type JoinAsk struct {
	Name     string   `json:"name"`
	Budget   Budget   `json:"budget"`
	Labels   []string `json:"labels,omitempty"`
	Platform string   `json:"platform"`
	Version  string   `json:"version"`
	// InstallID is the agent install's id (agent.yaml install_id). A new request from the same
	// address with the same name or install id replaces its pending one.
	InstallID string `json:"install_id,omitempty"`
	// TokenHash is HashSecret of the machine token the machine made for itself (NewSecret("plm_"),
	// as the server makes machine tokens). The approved machine gets exactly that token, so the server never
	// sees it and a lost answer loses nothing.
	TokenHash string `json:"token_hash"`
}

// JoinAskResult is machines.request's answer. Secret is shown only here: it lets the machine
// poll this request, nothing else. ExpiresAt is when an undecided request lapses, for clients that
// wait that long or say so.
type JoinAskResult struct {
	ID        string    `json:"id"`
	Secret    string    `json:"secret"`
	Verify    string    `json:"verify"` // e.g. KITE-4821, shown on the machine; admins see KITE-····
	ExpiresAt time.Time `json:"expires_at"`
}

// MachineRequest is a join request as admins see it (machines.requests).
type MachineRequest struct {
	ID        string    `json:"id"`
	Verify    string    `json:"verify"` // with its digits hidden (MaskVerify), except in the approver's own answer
	State     string    `json:"state"`  // pending | approved | joined | rejected | expired | replaced
	Name      string    `json:"name"`   // the name it will join under (an approval may change it)
	Budget    Budget    `json:"budget"`
	Labels    []string  `json:"labels"`
	Platform  string    `json:"platform"`
	Version   string    `json:"version"`
	InstallID string    `json:"install_id,omitempty"`
	Source    string    `json:"source"` // the address the request came from
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	DecidedBy string    `json:"decided_by,omitempty"` // the admin token that approved or rejected it
}

// UnmarshalYAML keeps fractional job limits from being silently truncated to integers.
func (b *Budget) UnmarshalYAML(n *yaml.Node) error {
	var v struct {
		CPUs   float64
		Memory string
		Jobs   any
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	jobs, ok := v.Jobs.(int)
	if v.Jobs != nil && !ok {
		return fmt.Errorf("budget.jobs must be an integer")
	}
	*b = Budget{CPUs: v.CPUs, Memory: v.Memory, Jobs: jobs}
	return nil
}

// BudgetUpdate distinguishes a missing job count (keep it) from zero (clear it).
type BudgetUpdate struct {
	CPUs   float64 `json:"cpus,omitempty"`
	Memory string  `json:"memory,omitempty"`
	Jobs   *int    `json:"jobs,omitempty"`
}

// Report includes zero so an agent can remove its own limit.
func (b Budget) Report() BudgetUpdate {
	return BudgetUpdate{CPUs: b.CPUs, Memory: b.Memory, Jobs: new(b.Jobs)}
}

// Apply keeps the existing values for fields the caller left out.
func (u BudgetUpdate) Apply(b Budget) Budget {
	if u.CPUs != 0 {
		b.CPUs = u.CPUs
	}
	if u.Memory != "" {
		b.Memory = u.Memory
	}
	if u.Jobs != nil {
		b.Jobs = *u.Jobs
	}
	return b
}

// BudgetRequest updates the CPU/memory pair, the concurrent job limit, the machine's class
// limits, or any of them. Jobs set to zero clears just that override. Limits sets each class
// named to its count on this machine (0: it never takes the class); a negative count removes
// that class's limit set here. Reset alone clears all overrides, class limits included.
type BudgetRequest struct {
	BudgetUpdate
	Limits map[string]int `json:"limits,omitempty"`
	Reset  bool           `json:"reset,omitempty"`
}

// BudgetResult is machines.set_budget's answer: the machine, and warnings when the budget set is
// more than its host has by its latest sample (the runtime's VM on macOS). They do not refuse it:
// the sample may be missing or out of date.
type BudgetResult struct {
	Machine
	Warnings []string `json:"warnings,omitempty"`
}

// StatsReply answers machine.stats: Budget is the budget set on the server for the calling
// machine, which its agent uses instead of its own until it is reset. Absent (or a 204, from an
// older server or when none is set): the machine's own budget applies. Only the override is sent,
// never the budget in force: that would echo the budget the machine last reported, stale right
// after its config changed.
type StatsReply struct {
	Budget *Budget `json:"budget,omitempty"`
	// Upgrade tells the agent to upgrade to the server's release now (agent_upgrades).
	Upgrade *AgentUpgrade `json:"upgrade,omitempty"`
	// MinFreeDisk is the min_free_disk setting, bytes (absent when off): with less free on the
	// disk its jobs fill, the agent prunes its unused volumes and images early.
	MinFreeDisk int64 `json:"min_free_disk,omitempty"`
}

// DiskRecoverMargin is how far above min_free_disk a low disk must get for the machine to count
// as having room again (EvMachineDiskOK).
const DiskRecoverMargin = 1 << 30

// ApproveRequest approves a join request. Omitted fields keep what the machine asked for. Labels,
// when given, replace its labels.
type ApproveRequest struct {
	Name   string       `json:"name,omitempty"`
	Budget BudgetUpdate `json:"budget,omitempty"`
	Labels []string     `json:"labels,omitempty"`
}

// JoinRequestStatus is machines.request_status's answer: pending, or joined with the machine
// record, answered again to the secret's holder until the request expires (the machine already
// holds its token). A rejected or expired request is an error (join_rejected, join_expired).
type JoinRequestStatus struct {
	State   string   `json:"state"` // pending | joined
	Verify  string   `json:"verify"`
	Machine *Machine `json:"machine,omitempty"`
}

// VerifyMask hides the digits of a verification code wherever admins and their agents read it
// (KITE-····): only the joining machine shows them, so approving needs them from a person there.
const VerifyMask = "····"

// MaskVerify returns code with its digits hidden.
func MaskVerify(code string) string {
	if i := strings.LastIndexByte(code, '-'); i >= 0 {
		return code[:i+1] + VerifyMask
	}
	return VerifyMask
}

// RejectSourceRequest rejects every undecided join request from one source address.
type RejectSourceRequest struct {
	Source string `json:"source"`
}

var secretEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// NewSecret returns prefix + 160 random bits (32 base32 characters): tokens, codes and secrets.
func NewSecret(prefix string) string {
	b := make([]byte, 20)
	rand.Read(b) // never returns an error: crypto/rand crashes the program instead (Go 1.24+)
	return prefix + secretEncoding.EncodeToString(b)
}

// HashSecret is how a secret is stored and compared: hex SHA-256.
func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
