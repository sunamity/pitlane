package cli

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/agent"
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
)

func jobCount(n int) string {
	if n == 1 {
		return "1 job"
	}
	return fmt.Sprintf("%d jobs", n)
}

// budgetText also formats partial server overrides.
func budgetText(b api.Budget) string {
	if b.CPUs == 0 && b.Jobs > 0 {
		return jobCount(b.Jobs)
	}
	s := fmt.Sprintf("%g cpu / %s", b.CPUs, dash(b.Memory))
	if b.Jobs > 0 {
		s += " / " + jobCount(b.Jobs)
	}
	return s
}

func (a *App) cmdMachines(ctx context.Context, args []string) int {
	cf := a.newFlags("machines", "")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	ms, err := c.Machines(ctx)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(ms)
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "NAME\tSTATE\tONLINE\tHOST\tBUDGET\tFREE\tLABELS\tJOBS\tPLATFORM\tVERSION\tSEEN")
	for _, m := range ms {
		online := "no"
		if m.Online {
			online = "yes"
			if m.Waiting {
				online = "polling"
			}
		}
		free := fmt.Sprintf("%g cpu / %s", m.FreeCPUs, api.FormatSize(m.FreeMem))
		if m.FreeJobs != nil {
			free += " / " + jobCount(*m.FreeJobs)
		}
		state := m.State
		if av := m.Host; av != nil && av.Availability != nil {
			state += " (owner: " + strings.ReplaceAll(av.Availability.State, "_", " ") + ")"
		}
		if m.DiskState == api.DiskCritical {
			state += " (disk full: no new jobs)"
		}
		if m.Unhealthy != "" {
			state += " (unhealthy: no jobs)"
		}
		if q := m.Quarantine; q != nil {
			if q.Trial {
				state += " (quarantined: next job is a trial)"
			} else {
				state += " (quarantined for " + api.FormatWait(time.Until(q.Until)) + ")"
			}
		}
		budget := budgetText(m.Budget)
		if len(m.ClassLimits) > 0 {
			budget += " (limits " + limitsText(m.ClassLimits) + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", m.Name, state, online, hostSummary(m.Host, m.DiskState),
			budget, free, dash(strings.Join(m.Labels, ",")),
			len(m.Jobs), dash(m.Platform), dash(m.Version+upgradeText(m.Upgrade)), ago(m.LastSeen))
	}
	tw.Flush()
	// Why a machine takes no jobs, at full length.
	for _, m := range ms {
		if m.Unhealthy != "" {
			fmt.Fprintf(a.Stdout, "%s is unhealthy: %s\n", m.Name, m.Unhealthy)
		}
		if q := m.Quarantine; q != nil {
			fmt.Fprintf(a.Stdout, "%s is quarantined after infrastructure errors in a row (last: %s); `pitlane machine resume %s` lifts it now\n",
				m.Name, q.Reason, m.Name)
		}
	}
	return 0
}

// hostSummary is the whole machine's use by its latest sample, e.g. "63% cpu, 41.2GiB/57GiB,
// disk 29/926GiB free"; on macOS with the VM jobs run in ("vm 8GiB", its disk first, then the
// Mac's: "disk 4/60GiB free (low), host 29/926GiB free"). "stale" when the agent stopped reporting.
func hostSummary(h *api.HostStats, diskState string) string {
	if h == nil {
		return "-"
	}
	if h.Stale {
		return "stale"
	}
	var parts []string
	if h.CPUPercent != nil {
		parts = append(parts, fmt.Sprintf("%.0f%% cpu", *h.CPUPercent))
	}
	if h.MemUsed != nil && h.MemTotal > 0 {
		parts = append(parts, api.FormatMem(*h.MemUsed)+"/"+api.FormatMem(h.MemTotal))
	}
	if h.RuntimeMemTotal > 0 {
		parts = append(parts, "vm "+api.FormatMem(h.RuntimeMemTotal))
	}
	if d := diskText(h.DiskTotal, h.DiskFree); d != "" {
		if diskState != "" {
			d += " (" + diskState + ")"
		}
		parts = append(parts, "disk "+d)
	}
	if d := diskText(h.HostDiskTotal, h.HostDiskFree); d != "" {
		parts = append(parts, strings.ToLower(cmp.Or(h.HostDiskName, "host"))+" "+d)
	}
	return dash(strings.Join(parts, ", "))
}

