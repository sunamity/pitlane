package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

const cloudUsage = `Usage: pitlane cloud                          overflow workers, the last decision and boot times
       pitlane cloud config                   print the config (JSON; credentials show only as set)
       pitlane cloud config set FILE          replace it (JSON; - reads stdin; a provider without credential keeps its own)
       pitlane cloud credential PROVIDER      set the provider's API token, read from stdin
       pitlane cloud bake PROVIDER            bake the provider's worker image for this server's release now
       pitlane cloud warm build PROVIDER P    build project P's prepared disk from that image (its warm scope; one version kept)
       pitlane cloud warm delete PROVIDER P   delete every version of P's prepared disk there
       pitlane cloud starts [--limit N]       per worker, creation to its first job's command: boot, lease, setup, services
       pitlane cloud remove [--force] NAME    delete a cloud worker: an idle one now, a busy one once its jobs end (--force requeues them)
       pitlane cloud pause                    turn overflow off, the config kept (operate): workers end once their jobs do
       pitlane cloud resume                   turn overflow on again with the stored config (operate)`

func (a *App) cmdCloud(ctx context.Context, args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "config":
			if len(args) > 1 && args[1] == "set" {
				return a.cloudConfigSet(ctx, args[2:])
			}
			return a.cloudConfigShow(ctx, args[1:])
		case "credential":
			return a.cloudCredential(ctx, args[1:])
		case "bake":
			return a.cloudBake(ctx, args[1:])
		case "warm":
			return a.cloudWarm(ctx, args[1:])
		case "remove":
			return a.cloudRemove(ctx, args[1:])
		case "starts":
			return a.cloudStarts(ctx, args[1:])
		case "pause", "resume":
			return a.cloudSwitch(ctx, args[0], args[1:])
		case "-h", "--help", "help":
			fmt.Fprintln(a.Stdout, cloudUsage)
			return 0
		}
	}
	return a.cloudStatus(ctx, args)
}

func (a *App) cloudStatus(ctx context.Context, args []string) int {
	cf := a.newFlags("cloud", "   (overflow workers; cloud --help lists the subcommands)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var st api.CloudStatus
	if err := c.Do(ctx, "cloud.status", nil, nil, nil, &st); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(st)
		return 0
	}
	if !st.Enabled {
		fmt.Fprintln(a.Stdout, "cloud overflow is off (pitlane cloud config)")
	}
	if st.Decision != "" {
		fmt.Fprintf(a.Stdout, "decision: %s\n", st.Decision)
	}
	if st.BootS > 0 {
		fmt.Fprintf(a.Stdout, "median boot: %s\n", secs(st.BootS))
	}
	for _, p := range st.Providers {
		fmt.Fprintf(a.Stdout, "provider %s (%s): %d workers, image %s", p.Name, p.Kind, p.Workers, dash(p.Image))
		if p.Bake != "" {
			fmt.Fprintf(a.Stdout, ", bake: %s", p.Bake)
		}
		for _, d := range p.Warm {
			fmt.Fprintf(a.Stdout, "\n  prepared disk of %s:", d.Project)
			if len(d.Versions) == 0 {
				fmt.Fprint(a.Stdout, " none")
			}
			for _, v := range d.Versions {
				ready := "ready"
				if !v.Ready {
					ready = "not ready"
				}
				fmt.Fprintf(a.Stdout, " %s (%s, %s, commit %s)", v.Version, ready, mib(v.MiB), dash(v.Commit))
			}
			if d.Build != "" {
				fmt.Fprintf(a.Stdout, "; %s", d.Build)
			}
		}
		if p.BackoffUntil != nil {
			fmt.Fprintf(a.Stdout, ", backing off until %s", p.BackoffUntil.Local().Format(time.TimeOnly))
		}
		if p.LastError != "" {
			fmt.Fprintf(a.Stdout, ", last error: %s", p.LastError)
		}
		if len(p.Warm) > 0 && !p.WarmBoot {
			fmt.Fprint(a.Stdout, "\n  warm_boot off: new workers boot from the release image, not a prepared disk")
		}
		fmt.Fprintln(a.Stdout)
	}
	for _, n := range st.Notes {
		fmt.Fprintf(a.Stderr, "pitlane: note: %s\n", n)
	}
	if len(st.Actions) > 0 {
		fmt.Fprintln(a.Stdout, "deleted at the providers:")
		for _, ac := range st.Actions {
			fmt.Fprintf(a.Stdout, "  %s  %s\n", ac.At.Local().Format(time.DateTime), ac.Text)
		}
	}
	// Errors last and on their own lines, so a failed bake or tick is not lost in the provider line.
	for _, p := range st.Providers {
		if p.BakeError != "" {
			fmt.Fprintf(a.Stderr, "pitlane: error: provider %s: %s: %s\n", p.Name, p.Bake, p.BakeError)
		}
		for _, d := range p.Warm {
			if d.BuildError != "" {
				fmt.Fprintf(a.Stderr, "pitlane: error: provider %s: prepared disk of %s: %s: %s\n", p.Name, d.Project, d.Build, d.BuildError)
			}
			if d.ListError != "" {
				fmt.Fprintf(a.Stderr, "pitlane: error: provider %s: prepared disk of %s: listing: %s\n", p.Name, d.Project, d.ListError)
			}
		}
	}
	if st.LastError != "" {
		fmt.Fprintf(a.Stderr, "pitlane: error: the last cloud tick failed: %s\n", st.LastError)
	}
	if len(st.Workers) == 0 {
		return 0
	}
	fmt.Fprintln(a.Stdout)
	w := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tKIND\tPROVIDER\tSIZE\tIMAGE\tSTATE\tCREATED\tBOOT\tFIRST JOB\tREASON")
	for _, x := range st.Workers {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", x.Name, x.Kind(), x.Provider, x.Size, dash(x.BootImage()), x.State,
			x.CreatedAt.Local().Format(time.DateTime), optSecs(x.BootS), optSecs(x.FirstLeaseS), x.Reason)
	}
	w.Flush()
	for _, x := range st.Workers {
		if x.LastError != "" && x.State != api.WorkerGone {
			fmt.Fprintf(a.Stderr, "pitlane: error: %s %s is %s and still costs money; deleting it failed (the server retries): %s\n", x.Kind(), x.Name, x.State, x.LastError)
		}
		if x.HeldUntil != nil {
			fmt.Fprintf(a.Stdout, "%s keeps its slot until %s: the provider never confirmed its VM, which may still appear\n", x.Name, x.HeldUntil.Local().Format(time.DateTime))
		}
	}
	return 0
}

