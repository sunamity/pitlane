package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

// maxHaves caps the commits a machine may list for bundle exclusion.
const maxHaves = 256

func (s *Server) machinesList(c *call) (any, error) {
	ms, err := s.store.Machines(c.r.Context(), c.org())
	if err != nil {
		return nil, err
	}
	for i := range ms {
		ms[i].Waiting = s.isWaiting(c.org(), ms[i].Name)
		ms[i].Upgrade = s.machineUpgrade(c.org(), ms[i].Name)
	}
	return ms, nil
}

func (s *Server) machinesInvite(c *call) (any, error) {
	var req api.InviteRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	ttl := 24 * time.Hour
	if req.TTL != "" {
		d, err := time.ParseDuration(req.TTL)
		if err != nil || d <= 0 {
			return nil, api.E(api.CodeBadRequest, "", "ttl %q must be a positive duration like 24h", req.TTL)
		}
		ttl = d
	}
	// The share link goes into commands and into the agent prompt's prose: one line, no spaces.
	req.ShareLink = strings.TrimSpace(req.ShareLink)
	if req.ShareLink != "" {
		if u, err := url.Parse(req.ShareLink); err != nil || u.Scheme != "https" || u.Host == "" || !oneToken(req.ShareLink) {
			return nil, api.E(api.CodeBadRequest, "", "share_link %q must be an https URL (a Tailscale share link)", req.ShareLink)
		}
	}
	if req.CPUs < 0 {
		return nil, api.E(api.CodeBadRequest, "", "cpus %g must be positive", req.CPUs)
	}
	if req.Memory != "" {
		if n, err := api.ParseSize(req.Memory); err != nil || n <= 0 {
			return nil, api.E(api.CodeBadRequest, "", "memory %q must be a size like 8GiB", req.Memory)
		}
	}
	server, err := s.inviteServer(c.r)
	if err != nil {
		return nil, err
	}
	code := newSecret(api.JoinCodePrefix)
	inv := api.Invite{Code: code, ExpiresAt: s.now().Add(ttl).UTC().Truncate(time.Second), Labels: emptyIfNil(req.Labels)}
	if err := s.store.CreateInvite(c.r.Context(), c.org(), hashSecret(code), inv.ExpiresAt, inv.Labels, c.p.Name); err != nil {
		return nil, err
	}
	return s.inviteResult(inv, server, req), nil
}

// inviteServer is the server URL an invite's commands use. Through ui_listen the request's host
// is the tunnel's, which serves no installer and no join: only public_url will do there.
func (s *Server) inviteServer(r *http.Request) (string, error) {
	if onUI(r) && s.opts.PublicURL == "" {
		return "", api.E(api.CodeBadRequest, "set public_url in serve.yaml so machines know the server's tailnet address",
			"this page came through the tunnel (ui_listen), whose address machines cannot join through; set public_url in serve.yaml so machines know the server's tailnet address")
	}
	server := s.publicURL(r)
	if !oneToken(server) {
		return "", api.E(api.CodeBadRequest, "", "the server URL %q has spaces or control characters; fix public_url in serve.yaml", server)
	}
	return server, nil
}