// diskText is "29/926GiB free" (whole GiB), "" when unknown.
func diskText(total int64, free *int64) string {
	if free == nil || total <= 0 {
		return ""
	}
	if total < 1<<30 {
		return api.FormatMem(*free) + "/" + api.FormatMem(total) + " free"
	}
	return fmt.Sprintf("%d/%dGiB free", *free>>30, total>>30)
}

const machineUsage = "Usage: pitlane machine invite | join | requests | approve CODE | reject CODE|--source ADDR | leave | drain NAME | pause NAME | resume NAME | budget NAME [--cpus N --memory 8GiB] [--jobs N] [--limit class=N]...|--reset | remove NAME"

func (a *App) cmdMachine(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(a.Stderr, machineUsage)
		return ExitUsage
	}
	switch args[0] {
	case "invite":
		return a.machineInvite(ctx, args[1:])
	case "join":
		return a.machineJoin(ctx, args[1:])
	case "leave":
		return a.machineLeave(ctx, args[1:])
	case "requests":
		return a.machineRequests(ctx, args[1:])
	case "approve":
		return a.machineApprove(ctx, args[1:])
	case "reject":
		return a.machineReject(ctx, args[1:])
	case "drain", "pause", "resume", "remove":
		return a.machineState(ctx, args[0], args[1:])
	case "budget":
		return a.machineBudget(ctx, args[1:])
	case "-h", "--help", "help":
		fmt.Fprintln(a.Stdout, machineUsage)
		return 0
	}
	fmt.Fprintf(a.Stderr, "pitlane: unknown machine command %q\n", args[0])
	return ExitUsage
}