// mib is a prepared disk's stored size, "size unknown" while the provider has none.
func mib(n int64) string {
	if n <= 0 {
		return "size unknown"
	}
	return fmt.Sprintf("%d MiB", n)
}

func optSecs(s float64) string {
	if s <= 0 {
		return "-"
	}
	return secs(s)
}

func (a *App) cloudConfigShow(ctx context.Context, args []string) int {
	cf := a.newFlags("cloud config", "   (prints JSON)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var cfg api.CloudConfig
	if err := c.Do(ctx, "cloud.config_get", nil, nil, nil, &cfg); err != nil {
		return a.fail(cf.c, err)
	}
	a.printJSON(cfg)
	return 0
}

func (a *App) cloudConfigSet(ctx context.Context, args []string) int {
	cf := a.newFlags("cloud config set", "FILE   (JSON CloudConfig; - reads stdin)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	var cfg api.CloudConfig
	if err := a.readJSONArg(pos[0], &cfg); err != nil {
		return a.usageErr(cf, "%v", err)
	}
	return a.putCloudConfig(ctx, cf, cfg, "cloud config saved")
}

func (a *App) putCloudConfig(ctx context.Context, cf *cmdFlags, cfg api.CloudConfig, done string) int {
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var out api.CloudConfig
	if err := c.Do(ctx, "cloud.config_put", nil, nil, cfg, &out); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(out)
		return 0
	}
	fmt.Fprintln(a.Stdout, done)
	return 0
}

// cloudCredential reads the token from stdin, so it is in no argument list or shell history.
func (a *App) cloudCredential(ctx context.Context, args []string) int {
	cf := a.newFlags("cloud credential", "PROVIDER   (reads the API token from stdin; it is stored sealed and never shown again)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	line, err := bufio.NewReader(a.Stdin).ReadString('\n')
	tok := strings.TrimSpace(line)
	if err != nil && err != io.EOF || tok == "" {
		return a.usageErr(cf, "no token on stdin")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var cfg api.CloudConfig
	if err := c.Do(ctx, "cloud.config_get", nil, nil, nil, &cfg); err != nil {
		return a.fail(cf.c, err)
	}
	found := false
	for i := range cfg.Providers {
		if cfg.Providers[i].Name == pos[0] {
			cfg.Providers[i].Credential, found = tok, true
		}
	}
	if !found {
		return a.usageErr(cf, "no provider %q in the cloud config", pos[0])
	}
	return a.putCloudConfig(ctx, cf, cfg, "credential of "+pos[0]+" saved")
}

func (a *App) cloudBake(ctx context.Context, args []string) int {
	cf := a.newFlags("cloud bake", "PROVIDER   (bakes in the background; pitlane cloud shows progress)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var st api.CloudStatus
	if err := c.Do(ctx, "cloud.bake", nil, nil, api.CloudBakeRequest{Provider: pos[0]}, &st); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(st)
		return 0
	}
	fmt.Fprintf(a.Stdout, "baking the image of %s\n", pos[0])
	return 0
}

// cloudWarm is pitlane cloud warm build|delete PROVIDER PROJECT: a project's prepared disk.
func (a *App) cloudWarm(ctx context.Context, args []string) int {
	ops := map[string]struct{ op, usage, done string }{
		"build":  {"cloud.warm_build", "PROVIDER PROJECT   (builds in the background; pitlane cloud shows progress)", "building the prepared disk of %s on %s\n"},
		"delete": {"cloud.warm_delete", "PROVIDER PROJECT   (deletes every version of its prepared disk there)", "deleted the prepared disk of %s on %s\n"},
	}
	if len(args) == 0 || ops[args[0]].op == "" {
		fmt.Fprintln(a.Stderr, cloudUsage)
		return ExitUsage
	}
	o := ops[args[0]]
	cf := a.newFlags("cloud warm "+args[0], o.usage)
	pos, code, ok := a.parseExact(cf, args[1:], 2)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var st api.CloudStatus
	if err := c.Do(ctx, o.op, nil, nil, api.CloudWarmRequest{Provider: pos[0], Project: pos[1]}, &st); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(st)
		return 0
	}
	fmt.Fprintf(a.Stdout, o.done, pos[1], pos[0])
	return 0
}

// cloudSwitch is cloud pause and cloud resume.
func (a *App) cloudSwitch(ctx context.Context, verb string, args []string) int {
	cf := a.newFlags("cloud "+verb, "")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var st api.CloudStatus
	if err := c.Do(ctx, "cloud."+verb, nil, nil, nil, &st); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(st)
		return 0
	}
	if st.Enabled {
		fmt.Fprintln(a.Stdout, "cloud overflow is on")
	} else {
		fmt.Fprintln(a.Stdout, "cloud overflow is off: no worker starts, and the workers are deleted once their jobs end")
	}
	return 0
}

func (a *App) cloudRemove(ctx context.Context, args []string) int {
	cf := a.newFlags("cloud remove", "[--force] NAME   (deletes an idle worker's VM and forgets its machine; drains a busy one)")
	force := cf.Bool("force", false, "delete it even while it runs jobs (they are requeued)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var st api.CloudStatus
	if err := c.Do(ctx, "cloud.worker_remove", nil, nil, api.CloudRemoveRequest{Name: pos[0], Force: *force}, &st); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(st)
		return 0
	}
	for _, w := range st.Workers {
		if w.Name == pos[0] && w.Bake && w.State != api.WorkerDraining && w.State != api.WorkerGone {
			fmt.Fprintf(a.Stdout, "the bake on %s stops if it still runs, and its VM %s is deleted (pitlane cloud shows it)\n", w.Provider, pos[0])
			return 0
		}
		if w.Name == pos[0] && w.State == api.WorkerDraining {
			if w.LastError != "" {
				fmt.Fprintf(a.Stderr, "pitlane: error: %s is drained but not deleted yet (it still costs money; the server retries): %s\n", pos[0], w.LastError)
				return 1
			}
			fmt.Fprintf(a.Stdout, "%s drains: gone once its jobs end and the provider confirms the delete (--force stops its jobs now)\n", pos[0])
			return 0
		}
	}
	fmt.Fprintf(a.Stdout, "%s removed\n", pos[0])
	return 0
}