// oneToken reports whether s is non-empty and has no whitespace or control characters, so it can
// stand on one line of a command or a prompt.
func oneToken(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

// inviteResult adds the install commands and the ways onto the server's network to an invite.
func (s *Server) inviteResult(inv api.Invite, server string, req api.InviteRequest) api.InviteResult {
	shareLink := req.ShareLink
	// The code goes in the environment, not on a command line other processes can read (ps).
	code := "PITLANE_JOIN_CODE=" + api.ShellQuote(inv.Code)
	args := " --server " + api.ShellQuote(server)
	pin := s.pinFor(server)
	fetch := "curl -fsSL "
	if pin != "" {
		// A self-signed certificate: curl skips the CA check (-k) and checks the key's pin instead.
		args += " --pin " + api.ShellQuote(pin)
		fetch = "curl -fsSLk --pinnedpubkey " + api.ShellQuote(pin) + " "
	}
	direct := s.direct(server)
	if req.CPUs > 0 {
		args += " --cpus " + strconv.FormatFloat(req.CPUs, 'f', -1, 64)
	}
	if req.Memory != "" {
		args += " --memory " + api.ShellQuote(req.Memory)
	}
	res := api.InviteResult{Invite: inv, Server: server, ServerPin: pin, PublicTLS: direct,
		InstallCommand: fetch + api.ShellQuote(server+"/install.sh") + " | " + code + " sh -s --" + args,
		JoinCommand:    code + " pitlane machine join" + args,
	}
	if s.opts.ReleaseRepo != "" {
		tag := ""
		if api.IsReleaseVersion(s.opts.Version) {
			tag = " " + s.opts.Version
		}
		gh := args
		if shareLink != "" {
			gh += " --share-link " + api.ShellQuote(shareLink)
		}
		res.GHInstallCommand = "gh release download" + tag + " -R " + api.ShellQuote(s.opts.ReleaseRepo) + " -p install.sh -O - | " + code + " sh -s --" + gh
	}
	if direct {
		// The server answers over TLS from anywhere: no network to join first.
		res.Steps = []string{"Run the install command on the machine: it reaches the server at " + server + " over the internet (TLS" +
			map[bool]string{true: ", checked against the server's key pin", false: ""}[pin != ""] + ")."}
	} else {
		res.Steps = s.tailnetSteps(res, shareLink)
	}
	if s.opts.JoinURL != "" {
		j := s.opts.JoinURL
		res.JoinLink = s.joinLink(inv, req)
		res.TailnetKeys = s.tailscale != nil && !direct
		res.PublicInstallCommand = "curl -fsSL " + api.ShellQuote(j+"/join/install.sh") + " | " + code + " PITLANE_JOIN_URL=" + api.ShellQuote(j) + " sh -s --" + args
		ps := "$env:PITLANE_SERVER=" + psQuote(server) + "; $env:PITLANE_JOIN_URL=" + psQuote(j) + "; $env:PITLANE_JOIN_CODE=" + psQuote(inv.Code) + ";"
		if pin != "" {
			ps += " $env:PITLANE_SERVER_PIN=" + psQuote(pin) + ";"
		}
		if a := strings.TrimSpace(strings.Replace(strings.Replace(args, " --server "+api.ShellQuote(server), "", 1), " --pin "+api.ShellQuote(pin), "", 1)); a != "" {
			ps += " $env:PITLANE_INSTALL_ARGS=" + psQuote(a) + ";"
		}
		// Windows PowerShell 5.1 may default to TLS 1.0, which tunnels refuse: add TLS 1.2 (3072).
		res.WindowsCommand = psTLS + ps + " irm " + psQuote(j+"/join/install.ps1") + " | iex"
		tail := map[bool]string{true: ", and the computer joins the tailnet by itself.", false: "; they sign in to Tailscale once."}[res.TailnetKeys]
		if direct {
			tail = "."
		}
		res.Steps = append([]string{"(0) Easiest, from anywhere: send " + res.JoinLink + " to the computer's owner. It shows the one command for Windows, macOS or Linux" + tail}, res.Steps...)
	}
	res.AgentPrompt = agentPrompt(res, shareLink, direct)
	if loopbackURL(server) {
		res.Warning = "the server URL " + server + " is a loopback address that other machines cannot reach: set public_url in serve.yaml to the server's public (https) URL"
	}
	return res
}

// tailnetSteps are the ways onto the server's tailnet, for a server without a public TLS address.
func (s *Server) tailnetSteps(res api.InviteResult, shareLink string) []string {
	steps := []string{
		"(a) Same tailnet as the server: install Tailscale and sign in (macOS: brew install --cask tailscale-app; " +
			"Linux: curl -fsSL https://tailscale.com/install.sh | sh), then run the install command.",
	}
	if res.GHInstallCommand != "" {
		steps = append(steps, "(b) Not on a tailnet yet, but gh is signed in to GitHub: run "+res.GHInstallCommand+
			" . It installs and starts Tailscale first; add TS_AUTHKEY=KEY before sh (a reusable, non-ephemeral auth key of your own tailnet) to sign in without a browser.")
	}
	c := "(c) Own Tailscale account (another tailnet): ask the server's admin to share the server machine with you " +
		"(Tailscale admin console, Machines, Share) and accept the share link; then run the install command."
	if res.GHInstallCommand != "" {
		c += " The gh command takes --share-link URL and opens the link for you."
	}
	if shareLink != "" {
		c = "(c) Own Tailscale account (another tailnet): accept the share link " + shareLink + " first; then run the install command."
		if res.GHInstallCommand != "" {
			c += " The gh command already includes the link."
		}
	}
	return append(steps, c)
}

// agentPrompt is the invite as instructions for a coding agent on the new machine: the agent
// finds out what the machine lacks and runs the one command that fits, where a person would
// have to choose between the commands. The installer asks before it installs anything, and an
// agent has no terminal to answer on, so the agent asks the person and re-runs with --yes.
func agentPrompt(res api.InviteResult, shareLink string, direct bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Add this machine to Pitlane, the test runner server at %s. Run its installer:\n\n    %s\n\n", res.Server, res.InstallCommand)
	if direct {
		b.WriteString("- The installer checks Docker and the server, and installs what is missing only with consent. " +
			"It either stops and says what it would install, or asks [y/N]. Never answer its questions yourself: tell me what it wants to install, " +
			"and only after I agree, re-run it with --yes after `sh -s --`.\n")
		b.WriteString("- If it needs a sudo password, ask me for it.\n")
		b.WriteString("- If the server does not answer, tell me what the installer printed; do not change the --server or --pin values.\n")
		b.WriteString("- Don't add --cpus or --memory unless I ask: jobs may use all CPUs and half the memory.\n")
		fmt.Fprintf(&b, "- The join code works once and expires %s. Keep it out of files and commits.\n\n", res.ExpiresAt.UTC().Format("2 Jan 15:04 MST"))
		b.WriteString("When it is done, tell me the machine's name and whether it joined.")
		return b.String()
	}
	b.WriteString("- The installer checks Docker, Tailscale and the server, and installs what is missing only with consent. " +
		"It either stops and says what it would install, or asks [y/N]. Never answer its questions yourself: tell me what it wants to install, " +
		"and only after I agree, re-run it with --yes after `sh -s --`.\n")
	b.WriteString("- If it needs a sudo password or a sign-in in the browser, ask me to do that. It waits up to 5 minutes for a Tailscale sign-in, so give it that long.\n")
	b.WriteString("- If the server does not answer, this machine is not on the server's tailnet yet.")
	if res.GHInstallCommand != "" {
		fmt.Fprintf(&b, " If `gh auth status` succeeds, run this instead: it downloads the same installer from GitHub, which sets up Tailscale first:\n\n    %s\n\n  Otherwise", res.GHInstallCommand)
	} else {
		b.WriteString(" Then")
	}
	b.WriteString(" ask me to install Tailscale and sign in to the server's tailnet. If I use my own Tailscale account, tell me to ")
	if shareLink != "" {
		fmt.Fprintf(&b, "accept this share link of the server machine first: %s\n", shareLink)
	} else {
		b.WriteString("ask the server's admin to share the server machine with me first.\n")
	}
	b.WriteString("- Don't add --cpus or --memory unless I ask: jobs may use all CPUs and half the memory.\n")
	fmt.Fprintf(&b, "- The join code works once and expires %s. Keep it out of files and commits.\n\n", res.ExpiresAt.UTC().Format("2 Jan 15:04 MST"))
	b.WriteString("When it is done, tell me the machine's name and whether it joined.")
	return b.String()
}

func loopbackURL(server string) bool {
	u, err := url.Parse(server)
	if err != nil {
		return false
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && a.Unmap().IsLoopback()
}

// psTLS lets Windows PowerShell 5.1 speak TLS 1.2 (3072) for the rest of the line.
const psTLS = "[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor 3072; "

// psQuote quotes s for PowerShell (a single-quoted string: ” stands for ').
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// publicURL is the server URL for invites: public_url, else the tailnet address the server
// listens on, else the URL the request came in on.
func (s *Server) publicURL(r *http.Request) string {
	if s.opts.PublicURL != "" {
		return s.opts.PublicURL
	}
	if ap, err := netip.ParseAddrPort(s.opts.ListenAddr); err == nil && tailnetAddr(ap.Addr()) {
		return "http://" + ap.String()
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (s *Server) machinesJoin(c *call) (any, error) {
	var req api.JoinRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	if req.Code == "" {
		return nil, api.E(api.CodeInviteInvalid, "machines.invite", "a join code is required")
	}
	token := newSecret("plm_")
	m, err := s.store.Join(c.r.Context(), c.org(), hashSecret(req.Code), req, hashSecret(token))
	if err != nil {
		return nil, err
	}
	s.log.Info("machine joined", "machine", m.Name, "platform", m.Platform)
	if m.CloudWorker != "" {
		s.cloud.poke(m.CloudWorker) // a prepared disk's build submits its job now
	}
	return api.JoinResult{Machine: m, Token: token}, nil
}

// maxAsk caps the body of an unauthenticated join request.
const maxAsk = 16 << 10

// machinesRequest records a join request from a machine without a code (no token). Like every
// public operation but logging in, it is served on the main listener only: UIHandler does not
// route it (nor machines.request_status), so a request through the tunnel gets not_found.
//
// Each source address has a token bucket, taken before the body is read or the store is asked,
// so a flood from one address costs neither. The store applies the per-hour and pending limits.
func (s *Server) machinesRequest(c *call) (any, error) {
	source := sourceAddr(c.r)
	if !s.joinBuckets.take(bucketKey(source), s.now()) {
		return nil, api.E(api.CodeBusy, "retry in a few minutes, or ask an admin for an invite (pitlane machine invite)",
			"%s asked to join too often: at most %d at once, then %d an hour", source, joinBurst, int(time.Hour/joinRefill))
	}
	var req api.JoinAsk
	if err := decode(c, &req, maxAsk); err != nil {
		return nil, err
	}
	secret := newSecret("plr_")
	r, err := s.store.RequestJoin(c.r.Context(), c.org(), req, source, hashSecret(secret))
	if err != nil {
		return nil, err
	}
	s.log.Info("join request", "verify", api.MaskVerify(r.Verify), "name", r.Name, "platform", r.Platform, "source", r.Source)
	return api.JoinAskResult{ID: r.ID, Secret: secret, Verify: r.Verify, ExpiresAt: r.ExpiresAt}, nil
}

// sourceAddr is the address a request came from: the peer, never a forwarded-for header.
func sourceAddr(r *http.Request) string {
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return ap.Addr().Unmap().String()
	}
	return r.RemoteAddr
}

// machinesRequestStatus long-polls a join request until it is decided. The poll that first sees
// the approval creates the machine, with the token the machine made itself; later polls answer
// joined again, so an answer lost on the way costs nothing. Open polls are bounded server-wide
// (pollSlots) and per request (joinPolls: a newer poll ends the oldest).
func (s *Server) machinesRequestStatus(c *call) (any, error) {
	secret := strings.TrimSpace(c.r.Header.Get(api.HeaderRequestSecret))
	if secret == "" {
		return nil, api.E(api.CodeUnauthorized, "send the request secret in "+api.HeaderRequestSecret, "missing join request secret")
	}
	select {
	case s.pollSlots <- struct{}{}:
		defer func() { <-s.pollSlots }()
	default:
		return nil, api.E(api.CodeBusy, "retry in a few seconds", "the server has %d join request polls open", cap(s.pollSlots))
	}
	wait, err := waitParam(c)
	if err != nil {
		return nil, err
	}
	id, secretHash := c.r.PathValue("id"), hashSecret(secret)
	ctx, done := s.joinPolls.add(c.r.Context(), id+" "+secretHash)
	defer done()
	var out api.JoinRequestStatus
	err = s.poll(ctx, wait, func() (bool, error) {
		st, err := s.store.CollectJoin(ctx, c.org(), id, secretHash)
		out = st
		return st.State != api.RequestPending, err
	})
	if errors.Is(context.Cause(ctx), errSuperseded) {
		return nil, api.E(api.CodeSuperseded, "poll a join request from one place at a time", "a newer poll of join request %s took over", id)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) machinesRequests(c *call) (any, error) {
	return s.store.JoinRequests(c.r.Context(), c.org())
}

func (s *Server) machinesApprove(c *call) (any, error) {
	var req api.ApproveRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	return s.store.ApproveJoin(c.r.Context(), c.org(), c.r.PathValue("code"), req, c.p.Name)
}

func (s *Server) machinesRejectSource(c *call) (any, error) {
	var req api.RejectSourceRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		return nil, api.E(api.CodeBadRequest, "machines.requests", "source is required: the address shown on the requests")
	}
	return s.store.RejectJoinSource(c.r.Context(), c.org(), source, c.p.Name)
}

func (s *Server) machinesReject(c *call) (any, error) {
	return s.store.RejectJoin(c.r.Context(), c.org(), c.r.PathValue("ref"), c.p.Name)
}

func (s *Server) machineState(state string) handler {
	return func(c *call) (any, error) {
		return s.store.SetMachineState(c.r.Context(), c.org(), c.r.PathValue("name"), state, c.p.Name)
	}
}

// machinesSetBudget sets a machine's budget on the server, or with reset goes back to its own.
func (s *Server) machinesSetBudget(c *call) (any, error) {
	var req api.BudgetRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	var b *api.BudgetUpdate
	budget := req.BudgetUpdate != (api.BudgetUpdate{})
	switch {
	case req.Reset && (budget || len(req.Limits) > 0):
		return nil, api.E(api.CodeBadRequest, "", "reset takes no cpus, memory, jobs or limits")
	case !req.Reset && !budget && len(req.Limits) == 0:
		return nil, api.E(api.CodeBadRequest, "", "give jobs, both cpus and memory, limits, or reset: true")
	case budget:
		req.Memory = strings.TrimSpace(req.Memory)
		b = &req.BudgetUpdate
	}
	for class := range req.Limits { // checked before anything is written
		if !store.ValidName(class) {
			return nil, api.E(api.CodeBadRequest, "", "limit %s: not a class name", class)
		}
	}
	var m api.Machine
	var err error
	if budget || req.Reset {
		if m, err = s.store.SetMachineBudget(c.r.Context(), c.org(), c.r.PathValue("name"), b, c.p.Name); err != nil {
			return nil, err
		}
	}
	if len(req.Limits) > 0 {
		if m, err = s.store.SetMachineLimits(c.r.Context(), c.org(), c.r.PathValue("name"), req.Limits, c.p.Name); err != nil {
			return nil, err
		}
	}
	res := api.BudgetResult{Machine: m}
	if b != nil {
		res.Warnings = budgetWarnings(b.Apply(api.Budget{}), m.Host)
	}
	return res, nil
}

// budgetWarnings says where a budget is more than the machine has by its latest fresh host
// sample: the runtime's VM when jobs run in one (macOS), else the host. No sample, no warning.
func budgetWarnings(b api.Budget, h *api.HostStats) []string {
	if h == nil || h.Stale {
		return nil
	}
	what, cpus, mem := "host", h.CPUs, h.MemTotal
	if h.RuntimeMemTotal > 0 {
		what, cpus, mem = "container runtime's VM", h.RuntimeCPUs, h.RuntimeMemTotal
	}
	var out []string
	if cpus > 0 && b.CPUs > float64(cpus) {
		out = append(out, fmt.Sprintf("%g cpus is more than the %s has (%d): its jobs could be slowed down", b.CPUs, what, cpus))
	}
	if n, err := api.ParseSize(b.Memory); err == nil && mem > 0 && n > mem {
		out = append(out, fmt.Sprintf("%s is more than the %s has (%s): its jobs could be killed for memory", b.Memory, what, api.FormatMem(mem)))
	}
	return out
}

func (s *Server) machinesRemove(c *call) (any, error) {
	return nil, s.store.RemoveMachine(c.r.Context(), c.org(), c.r.PathValue("name"), c.p.Name)
}

// machineSelf returns the calling machine. It changes nothing (not even last_seen), so
// `machine join --skip-if-joined` and doctor can check a machine token.
func (s *Server) machineSelf(c *call) (any, error) {
	ms, err := s.store.Machines(c.r.Context(), c.org())
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		if m.Name == c.p.Machine {
			m.Waiting = s.isWaiting(c.org(), m.Name)
			return m, nil
		}
	}
	return nil, api.E(api.CodeNotFound, "pitlane machine join with a new code", "machine %s is not on the server", c.p.Machine)
}

// lease long-polls for a job that fits the calling machine. The machine counts as waiting while
// the poll is open (machines.list, if_idle).
func (s *Server) lease(c *call) (any, error) {
	var req api.LeaseRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	ctx, org, machine := c.r.Context(), c.org(), c.p.Machine
	if err := s.store.TouchMachine(ctx, org, machine, store.Touch{Budget: req.Budget, Labels: req.Labels, Version: req.Version,
		ServerBudget: req.ServerBudget}); err != nil {
		return nil, err
	}
	defer s.startWaiting(org, machine)()
	wait := time.Duration(min(max(req.WaitMs, 0), 60000)) * time.Millisecond
	var lease *api.Lease
	// Only a scheduling change or a threshold of the scheduler's rules can change the answer.
	err := s.pollUntil(ctx, wait, s.store.SchedChanges, func() (bool, time.Time, error) {
		c, err := s.store.Claim(ctx, org, machine, c.hash) // its token still: not a machine joined anew under its name
		lease = c.Lease
		return lease != nil, c.Recheck, err
	})
	if err != nil || lease == nil {
		return nil, err
	}
	return lease, nil
}

// machineStats keeps the calling machine's latest host sample (in memory, in the store).
func (s *Server) machineStats(c *call) (any, error) {
	var h api.HostStats
	if err := decode(c, &h, 4<<10); err != nil {
		return nil, err
	}
	if err := checkHostStats(&h); err != nil {
		return nil, err
	}
	host := h
	host.AgentVersion, host.Upgrade = "", nil // the agent's, not the host's: not in machines.list
	if err := s.store.SetHostStats(c.r.Context(), c.org(), c.p.Machine, host); err != nil {
		return nil, err
	}
	// The budget set on the server, for the agent to poll by, an upgrade to the server's release
	// when it is this machine's turn, and the free disk to keep (a 204 when none of them).
	up := s.upgradeFor(c.r.Context(), c.org(), c.p.Machine, h)
	b, err := s.store.BudgetOverride(c.r.Context(), c.org(), c.p.Machine)
	if api.IsCode(err, api.CodeNotFound) {
		err = nil // removed meanwhile: a 404 would read as an older server
	}
	if err != nil {
		return nil, err
	}
	set, err := s.store.Settings(c.r.Context(), c.org())
	if err != nil {
		return nil, err
	}
	floor := store.MinFreeDisk(set)
	if b == nil && up == nil && floor == 0 {
		return nil, nil
	}
	return api.StatsReply{Budget: b, Upgrade: up, MinFreeDisk: floor}, nil
}

// checkHostStats refuses negative numbers and brings the rest within bounds: CPU to 0-100 %,
// used memory and free disk to their totals.
func checkHostStats(h *api.HostStats) error {
	for _, f := range []*float64{h.CPUPercent, h.Load1, h.Load5, h.Load15} {
		if f != nil && *f < 0 {
			return api.E(api.CodeBadRequest, "", "host stats: %g is negative", *f)
		}
	}
	if h.CPUs < 0 || h.MemTotal < 0 || h.DiskTotal < 0 || h.HostDiskTotal < 0 || h.RuntimeCPUs < 0 || h.RuntimeMemTotal < 0 ||
		h.MemUsed != nil && *h.MemUsed < 0 || h.DiskFree != nil && *h.DiskFree < 0 || h.HostDiskFree != nil && *h.HostDiskFree < 0 {
		return api.E(api.CodeBadRequest, "", "host stats: sizes and counts must not be negative")
	}
	if len(h.RuntimeError) > api.RuntimeErrorMax {
		h.RuntimeError = strings.ToValidUTF8(h.RuntimeError[:api.RuntimeErrorMax], "")
	}
	h.RuntimeError = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, h.RuntimeError)
	if len(h.HostDiskName) > 32 || strings.ContainsFunc(h.HostDiskName, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return api.E(api.CodeBadRequest, "", "host stats: host_disk_name must be at most 32 printable characters")
	}
	if h.HostDiskFree != nil && h.HostDiskTotal > 0 {
		*h.HostDiskFree = min(*h.HostDiskFree, h.HostDiskTotal)
	}
	if h.CPUPercent != nil {
		*h.CPUPercent = min(*h.CPUPercent, 100)
	}
	if h.MemUsed != nil && h.MemTotal > 0 {
		*h.MemUsed = min(*h.MemUsed, h.MemTotal)
	}
	if h.DiskFree != nil && h.DiskTotal > 0 {
		*h.DiskFree = min(*h.DiskFree, h.DiskTotal)
	}
	return nil
}

func (s *Server) machineLog(c *call) (any, error) {
	offset, err := queryInt(c, "offset", 0)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, maxLog))
	if err != nil {
		return nil, api.E(api.CodeBadRequest, "send at most 32MiB per call", "reading the log body: %v", err)
	}
	mem, err := queryInt(c, "mem", 0)
	if err != nil {
		return nil, err
	}
	phase := c.r.URL.Query().Get("phase")
	if phase != "" && !slices.Contains(api.Phases, phase) {
		return nil, api.E(api.CodeBadRequest, "", "phase %q must be one of %s", phase, strings.Join(api.Phases, ", "))
	}
	reply, err := s.store.AppendLog(c.r.Context(), c.org(), c.p.Machine, c.r.PathValue("id"), c.r.URL.Query().Get("lease"), offset, data, max(mem, 0), phase)
	if api.IsCode(err, api.CodeConflict) {
		c.w.Header().Set(api.HeaderAccepted, strconv.FormatInt(reply.Accepted, 10))
	}
	if err != nil {
		return nil, err
	}
	return reply, nil
}