func (a *App) machineInvite(ctx context.Context, args []string) int {
	cf := a.newFlags("machine invite", "[--ttl 24h] [--label l]... [--cpus N] [--memory 8GiB] [--share-link URL] [--prompt]")
	cpus := cf.Float64("cpus", 0, "the machine's CPU budget, put into the install command (default: all)")
	memory := cf.String("memory", "", "the machine's memory budget, put into the install command (default: half)")
	ttl := cf.String("ttl", "", "how long the code is valid (default 24h, 1h with --prompt)")
	var labels multi
	labels.split = true
	cf.Var(&labels, "label", "suggested label for the machine (repeatable)")
	share := cf.String("share-link", "", "Tailscale share link to the server machine, for a person in their own tailnet (goes into the gh install command)")
	prompt := cf.Bool("prompt", false, "print only a prompt for a coding agent on the new machine, which runs the right install command")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	if *prompt && *ttl == "" {
		*ttl = "1h" // the code goes into the agent's chat, so it lives briefly
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var inv api.InviteResult
	if err := c.Do(ctx, "machines.invite", nil, nil, api.InviteRequest{TTL: *ttl, Labels: labels.vals, ShareLink: *share, CPUs: *cpus, Memory: *memory}, &inv); err != nil {
		return a.fail(cf.c, err)
	}
	if inv.JoinCommand == "" { // a server from before install commands
		inv.JoinCommand = "PITLANE_JOIN_CODE=" + inv.Code + " pitlane machine join --server " + c.Server
	}
	if *prompt && inv.AgentPrompt == "" {
		// The code exists now; say so, so it can be used the old way rather than wasted.
		cmd := inv.InstallCommand
		if cmd == "" {
			cmd = inv.JoinCommand
		}
		return a.fail(cf.c, fmt.Errorf("the server is older than --prompt; the code it made works with this command:\n  %s", cmd))
	}
	if *prompt && cf.c.json {
		a.printJSON(map[string]any{"invite": inv, "prompt": inv.AgentPrompt, "install_command": inv.InstallCommand})
		return 0
	}
	if *prompt {
		fmt.Fprintln(a.Stdout, inv.AgentPrompt)
		if inv.Warning != "" {
			fmt.Fprintf(a.Stderr, "warning: %s\n", inv.Warning)
		}
		return 0
	}
	if cf.c.json {
		a.printJSON(map[string]any{"invite": inv, "command": inv.JoinCommand, "install_command": inv.InstallCommand})
		return 0
	}
	w := a.Stdout
	fmt.Fprintf(w, "One-time join code, valid until %s.\n\n", inv.ExpiresAt.Format("2006-01-02 15:04 MST"))
	if inv.JoinLink != "" {
		how := "they sign in to Tailscale once"
		if inv.TailnetKeys {
			how = "the computer joins the tailnet by itself"
		}
		fmt.Fprintf(w, "Send this link to the computer's owner (it shows the one command for Windows, macOS or Linux; %s):\n\n  %s\n\n", how, inv.JoinLink)
	}
	if inv.InstallCommand != "" {
		fmt.Fprintf(w, "On the new machine (it installs missing prerequisites with your consent, pitlane, and the agent service):\n\n  %s\n\n", inv.InstallCommand)
	}
	if len(inv.Steps) > 0 {
		fmt.Fprintln(w, "The machine must reach the server first:")
		for _, s := range inv.Steps {
			fmt.Fprintf(w, "  %s\n", s)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "With pitlane already installed:\n\n  %s\n", inv.JoinCommand)
	fmt.Fprintln(w, "\nWithout a code, the same commands ask to join instead and wait: approve the machine with `pitlane machine requests`\nand `pitlane machine approve CODE` (the code it shows), unless settings join_requests is off.")
	if inv.Warning != "" {
		fmt.Fprintf(a.Stderr, "warning: %s\n", inv.Warning)
	}
	return 0
}

// physicalMemory returns the host's RAM in bytes, or 0 if unknown.
func (a *App) physicalMemory(ctx context.Context) int64 {
	switch a.GOOS {
	case "darwin":
		out, err := a.System(ctx, "sysctl", "-n", "hw.memsize")
		if err == nil {
			n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
			return n
		}
	case "linux":
		b, err := os.ReadFile("/proc/meminfo")
		if err == nil {
			for _, l := range strings.Split(string(b), "\n") {
				if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemTotal:" {
					n, _ := strconv.ParseInt(f[1], 10, 64)
					return n << 10
				}
			}
		}
	}
	return 0
}

func (a *App) machineJoin(ctx context.Context, args []string) int {
	cf := a.newFlags("machine join", "--server URL [--code CODE | --code - | --wait 30m] [--name N] [--cpus C] [--memory 8GiB] [--jobs N] [--label l]... [--docker-host unix:///path] [--helper-image REF] [--no-service] [--skip-if-joined]\n\nWithout a join code it asks the server to join and waits for an admin to approve (`pitlane machine approve CODE`).")
	code := cf.String("code", "", "join code from `pitlane machine invite`; - reads it from stdin. Better kept off the command line: the PITLANE_JOIN_CODE environment variable")
	wait := cf.Duration("wait", 30*time.Minute, "without a join code: how long to wait for an admin to approve the join request")
	name := cf.String("name", "", "machine name (default: host name)")
	cpus := cf.Float64("cpus", 0, "CPUs jobs may use (default: all)")
	memory := cf.String("memory", "", "memory jobs may use (default: half the RAM)")
	jobs := cf.Int("jobs", 0, "maximum concurrent jobs (0: unlimited)")
	var labels multi
	labels.split = true
	cf.Var(&labels, "label", "machine label (repeatable)")
	noService := cf.Bool("no-service", false, "do not install auto-start; run `pitlane agent` yourself")
	dockerHost := cf.String("docker-host", "", "container runtime socket for the agent (default: discovered; e.g. a Podman socket)")
	helperRef := cf.String("helper-image", "", "helper and base image for the agent (default "+agent.DefaultHelperImage()+", loaded from the server)")
	skipJoined := cf.Bool("skip-if-joined", false, "if the server still accepts this machine's agent token, keep that join (the code is not used) and apply the given options; with another --server (and --pin), the agent moves to it")
	cf.pinFlag()
	if _, c, ok := a.parseExact(cf, args, 0); !ok {
		return c
	}
	pin, err := a.pin(cf)
	if err != nil {
		return a.usageErr(cf, "%v", err)
	}
	switch *code {
	case "-":
		line, err := bufio.NewReader(a.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return a.usageErr(cf, "--code -: no join code on stdin")
		}
		*code = strings.TrimSpace(line)
	case "":
		*code = strings.TrimSpace(a.Env.Getenv("PITLANE_JOIN_CODE"))
	}
	if cf.c.server == "" {
		return a.usageErr(cf, "--server is required")
	}
	if *jobs < 0 {
		return a.usageErr(cf, "--jobs must be non-negative")
	}
	if *code == "" && *wait <= 0 {
		return a.usageErr(cf, "--wait must be positive")
	}
	if *dockerHost != "" && !strings.HasPrefix(*dockerHost, "unix://") && !strings.HasPrefix(*dockerHost, "tcp://") {
		return a.usageErr(cf, "--docker-host must be unix:///path or tcp://host:port")
	}
	if *memory != "" {
		if _, err := api.ParseSize(*memory); err != nil {
			return a.usageErr(cf, "%v", err)
		}
	}
	path := a.Env.AgentConfigPath()
	server := client.NormalizeServer(cf.c.server)
	if *skipJoined {
		if old, err := agent.ReadConfig(path); err == nil {
			if pin == "" && client.SameServer(old.Server, server) {
				pin = old.ServerPin // the same server as before: its pin still holds
			}
			m, err := machineSelf(ctx, server, old.Token, pin)
			switch {
			case err == nil:
				// Still joined: keep the token and install id, take the server URL (and its pin) as
				// given, and apply the options that were passed.
				updated := []string{}
				moved := !client.SameServer(old.Server, server) || old.ServerPin != pin
				old.Server, old.ServerPin = server, pin
				if moved {
					updated = append(updated, "server")
				}
				cf.Visit(func(f *flag.Flag) {
					switch f.Name {
					case "name":
						// The server knows this machine by its joined name, and the agent labels its
						// containers and volumes with it; renaming here would orphan them.
						if *name != m.Name {
							fmt.Fprintf(a.Stderr, "warning: keeping the joined name %q (--name %q ignored; `pitlane machine leave` and re-join to rename)\n", m.Name, *name)
						}
						return
					case "cpus":
						old.Budget.CPUs = *cpus
					case "memory":
						old.Budget.Memory = *memory
					case "jobs":
						old.Budget.Jobs = *jobs
					case "label":
						old.Labels = labels.vals
					case "docker-host":
						old.DockerHost = *dockerHost
					case "helper-image":
						old.HelperImage = *helperRef
					default:
						return
					}
					updated = append(updated, f.Name)
				})
				if err := old.Validate(); err != nil { // e.g. --cpus 0: the agent would not start
					return a.usageErr(cf, "%v", err)
				}
				if err := old.Save(path); err != nil {
					return a.fail(cf.c, err)
				}
				if b := m.BudgetOverride; b != nil && b.CPUs > 0 && (slices.Contains(updated, "cpus") || slices.Contains(updated, "memory")) {
					fmt.Fprintf(a.Stderr, "warning: the server sets this machine's budget (%g cpu / %s), which wins until an admin resets it "+
						"(`pitlane machine budget %s --reset`); --cpus and --memory change only the machine's own\n", b.CPUs, b.Memory, m.Name)
				}
				if b := m.BudgetOverride; b != nil && b.Jobs > 0 && slices.Contains(updated, "jobs") {
					fmt.Fprintf(a.Stderr, "warning: the server limits this machine to %s until an admin runs `pitlane machine budget %s --jobs 0`\n", jobCount(b.Jobs), m.Name)
				}
				result := map[string]any{"already_joined": true, "machine": m, "config": path, "updated": updated}
				if !a.startAgent(ctx, cf.c, old, *noService, result) {
					return ExitUsage
				}
				if cf.c.json {
					a.printJSON(result)
					return 0
				}
				unused := "the join code was not used"
				if *code == "" {
					unused = "no join request was made"
				}
				fmt.Fprintf(a.Stdout, "Already joined %s as %q (agent config %s); %s.\n", server, m.Name, path, unused)
				if len(updated) > 0 {
					fmt.Fprintf(a.Stdout, "Updated in the agent config: %s.\n", strings.Join(updated, ", "))
				}
				return 0
			case api.IsCode(err, api.CodeUnauthorized) || api.IsCode(err, api.CodeForbidden) || api.IsCode(err, api.CodeNotFound):
				// The server no longer knows this token (machine removed, another server), or the
				// token is valid but its machine record is gone (not_found): join with the code
				// (or ask to join).
				// The install id is kept below.
			default:
				// Unknown whether the token still works: change nothing.
				return a.fail(cf.c, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return a.fail(cf.c, err)
		}
	}
	if *name == "" {
		h, _ := a.Hostname()
		*name, _, _ = strings.Cut(h, ".")
	}
	if *cpus <= 0 {
		*cpus = float64(runtime.NumCPU())
	}
	if *memory == "" {
		total := a.physicalMemory(ctx)
		if total <= 0 {
			return a.usageErr(cf, "cannot detect the RAM size: pass --memory (e.g. 8GiB)")
		}
		half := total / 2 >> 30
		if half < 1 {
			half = 1
		}
		*memory = fmt.Sprintf("%dGiB", half)
	}
	// Keep the install id of an earlier join on this machine: the agent only cleans up what
	// carries its install id, so a new one would orphan the earlier install's leftovers.
	installID := agent.NewInstallID()
	if old, err := agent.LoadConfig(path); err == nil && old.InstallID != "" {
		installID = old.InstallID
	}
	cl := client.New(client.Config{Server: server, Pin: pin})
	cl.UserAgent = "pitlane-cli/" + Version
	budget := api.Budget{CPUs: *cpus, Memory: *memory, Jobs: *jobs}
	platform := a.GOOS + "/" + runtime.GOARCH
	var res api.JoinResult
	if *code != "" {
		res, err = cl.Join(ctx, api.JoinRequest{Code: *code, Name: *name, Budget: budget, Labels: labels.vals, Platform: platform, Version: Version})
	} else {
		res, err = a.requestJoin(ctx, cf.c, cl, api.JoinAsk{Name: *name, Budget: budget, Labels: labels.vals, Platform: platform,
			Version: Version, InstallID: installID}, *wait)
	}
	if err != nil {
		return a.fail(cf.c, err)
	}
	// The machine's record is what counts: an admin's approval may have changed its budget or
	// labels, and the agent sends both with every lease poll. The budget is the machine's own,
	// never one set on the server meanwhile (that stays on the server until reset).
	if own := res.Machine.MachineBudget; own != nil && own.CPUs > 0 {
		budget = *own
	} else if res.Machine.Budget.CPUs > 0 {
		budget = res.Machine.Budget
	}
	cfg := &agent.Config{Server: cl.Server, ServerPin: pin, Token: res.Token, Name: res.Machine.Name, Budget: budget, Labels: res.Machine.Labels,
		DockerHost: *dockerHost, HelperImage: *helperRef, InstallID: installID}
	if cfg.Name == "" {
		cfg.Name = *name
	}
	if len(cfg.Labels) == 0 {
		cfg.Labels = labels.vals
	}
	if err := cfg.Save(path); err != nil {
		return a.fail(cf.c, err)
	}
	result := map[string]any{"machine": res.Machine, "config": path}
	if !a.startAgent(ctx, cf.c, cfg, *noService, result) {
		return ExitUsage
	}
	if cf.c.json {
		a.printJSON(result)
		return 0
	}
	fmt.Fprintf(a.Stdout, "Joined as %q (%s). Agent config: %s\n", cfg.Name, budgetText(budget), path)
	if *noService {
		fmt.Fprintln(a.Stdout, "Start the agent with: pitlane agent")
	}
	return 0
}

// joinPollMax is the longest single poll of a join request (the server's long-poll cap).
const joinPollMax = 60 * time.Second

// requestJoin asks the server to join without a code, shows the verification code and waits up
// to wait for an admin's decision. Approved, it returns the machine and its token as a join does.
//
// The machine makes its own token and sends only its hash: the approved machine gets that token,
// so the server never sees it, and an answer lost on the way is simply asked for again.
func (a *App) requestJoin(ctx context.Context, c common, cl *client.Client, ask api.JoinAsk, wait time.Duration) (api.JoinResult, error) {
	token := api.NewSecret("plm_")
	ask.TokenHash = api.HashSecret(token)
	r, err := cl.RequestJoin(ctx, ask)
	if err != nil {
		return api.JoinResult{}, err
	}
	w := a.Stdout
	if c.json {
		w = a.Stderr
	}
	fmt.Fprintf(w, "\nWaiting for approval… verification code %s\n\n", r.Verify)
	fmt.Fprintf(w, "  Approve it in Pitlane (Machines → Pending) or with `pitlane machine approve %s`.\n", r.Verify)
	fmt.Fprintf(w, "  The admin sees only %s: give them the whole code. Waiting up to %s.\n\n", api.MaskVerify(r.Verify), wait)
	deadline := time.Now().Add(wait)
	failures := 0
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return api.JoinResult{}, &api.Error{Code: "join_pending", Message: fmt.Sprintf("join request %s was not approved within %s", r.Verify, wait),
				Next: "run this again with a longer --wait (the new request replaces this one), or ask an admin for an invite"}
		}
		st, err := cl.JoinRequestStatus(ctx, r.ID, r.Secret, min(left, joinPollMax).Milliseconds())
		if err != nil {
			// The server may restart, the network drop, or the server be at its poll limit while we
			// wait (busy, superseded): retry for a while. A lost answer is simply asked for again.
			transient := api.IsCode(err, api.CodeInternal) || api.IsCode(err, api.CodeBusy) || api.IsCode(err, api.CodeSuperseded)
			if ctx.Err() == nil && transient && failures < a.RetryMax {
				failures++
				select {
				case <-time.After(a.RetryDelay):
				case <-ctx.Done():
				}
				continue
			}
			return api.JoinResult{}, err
		}
		failures = 0
		if st.State == api.RequestJoined {
			if st.Machine == nil {
				return api.JoinResult{}, api.E(api.CodeInternal, "", "join request %s: approved, but the server sent no machine", r.Verify)
			}
			fmt.Fprintf(w, "Approved.\n")
			return api.JoinResult{Machine: *st.Machine, Token: token}, nil
		}
	}
}

func (a *App) machineRequests(ctx context.Context, args []string) int {
	cf := a.newFlags("machine requests", "(pending join requests, codes without their digits; approve with `pitlane machine approve CODE`, the full code read off the machine)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var rs []api.MachineRequest
	if err := c.Do(ctx, "machines.requests", nil, nil, nil, &rs); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(rs)
		return 0
	}
	if len(rs) == 0 {
		fmt.Fprintln(a.Stdout, "No pending join requests.")
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "VERIFY\tNAME\tPLATFORM\tBUDGET\tLABELS\tSOURCE\tAGE")
	for _, r := range rs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Verify, r.Name, dash(r.Platform), budgetText(r.Budget),
			dash(strings.Join(r.Labels, ",")), r.Source, ago(r.CreatedAt))
	}
	tw.Flush()
	return 0
}

