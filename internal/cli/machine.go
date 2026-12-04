package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/agent"
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
)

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
	fmt.Fprintln(tw, "NAME\tSTATE\tONLINE\tBUDGET\tFREE\tLABELS\tJOBS\tPLATFORM\tSEEN")
	for _, m := range ms {
		online := "no"
		if m.Online {
			online = "yes"
			if m.Waiting {
				online = "idle"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%g cpu / %s\t%g cpu / %s\t%s\t%d\t%s\t%s\n", m.Name, m.State, online,
			m.Budget.CPUs, dash(m.Budget.Memory), m.FreeCPUs, api.FormatSize(m.FreeMem), dash(strings.Join(m.Labels, ",")),
			len(m.Jobs), dash(m.Platform), ago(m.LastSeen))
	}
	tw.Flush()
	return 0
}

func (a *App) cmdMachine(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(a.Stderr, "Usage: pitlane machine invite | join | leave | drain NAME | pause NAME | resume NAME | remove NAME")
		return ExitUsage
	}
	switch args[0] {
	case "invite":
		return a.machineInvite(ctx, args[1:])
	case "join":
		return a.machineJoin(ctx, args[1:])
	case "leave":
		return a.machineLeave(ctx, args[1:])
	case "drain", "pause", "resume", "remove":
		return a.machineState(ctx, args[0], args[1:])
	case "-h", "--help", "help":
		fmt.Fprintln(a.Stdout, "Usage: pitlane machine invite | join | leave | drain NAME | pause NAME | resume NAME | remove NAME")
		return 0
	}
	fmt.Fprintf(a.Stderr, "pitlane: unknown machine command %q\n", args[0])
	return ExitUsage
}

func (a *App) machineInvite(ctx context.Context, args []string) int {
	cf := a.newFlags("machine invite", "[--ttl 24h] [--label l]... [--cpus N] [--memory 8GiB] [--share-link URL]")
	cpus := cf.Float64("cpus", 0, "the machine's CPU budget, put into the install command (default: all)")
	memory := cf.String("memory", "", "the machine's memory budget, put into the install command (default: half)")
	ttl := cf.String("ttl", "", "how long the code is valid (default 24h)")
	var labels multi
	labels.split = true
	cf.Var(&labels, "label", "suggested label for the machine (repeatable)")
	share := cf.String("share-link", "", "Tailscale share link to the server machine, for a person in their own tailnet (goes into the gh install command)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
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
	if cf.c.json {
		a.printJSON(map[string]any{"invite": inv, "command": inv.JoinCommand, "install_command": inv.InstallCommand})
		return 0
	}
	w := a.Stdout
	fmt.Fprintf(w, "One-time join code, valid until %s.\n\n", inv.ExpiresAt.Format("2006-01-02 15:04 MST"))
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
	cf := a.newFlags("machine join", "--server URL [--code CODE | --code -] [--name N] [--cpus C] [--memory 8GiB] [--label l]... [--docker-host unix:///path] [--helper-image REF] [--no-service] [--skip-if-joined]")
	code := cf.String("code", "", "join code from `pitlane machine invite`; - reads it from stdin. Better kept off the command line: the PITLANE_JOIN_CODE environment variable")
	name := cf.String("name", "", "machine name (default: host name)")
	cpus := cf.Float64("cpus", 0, "CPUs jobs may use (default: all)")
	memory := cf.String("memory", "", "memory jobs may use (default: half the RAM)")
	var labels multi
	labels.split = true
	cf.Var(&labels, "label", "machine label (repeatable)")
	noService := cf.Bool("no-service", false, "do not install auto-start; run `pitlane agent` yourself")
	dockerHost := cf.String("docker-host", "", "container runtime socket for the agent (default: discovered; e.g. a Podman socket)")
	helperRef := cf.String("helper-image", "", "helper and base image for the agent (default "+agent.DefaultHelperImage()+", loaded from the server)")
	skipJoined := cf.Bool("skip-if-joined", false, "if the server still accepts this machine's agent token, keep that join (the code is not used) and apply the given options")
	if _, c, ok := a.parseExact(cf, args, 0); !ok {
		return c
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
	if cf.c.server == "" || *code == "" {
		return a.usageErr(cf, "--server and a join code are required: PITLANE_JOIN_CODE=<code>, --code - (stdin) or --code <code>")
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
			m, err := machineSelf(ctx, server, old.Token)
			switch {
			case err == nil:
				// Still joined: keep the token and install id, take the server URL as given, and
				// apply the options that were passed.
				old.Server = server
				updated := []string{}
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
				result := map[string]any{"already_joined": true, "machine": m, "config": path, "updated": updated}
				if !a.startAgent(ctx, cf.c, old, *noService, result) {
					return ExitUsage
				}
				if cf.c.json {
					a.printJSON(result)
					return 0
				}
				fmt.Fprintf(a.Stdout, "Already joined %s as %q (agent config %s); the join code was not used.\n", server, m.Name, path)
				if len(updated) > 0 {
					fmt.Fprintf(a.Stdout, "Updated in the agent config: %s.\n", strings.Join(updated, ", "))
				}
				return 0
			case api.IsCode(err, api.CodeUnauthorized) || api.IsCode(err, api.CodeForbidden) || api.IsCode(err, api.CodeNotFound):
				// The server no longer knows this token (machine removed, another server), or the
				// token is valid but its machine record is gone (not_found): join with the code.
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
	cl := client.New(client.Config{Server: server})
	cl.UserAgent = "pitlane-cli/" + Version
	budget := api.Budget{CPUs: *cpus, Memory: *memory}
	res, err := cl.Join(ctx, api.JoinRequest{Code: *code, Name: *name, Budget: budget, Labels: labels.vals,
		Platform: a.GOOS + "/" + runtime.GOARCH, Version: Version})
	if err != nil {
		return a.fail(cf.c, err)
	}
	cfg := &agent.Config{Server: cl.Server, Token: res.Token, Name: res.Machine.Name, Budget: budget, Labels: res.Machine.Labels, DockerHost: *dockerHost, HelperImage: *helperRef}
	if cfg.Name == "" {
		cfg.Name = *name
	}
	if len(cfg.Labels) == 0 {
		cfg.Labels = labels.vals
	}
	// Keep the install id of an earlier join on this machine: the agent only cleans up what
	// carries its install id, so a new one would orphan the earlier install's leftovers.
	cfg.InstallID = agent.NewInstallID()
	if old, err := agent.LoadConfig(path); err == nil && old.InstallID != "" {
		cfg.InstallID = old.InstallID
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
	fmt.Fprintf(a.Stdout, "Joined as %q (%g cpus, %s). Agent config: %s\n", cfg.Name, budget.CPUs, budget.Memory, path)
	if *noService {
		fmt.Fprintln(a.Stdout, "Start the agent with: pitlane agent")
	}
	return 0
}

// machineSelf asks the server at server which machine the agent token belongs to (machine.self,
// which changes nothing). A rejected token fails with unauthorized or forbidden; a token whose
// machine record is gone fails with not_found.
func machineSelf(ctx context.Context, server, token string) (api.Machine, error) {
	c := client.New(client.Config{Server: server, Token: token})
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
	how, err := a.EnsureImage(pctx, cfg.DockerHost, cfg.Server, ref)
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