func (s *Server) machineBundle(c *call) (any, error) {
	ctx, lease := c.r.Context(), c.r.URL.Query().Get("lease")
	haves := list(c, "have")
	if len(haves) > maxHaves {
		haves = haves[:maxHaves]
	}
	for _, h := range haves {
		if err := validCommit(h); err != nil {
			return nil, err
		}
	}
	j, err := s.store.LeasedJob(ctx, c.org(), c.p.Machine, c.r.PathValue("id"), lease)
	if err != nil {
		return nil, err
	}
	release, err := s.gitSlot(ctx, -1) // the machine waits; its heartbeats keep the lease
	if err != nil {
		return nil, err
	}
	b, err := s.relay.Bundle(ctx, c.org(), j.Project, j.Commit, "refs/pitlane/job/"+lease, haves)
	release() // the bundle is built: sending the file needs no slot
	if err != nil || b == nil {
		return nil, err
	}
	defer b.Close()
	c.w.Header().Set("Content-Type", "application/x-git-bundle")
	c.w.Header().Set("Content-Length", strconv.FormatInt(b.Size, 10))
	c.w.WriteHeader(http.StatusOK)
	io.Copy(c.w, b)
	return written, nil
}

func (s *Server) machineReport(c *call) (any, error) {
	var rep api.Report
	if err := decode(c, &rep, maxReport); err != nil {
		return nil, err
	}
	lease := c.r.URL.Query().Get("lease")
	rep = s.releaseHandBack(c.r.Context(), c.org(), c.p.Machine, lease, rep)
	if err := s.store.Report(c.r.Context(), c.org(), c.p.Machine, c.r.PathValue("id"), lease, rep); err != nil {
		return nil, err
	}
	// A job that ended may decide its own snapshot candidates, or, as the last shard, its group's.
	s.settleSnapshots(c.r.Context())
	s.cloud.poke(c.p.Machine) // a prepared disk's build follows its job (its VM joins under its record's name)
	return nil, nil
}