func (a *App) machineApprove(ctx context.Context, args []string) int {
	cf := a.newFlags("machine approve", "CODE [--name N] [--cpus C] [--memory 8GiB] [--jobs N] [--label l]...  (CODE: the verification code the machine shows, e.g. KITE-4821; labels replace the requested ones)")
	name := cf.String("name", "", "machine name (default: the requested one)")
	cpus := cf.Float64("cpus", 0, "CPUs jobs may use (default: the requested budget)")
	memory := cf.String("memory", "", "memory jobs may use (default: the requested budget)")
	jobs := cf.Int("jobs", 0, "maximum concurrent jobs (default: as requested, 0: unlimited)")
	var labels multi
	labels.split = true
	cf.Var(&labels, "label", "machine label, replacing the requested labels (repeatable)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	if *memory != "" {
		if _, err := api.ParseSize(*memory); err != nil {
			return a.usageErr(cf, "%v", err)
		}
	}
	if *jobs < 0 {
		return a.usageErr(cf, "--jobs must be non-negative")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var r api.MachineRequest
	req := api.ApproveRequest{Name: *name, Budget: api.BudgetUpdate{CPUs: *cpus, Memory: *memory}, Labels: labels.vals}
	if given(cf)["jobs"] {
		req.Budget.Jobs = jobs
	}
	if err := c.Do(ctx, "machines.approve", map[string]string{"code": pos[0]}, nil, req, &r); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(r)
		return 0
	}
	fmt.Fprintf(a.Stdout, "Approved %s: %q (%s) joins at its next poll.\n", r.Verify, r.Name, budgetText(r.Budget))
	return 0
}

func (a *App) machineReject(ctx context.Context, args []string) int {
	cf := a.newFlags("machine reject", "CODE|ID | --source ADDR")
	source := cf.String("source", "", "reject every undecided request from this source address")
	pos, code, ok := a.parseExact(cf, args, -1)
	if !ok {
		return code
	}
	want := 1 // a request, or with --source none
	if *source != "" {
		want = 0
	}
	if len(pos) != want {
		return a.usageErr(cf, "give a request (its code or id) or --source ADDR")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	// --json prints what the operation returns: the request, or the list for --source.
	var rs []api.MachineRequest
	var out any = &rs
	if *source != "" {
		err = c.Do(ctx, "machines.reject_source", nil, nil, api.RejectSourceRequest{Source: *source}, &rs)
	} else {
		var r api.MachineRequest
		err = c.Do(ctx, "machines.reject", map[string]string{"ref": pos[0]}, nil, nil, &r)
		rs, out = []api.MachineRequest{r}, r
	}
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(out)
		return 0
	}
	if len(rs) == 0 {
		fmt.Fprintf(a.Stdout, "No undecided requests from %s.\n", *source)
	}
	for _, r := range rs {
		fmt.Fprintf(a.Stdout, "Rejected %s (%s from %s).\n", r.Verify, r.Name, r.Source)
	}
	return 0
}