// releaseHandBack decides what becomes of a job its machine hands back because its release may
// not build the job's image: a yield with api.YieldRelease (agents that know base_mismatch), or
// an error after the server answered base_mismatch for the lease (agents from before: they
// report it as an error, flagged infrastructure or not, as v0.9.5 sees a 409 as the job's fault). When an upgrade of the machine is coming, the job is requeued as a yield and held from
// the machine until it runs another release (no exclusion, no infra retry, no attempt); otherwise
// the attempt ends as an infrastructure error, which runs the job elsewhere, without a strike
// toward the machine's quarantine.
func (s *Server) releaseHandBack(ctx context.Context, org, machine, lease string, rep api.Report) api.Report {
	version, mismatched := s.mismatchedLease(lease)
	release := rep.State == api.StateYielded && rep.Reason == api.YieldRelease
	if !release && !(mismatched && rep.State == api.StateError) {
		return rep
	}
	if version == "" { // e.g. a server restart since base_mismatch: the version it last reported
		if ms, err := s.store.Machines(ctx, org); err == nil {
			for _, m := range ms {
				if m.Name == machine {
					version = m.Version
				}
			}
		}
	}
	if s.upgradeComing(ctx, org, machine, version) {
		return api.Report{State: api.StateYielded, Reason: api.YieldRelease}
	}
	reason := rep.Reason
	if release {
		reason = fmt.Sprintf("this machine's release (%s) may not build the job's image, which is keyed for another release's base, and no upgrade of it is coming (agent_upgrades, or no newer release on the server)", version)
	}
	return api.Report{State: api.StateError, Reason: reason, Infra: true, NoStrike: true}
}

var machineStates = map[string]string{
	"machines.drain":  sched.Draining,
	"machines.pause":  sched.Paused,
	"machines.resume": sched.Active,
}