// machineSelf asks the server at server which machine the agent token belongs to (machine.self,
// which changes nothing). A rejected token fails with unauthorized or forbidden; a token whose
// machine record is gone fails with not_found.
func machineSelf(ctx context.Context, server, token, pin string) (api.Machine, error) {
	c := client.New(client.Config{Server: server, Token: token, Pin: pin})
	c.UserAgent = "pitlane-cli/" + Version
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var m api.Machine
	err := c.Do(ctx, "machine.self", nil, nil, nil, &m)
	return m, err
}

// startAgent ends both join paths: it installs the agent service, which (re)starts the agent on
// this binary and the config just written, then gets the helper image, so a problem with it is
// noticed now rather than at the first job. It reports false (after printing why) if the
// service could not be installed.
func (a *App) startAgent(ctx context.Context, c common, cfg *agent.Config, noService bool, result map[string]any) bool {
	if !noService {
		s, err := a.ensureService(ctx)
		if err != nil {
			fmt.Fprintf(a.Stderr, "pitlane: wrote %s, but auto-start failed: %v\nnext: run `pitlane agent`, or fix the error and re-run with --skip-if-joined\n", a.Env.AgentConfigPath(), err)
			return false
		}
		result["service"] = s.path
		if !c.json {
			fmt.Fprintf(a.Stdout, "Installed %s\n", s.describe)
		}
	}
	result["helper_image"] = a.pullHelper(ctx, c, cfg)
	return true
}

// ensureService installs the agent service for this binary and (re)starts the agent.
func (a *App) ensureService(ctx context.Context) (service, error) {
	bin, err := a.Executable()
	if err == nil {
		bin, err = filepath.Abs(bin)
	}
	if err != nil {
		return service{}, err
	}
	return a.installService(ctx, bin)
}

// pullHelper gets the agent's helper image after a join (from the server's downloads, no
// registry: agent.BaseLoader), so a problem is noticed now rather than at the first job. A
// failure is a warning with the fix, never a failed join.
func (a *App) pullHelper(ctx context.Context, c common, cfg *agent.Config) map[string]any {
	ref := helperImage(cfg)
	if !c.json {
		fmt.Fprintf(a.Stdout, "Getting the helper image %s ...\n", ref)
	}
	pctx, cancel := context.WithTimeout(ctx, helperPullTimeout)
	defer cancel()
	how, err := a.EnsureImage(pctx, cfg.DockerHost, cfg.Server, cfg.ServerPin, ref)
	if err == nil {
		return map[string]any{"image": ref, "ok": true, "how": how}
	}
	hint := pullHint(ref, err)
	fmt.Fprintf(a.Stderr, "warning: cannot get %s: %v\n  fix: %s\n  Jobs on this machine fail until the agent can get it; `pitlane doctor` checks again.\n", ref, err, hint)
	return map[string]any{"image": ref, "ok": false, "error": err.Error(), "next": hint}
}

func (a *App) machineLeave(ctx context.Context, args []string) int {
	cf := a.newFlags("machine leave", "(stops and removes the agent service and its config; the server keeps the machine until `pitlane machine remove`)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	found, err := a.removeService(ctx)
	if err != nil {
		return a.fail(cf.c, err)
	}
	path := a.Env.AgentConfigPath()
	name := ""
	if cfg, err := agent.LoadConfig(path); err == nil {
		name = cfg.Name
	}
	rmErr := os.Remove(path)
	if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return a.fail(cf.c, rmErr)
	}
	if cf.c.json {
		a.printJSON(map[string]any{"service_removed": found, "config_removed": rmErr == nil, "machine": name})
		return 0
	}
	if !found && rmErr != nil {
		fmt.Fprintln(a.Stdout, "Nothing to remove: no agent service or config on this machine.")
		return 0
	}
	fmt.Fprintln(a.Stdout, "Removed the agent service and config.")
	if name != "" {
		fmt.Fprintf(a.Stdout, "To forget it on the server: pitlane machine remove %s\n", name)
	}
	return 0
}

// machineBudget sets a machine's budget on the server (machines.set_budget), or resets it to the
// machine's own.
func (a *App) machineBudget(ctx context.Context, args []string) int {
	cf := a.newFlags("machine budget", "NAME [--cpus N --memory 8GiB] [--jobs N] [--limit class=N]... | NAME --reset\n\nA budget set on the server wins over the machine's own (its agent config) until --reset.\nA class limit set here stands in for the settings limit on this machine alone (0: it never takes the class),\nbut a class the settings hold (0) stays held.")
	cpus := cf.Float64("cpus", 0, "CPUs jobs may use")
	memory := cf.String("memory", "", "memory jobs may use (e.g. 8GiB)")
	jobs := cf.Int("jobs", 0, "maximum concurrent jobs on this machine (0: clear only the job limit override)")
	limits := kv{}
	cf.Var(limits, "limit", "class limit on this machine alone, class=N: at most N running jobs of that class here, 0 never; class= removes it (repeatable)")
	reset := cf.Bool("reset", false, "clear all overrides, class limits included, and use the machine's own budget")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	set := given(cf)
	pair := set["cpus"] || set["memory"]
	classes := map[string]int{}
	for k, v := range limits {
		n, err := strconv.Atoi(v)
		switch {
		case v == "":
			n = -1 // remove it
		case err != nil || n < 0:
			return a.usageErr(cf, "--limit %s=%s: want a number >= 0", k, v)
		}
		classes[k] = n
	}
	switch {
	case *reset && (pair || set["jobs"] || len(classes) > 0):
		return a.usageErr(cf, "--reset takes no --cpus, --memory, --jobs or --limit")
	case set["jobs"] && *jobs < 0:
		return a.usageErr(cf, "--jobs must be non-negative")
	case pair && (*cpus <= 0 || *memory == ""):
		return a.usageErr(cf, "give both --cpus and --memory")
	case !*reset && !pair && !set["jobs"] && len(classes) == 0:
		return a.usageErr(cf, "give --jobs, both --cpus and --memory, --limit, or --reset")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var res api.BudgetResult
	req := api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: *cpus, Memory: *memory}, Limits: classes, Reset: *reset}
	if set["jobs"] {
		req.Jobs = jobs
	}
	if err := c.Do(ctx, "machines.set_budget", map[string]string{"name": pos[0]}, nil, req, &res); err != nil {
		return a.fail(cf.c, err)
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(a.Stderr, "warning: %s\n", w)
	}
	m := res.Machine
	if m.BudgetOverride != nil && m.BudgetOverride.CPUs > 0 && !m.ServerBudget {
		fmt.Fprintf(a.Stderr, "note: %s's agent does not apply budgets set on the server (older than this feature, or not polled since its upgrade): "+
			"until it is upgraded this can only lower its CPU and memory budgets\n", m.Name)
	}
	if cf.c.json {
		a.printJSON(res)
		return 0
	}
	own := "unknown"
	if m.MachineBudget != nil {
		own = budgetText(*m.MachineBudget)
	}
	if m.BudgetOverride == nil {
		fmt.Fprintf(a.Stdout, "%s: %s, the machine's own.\n", m.Name, budgetText(m.Budget))
	} else {
		fmt.Fprintf(a.Stdout, "%s: %s set on the server until `pitlane machine budget %s --reset` (the machine's own: %s); in force: %s.\n",
			m.Name, budgetText(*m.BudgetOverride), m.Name, own, budgetText(m.Budget))
	}
	if len(m.ClassLimits) > 0 {
		fmt.Fprintf(a.Stdout, "%s: class limits on this machine: %s.\n", m.Name, limitsText(m.ClassLimits))
	}
	return 0
}

// limitsText is class limits as class=N, by class.
func limitsText(limits map[string]int) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(limits)) {
		out = append(out, fmt.Sprintf("%s=%d", k, limits[k]))
	}
	return strings.Join(out, " ")
}

func (a *App) machineState(ctx context.Context, verb string, args []string) int {
	cf := a.newFlags("machine "+verb, "NAME")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	path := map[string]string{"name": pos[0]}
	if verb == "remove" {
		if err := c.Do(ctx, "machines.remove", path, nil, nil, nil); err != nil {
			return a.fail(cf.c, err)
		}
		if cf.c.json {
			a.printJSON(map[string]any{"removed": pos[0]})
		} else {
			fmt.Fprintf(a.Stdout, "removed %s\n", pos[0])
		}
		return 0
	}
	var m api.Machine
	if err := c.Do(ctx, "machines."+verb, path, nil, nil, &m); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(m)
	} else {
		fmt.Fprintf(a.Stdout, "%s %s\n", m.Name, m.State)
	}
	return 0
}

// upgradeText is a machine's place in the rollout of the server's release, e.g. " -> v1.2.0
// (draining)"; "" when it is not upgrading.
func upgradeText(u *api.MachineUpgrade) string {
	if u == nil {
		return ""
	}
	if u.State == api.UpgradeFailed {
		return fmt.Sprintf(" -> %s (failed: %s)", u.Version, u.Error)
	}
	if u.State == api.UpgradeInstalling && time.Since(u.Since) > 2*time.Minute {
		return fmt.Sprintf(" -> %s (installed, not back since %s: check the agent's log; the rollout waits)", u.Version, u.Since.Local().Format("15:04"))
	}
	return fmt.Sprintf(" -> %s (%s)", u.Version, u.State)
}
