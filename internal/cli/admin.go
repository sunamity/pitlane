package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/agent"
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/jsonschema"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/internal/tlspin"
	"gopkg.in/yaml.v3"
)

// ---- projects ----

func (a *App) cmdProjects(ctx context.Context, args []string) int {
	cf := a.newFlags("projects", "")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var ps []api.Project
	if err := c.Do(ctx, "projects.list", nil, nil, nil, &ps); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(ps)
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "NAME\tVERSION\tIMAGE\tSCOPES\tAPPLIED")
	for _, p := range ps {
		scopes := make([]string, 0, len(p.Spec.Scopes))
		for s := range p.Spec.Scopes {
			scopes = append(scopes, s)
		}
		sort.Strings(scopes)
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s ago by %s\n", p.Name, p.Version, p.Spec.Image, strings.Join(scopes, ","), ago(p.AppliedAt), dash(p.AppliedBy))
	}
	tw.Flush()
	return 0
}

func (a *App) cmdProject(ctx context.Context, args []string) int {
	usage := "Usage: pitlane project get P | apply FILE [--dry-run] | history P | rollback P --version N"
	if len(args) == 0 {
		fmt.Fprintln(a.Stderr, usage)
		return ExitUsage
	}
	switch args[0] {
	case "get":
		return a.projectGet(ctx, args[1:])
	case "apply":
		return a.projectApply(ctx, args[1:])
	case "history":
		return a.projectHistory(ctx, args[1:])
	case "rollback":
		return a.projectRollback(ctx, args[1:])
	case "-h", "--help", "help":
		fmt.Fprintln(a.Stdout, usage)
		return 0
	}
	fmt.Fprintf(a.Stderr, "pitlane: unknown project command %q\n%s\n", args[0], usage)
	return ExitUsage
}

func (a *App) projectGet(ctx context.Context, args []string) int {
	cf := a.newFlags("project get", "P   (prints the spec as YAML; --json prints the versioned project)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var p api.Project
	if err := c.Do(ctx, "projects.get", map[string]string{"project": pos[0]}, nil, nil, &p); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(p)
		return 0
	}
	fmt.Fprintf(a.Stdout, "# %s version %d, applied %s by %s\n", p.Name, p.Version, p.AppliedAt.Format(time.RFC3339), dash(p.AppliedBy))
	b, _ := yaml.Marshal(p.Spec)
	a.Stdout.Write(b)
	return 0
}

// readSpec reads a ProjectSpec from a YAML or JSON file ("-" = stdin).
func (a *App) readSpec(path string) (api.ProjectSpec, error) {
	var spec api.ProjectSpec
	var b []byte
	var err error
	if path == "-" {
		b, err = io.ReadAll(a.Stdin)
	} else {
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return spec, err
	}
	spec, limits, err := store.ParseSpec(b)
	if len(limits) > 0 {
		keys := make([]string, 0, len(limits))
		for k, v := range limits {
			keys = append(keys, "--limit "+k+"="+v)
		}
		sort.Strings(keys)
		fmt.Fprintf(a.Stderr, "pitlane: note: `limits` is a server setting and is not applied with the project; use: pitlane settings set %s\n", strings.Join(keys, " "))
	}
	if err != nil {
		return spec, fmt.Errorf("%s: %s", path, api.AsError(err).Message)
	}
	if spec.Project == "" {
		return spec, fmt.Errorf("%s: `project:` is required", path)
	}
	return spec, nil
}

func (a *App) projectApply(ctx context.Context, args []string) int {
	cf := a.newFlags("project apply", "FILE [--dry-run]   (YAML or JSON ProjectSpec; - reads stdin)")
	dry := cf.Bool("dry-run", false, "show the diff only")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	spec, err := a.readSpec(pos[0])
	if err != nil {
		return a.usageErr(cf, "%v", err)
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var res api.ApplyResult
	if err := c.Do(ctx, "projects.apply", map[string]string{"project": spec.Project}, nil, api.ApplyRequest{Spec: spec, DryRun: *dry}, &res); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(res)
		return 0
	}
	if res.Diff != "" {
		fmt.Fprint(a.Stdout, res.Diff)
		if !strings.HasSuffix(res.Diff, "\n") {
			fmt.Fprintln(a.Stdout)
		}
	}
	switch {
	case !res.Changed:
		fmt.Fprintf(a.Stdout, "%s: no changes (version %d)\n", spec.Project, res.Project.Version)
	case res.DryRun:
		fmt.Fprintf(a.Stdout, "%s: dry run, would be version %d; queued jobs keep their frozen spec\n", spec.Project, res.Project.Version)
	default:
		fmt.Fprintf(a.Stdout, "%s: applied version %d\n", spec.Project, res.Project.Version)
	}
	return 0
}

func (a *App) projectHistory(ctx context.Context, args []string) int {
	cf := a.newFlags("project history", "P")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var ps []api.Project
	if err := c.Do(ctx, "projects.history", map[string]string{"project": pos[0]}, nil, nil, &ps); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(ps)
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "VERSION\tAPPLIED\tBY\tIMAGE")
	for _, p := range ps {
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", p.Version, p.AppliedAt.Format(time.RFC3339), dash(p.AppliedBy), p.Spec.Image)
	}
	tw.Flush()
	return 0
}

func (a *App) projectRollback(ctx context.Context, args []string) int {
	cf := a.newFlags("project rollback", "P --version N")
	ver := cf.Int("version", 0, "version to restore (required)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	if *ver <= 0 {
		return a.usageErr(cf, "--version is required")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var res api.ApplyResult
	if err := c.Do(ctx, "projects.rollback", map[string]string{"project": pos[0]}, nil, api.RollbackRequest{Version: *ver}, &res); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(res)
		return 0
	}
	fmt.Fprintf(a.Stdout, "%s: restored version %d as version %d\n", pos[0], *ver, res.Project.Version)
	return 0
}

// ---- settings ----

func (a *App) cmdSettings(ctx context.Context, args []string) int {
	set := false
	if len(args) > 0 && (args[0] == "get" || args[0] == "set") {
		set = args[0] == "set"
		args = args[1:]
	}
	cf := a.newFlags("settings", "[get] | set [--limit class=N]... [--lease-ttl D] [--max-attempts N] [--log-max SIZE] [--retention D] [--reserve-after D] [scheduling flags]   (--limit class= removes a limit)")
	limits := kv{}
	cf.Var(limits, "limit", "class limit class=N: at most N running jobs of that class on each machine, 0 holds the class (repeatable)")
	leaseTTL := cf.String("lease-ttl", "", "lease TTL, e.g. 30s")
	maxAttempts := cf.Int("max-attempts", 0, "attempts before a job is lost")
	logMax := cf.String("log-max", "", "per-job log cap, e.g. 32MiB")
	retention := cf.String("retention", "", "keep finished jobs and unused mirror commits this long, e.g. 30d (0 = forever)")
	reserveAfter := cf.String("reserve-after", "", "without durations, reserve a machine for a job queued this long, e.g. 10m (0 = never)")
	starveAfter := cf.String("starve-after", "", "serve a job queued this long in order, ahead of fair share and packing (0 = never)")
	profileWindow := cf.Int("profile-window", 0, "learn costs from this many recent successful runs (-1 = declared costs only)")
	headroom := cf.Float64("memory-headroom", 0, "multiply the p90 of measured peak memory by this (>= 1)")
	limitFactor := cf.String("memory-limit-factor", "", "hard memory limit of a job scheduled below its declared memory: its scheduling cost times this (0 = the declared limit)")
	overcommit := cf.Float64("cpu-overcommit", 0, "schedule CPU up to this multiple of a budget (1 = none)")
	packWindow := cf.Int("pack-window", 0, "choose by fit among this many fitting jobs (1 = first fit)")
	holdMax := cf.String("hold-max", "", "hold a job back for a better machine at most this long (0 = never)")
	fairHalflife := cf.String("fair-halflife", "", "half-life of requester usage for fair share (0 = off)")
	preemptAfter := cf.String("preempt-after", "", "preempt for a higher-priority job waiting this long (0 = never)")
	backfill := cf.String("backfill", "", "duration-aware backfill: on or off")
	buildTimeout := cf.String("build-timeout", "", "bound on one image build, e.g. 30m (not part of the job's timeout)")
	imageMax := cf.String("image-max", "", "largest image a machine may upload, e.g. 8GiB")
	imageRetention := cf.String("image-retention", "", "keep images used within this long, e.g. 14d (0 = keep every image)")
	imageKeep := cf.Int("image-keep", 0, "keep each project's newest N image keys per platform whatever their age")
	imagesTotalMax := cf.String("images-total-max", "", "cap on all stored images together, e.g. 50GiB (0 = no cap)")
	cacheSyncMax := cf.String("cache-sync-max", "", "cap on all synced cache entries together, e.g. 20GiB (0 = no cap)")
	cacheEntryMax := cf.String("cache-entry-max", "", "largest synced cache entry a machine may upload, e.g. 1GiB")
	buildLabels := cf.String("build-labels", "", "only machines with all these labels build images, comma-separated (none = any machine)")
	joinRequests := cf.String("join-requests", "", "let machines without a join code ask to join, for an admin to approve: on or off")
	respectHost := cf.String("respect-host-memory", "", "keep a job off a machine whose host, its other work counted, lacks the job's memory: on or off")
	quietExtra := cf.String("quiet-extra", "", "let machines run one more job of a class past its limit while their host is quiet, e.g. 'class=full machines=hukot max=2 load1_below=8 host_free_after=10GiB' (off = never)")
	attachmentMax := cf.String("attachment-max", "", "largest approval attachment (screenshot, video), e.g. 25MiB")
	attachmentsProjectMax := cf.String("attachments-project-max", "", "cap on one project's attachments, e.g. 2GiB (0 = no cap)")
	attachmentsTotalMax := cf.String("attachments-total-max", "", "cap on all attachments together, e.g. 10GiB (0 = no cap)")
	approvalRetention := cf.String("approval-retention", "", "delete approvals decided (or whose PR closed) this long ago, e.g. 14d (0 = keep)")
	agentUpgrades := cf.String("agent-upgrades", "", "upgrade machines to the server's release one by one, each after its running jobs: on or off")
	upgradeParallel := cf.Int("upgrade-parallel", 0, "machines that may upgrade at once (at least 1)")
	outputsRetention := cf.String("outputs-retention", "", "delete finished jobs' outputs after this, before the jobs themselves, e.g. 7d (0 = with the job)")
	cacheTTL := cf.String("cache-ttl", "", "how long a passed job answers later jobs with the same inputs, e.g. 7d (0 = no cache hits)")
	minFreeDisk := cf.String("min-free-disk", "", "free disk a machine keeps for jobs; below it, it takes no new jobs, e.g. 15GiB (0 = off)")
	infraRetries := cf.Int("infra-retries", -1, "run a job that hit an infrastructure error again on another machine up to N times (0 = off)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	schedFlags := *profileWindow != 0 || *headroom != 0 || *limitFactor != "" || *overcommit != 0 || *packWindow != 0 || *holdMax != "" ||
		*starveAfter != "" || *fairHalflife != "" || *preemptAfter != "" || *backfill != "" || *respectHost != "" || *quietExtra != "" ||
		*buildTimeout != "" || *imageMax != "" || *imageRetention != "" || *imageKeep != 0 || *imagesTotalMax != "" || *cacheSyncMax != "" || *cacheEntryMax != "" || *buildLabels != "" ||
		*attachmentMax != "" || *attachmentsProjectMax != "" || *attachmentsTotalMax != "" || *approvalRetention != "" || *outputsRetention != "" || *cacheTTL != "" || *minFreeDisk != "" || *infraRetries >= 0
	if !set && (schedFlags || len(limits) > 0 || *leaseTTL != "" || *maxAttempts != 0 || *logMax != "" || *retention != "" || *reserveAfter != "" || *joinRequests != "") {
		return a.usageErr(cf, "use `pitlane settings set` to change settings")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	s, err := c.Settings(ctx)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if set {
		if s.Limits == nil {
			s.Limits = map[string]int{}
		}
		for k, v := range limits {
			if v == "" {
				delete(s.Limits, k)
				continue
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return a.usageErr(cf, "--limit %s=%s: want a number >= 0", k, v)
			}
			s.Limits[k] = n
		}
		if *leaseTTL != "" {
			if _, err := time.ParseDuration(*leaseTTL); err != nil {
				return a.usageErr(cf, "--lease-ttl: %v", err)
			}
			s.LeaseTTL = *leaseTTL
		}
		if *maxAttempts > 0 {
			s.MaxAttempts = *maxAttempts
		}
		for _, f := range []struct{ val, dst *string }{{logMax, &s.LogMax}, {retention, &s.Retention}, {reserveAfter, &s.ReserveAfter},
			{starveAfter, &s.StarveAfter}, {holdMax, &s.HoldMax}, {fairHalflife, &s.FairHalflife}, {preemptAfter, &s.PreemptAfter}, {backfill, &s.Backfill},
			{buildTimeout, &s.BuildTimeout}, {imageMax, &s.ImageMax}, {imageRetention, &s.ImageRetention}, {joinRequests, &s.JoinRequests},
			{imagesTotalMax, &s.ImagesTotalMax}, {cacheSyncMax, &s.CacheSyncMax}, {cacheEntryMax, &s.CacheEntryMax}, {respectHost, &s.RespectHostMemory}, {attachmentMax, &s.AttachmentMax}, {attachmentsProjectMax, &s.AttachmentsProjectMax},
			{attachmentsTotalMax, &s.AttachmentsTotalMax}, {approvalRetention, &s.ApprovalRetention}, {cacheTTL, &s.CacheTTL}, {outputsRetention, &s.OutputsRetention}, {agentUpgrades, &s.AgentUpgrades}, {minFreeDisk, &s.MinFreeDisk}} {
			if *f.val != "" {
				*f.dst = *f.val // the server validates
			}
		}
		if *profileWindow != 0 {
			s.ProfileWindow = *profileWindow
		}
		if *upgradeParallel != 0 {
			s.UpgradeParallel = *upgradeParallel
		}
		if *packWindow != 0 {
			s.PackWindow = *packWindow
		}
		if *imageKeep != 0 {
			s.ImageKeep = *imageKeep
		}
		switch *quietExtra {
		case "":
		case "off":
			s.QuietExtra = nil
		default:
			q, err := api.ParseQuietExtra(*quietExtra)
			if err != nil {
				return a.usageErr(cf, "--quiet-extra: %v", err)
			}
			s.QuietExtra = &q // the server validates
		}
		switch *buildLabels {
		case "":
		case "none":
			s.BuildLabels = nil
		default:
			s.BuildLabels = strings.Split(*buildLabels, ",")
		}
		if *headroom != 0 {
			s.MemoryHeadroom = *headroom
		}
		if *limitFactor != "" {
			f, err := strconv.ParseFloat(*limitFactor, 64)
			if err != nil {
				return a.usageErr(cf, "--memory-limit-factor %s: want a number (0 = the declared limit)", *limitFactor)
			}
			s.MemoryLimitFactor = &f // the server validates
		}
		if *overcommit != 0 {
			s.CPUOvercommit = *overcommit
		}
		if *infraRetries >= 0 {
			s.InfraRetries = infraRetries // the server validates
		}
		if err := c.Do(ctx, "settings.put", nil, nil, s, &s); err != nil {
			return a.fail(cf.c, err)
		}
	}
	if cf.c.json {
		a.printJSON(s)
		return 0
	}
	keys := make([]string, 0, len(s.Limits))
	for k := range s.Limits {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var ls []string
	for _, k := range keys {
		ls = append(ls, fmt.Sprintf("%s=%d", k, s.Limits[k]))
	}
	fmt.Fprintf(a.Stdout, "limits:        %s\nlease_ttl:     %s\nmax_attempts:  %d\nlog_max:       %s\nretention:     %s\nreserve_after: %s\n",
		dash(strings.Join(ls, " ")), dash(s.LeaseTTL), s.MaxAttempts, dash(s.LogMax), dash(s.Retention), dash(s.ReserveAfter))
	limit := "-"
	if f := s.MemoryLimitFactor; f != nil {
		limit = strconv.FormatFloat(*f, 'g', -1, 64)
	}
	fmt.Fprintf(a.Stdout, "starve_after:  %s\nprofile_window: %d\nmemory_headroom: %g\nmemory_limit_factor: %s\ncpu_overcommit: %g\npack_window:   %d\nhold_max:      %s\nfair_halflife: %s\npreempt_after: %s\nbackfill:      %s\nrespect_host_memory: %s\njoin_requests: %s\nagent_upgrades: %s\nupgrade_parallel: %d\nmin_free_disk: %s\n",
		dash(s.StarveAfter), s.ProfileWindow, s.MemoryHeadroom, limit, s.CPUOvercommit, s.PackWindow, dash(s.HoldMax), dash(s.FairHalflife), dash(s.PreemptAfter), dash(s.Backfill), dash(s.RespectHostMemory), dash(s.JoinRequests), dash(s.AgentUpgrades), s.UpgradeParallel, dash(s.MinFreeDisk))
	retries := "-"
	if n := s.InfraRetries; n != nil {
		retries = strconv.Itoa(*n)
	}
	quiet := "off"
	if q := s.QuietExtra; q != nil {
		quiet = q.String()
	}
	fmt.Fprintf(a.Stdout, "infra_retries: %s\nquiet_extra:   %s\n", retries, quiet)
	fmt.Fprintf(a.Stdout, "build_timeout: %s\nimage_max:     %s\nimage_retention: %s\nimage_keep:    %d\nimages_total_max: %s\nbuild_labels:  %s\n",
		dash(s.BuildTimeout), dash(s.ImageMax), dash(s.ImageRetention), s.ImageKeep, dash(s.ImagesTotalMax), dash(strings.Join(s.BuildLabels, ",")))
	fmt.Fprintf(a.Stdout, "cache_sync_max: %s\ncache_entry_max: %s\ncache_ttl:     %s\noutputs_retention: %s\n", dash(s.CacheSyncMax), dash(s.CacheEntryMax), dash(s.CacheTTL), dash(s.OutputsRetention))
	fmt.Fprintf(a.Stdout, "attachment_max: %s\nattachments_project_max: %s\nattachments_total_max: %s\napproval_retention: %s\n",
		dash(s.AttachmentMax), dash(s.AttachmentsProjectMax), dash(s.AttachmentsTotalMax), dash(s.ApprovalRetention))
	return 0
}

// ---- tokens ----

func (a *App) cmdTokens(ctx context.Context, args []string) int {
	cf := a.newFlags("tokens", "")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var ts []api.Token
	if err := c.Do(ctx, "tokens.list", nil, nil, nil, &ts); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(ts)
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "NAME\tSCOPES\tCREATED")
	for _, t := range ts {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", t.Name, strings.Join(t.Scopes, ","), t.CreatedAt.Format(time.RFC3339))
	}
	tw.Flush()
	return 0
}

func (a *App) cmdToken(ctx context.Context, args []string) int {
	usage := "Usage: pitlane token create NAME --scope read|submit|operate|admin | token revoke NAME"
	if len(args) == 0 {
		fmt.Fprintln(a.Stderr, usage)
		return ExitUsage
	}
	switch args[0] {
	case "create":
		cf := a.newFlags("token create", "NAME --scope s[,s]")
		var scopes multi
		scopes.split = true
		cf.Var(&scopes, "scope", "read, submit, operate or admin (repeatable)")
		pos, code, ok := a.parseExact(cf, args[1:], 1)
		if !ok {
			return code
		}
		if len(scopes.vals) == 0 {
			return a.usageErr(cf, "--scope is required")
		}
		c, err := a.client(cf.c)
		if err != nil {
			return a.fail(cf.c, err)
		}
		var t api.Token
		if err := c.Do(ctx, "tokens.create", nil, nil, api.TokenRequest{Name: pos[0], Scopes: scopes.vals}, &t); err != nil {
			return a.fail(cf.c, err)
		}
		if cf.c.json {
			a.printJSON(t)
			return 0
		}
		fmt.Fprintf(a.Stdout, "%s\n", t.Secret)
		fmt.Fprintf(a.Stderr, "pitlane: token %q (%s) created; the secret above is shown only once\n", t.Name, strings.Join(t.Scopes, ","))
		return 0
	case "revoke":
		cf := a.newFlags("token revoke", "NAME")
		pos, code, ok := a.parseExact(cf, args[1:], 1)
		if !ok {
			return code
		}
		c, err := a.client(cf.c)
		if err != nil {
			return a.fail(cf.c, err)
		}
		if err := c.Do(ctx, "tokens.revoke", map[string]string{"name": pos[0]}, nil, nil, nil); err != nil {
			return a.fail(cf.c, err)
		}
		if cf.c.json {
			a.printJSON(map[string]any{"revoked": pos[0]})
		} else {
			fmt.Fprintf(a.Stdout, "revoked %s\n", pos[0])
		}
		return 0
	case "-h", "--help", "help":
		fmt.Fprintln(a.Stdout, usage)
		return 0
	}
	fmt.Fprintf(a.Stderr, "pitlane: unknown token command %q\n%s\n", args[0], usage)
	return ExitUsage
}

// ---- events and usage ----

func (a *App) printEvent(asJSON bool, ev api.Event) {
	if asJSON {
		b, _ := json.Marshal(ev)
		fmt.Fprintf(a.Stdout, "%s\n", b)
		return
	}
	var subj []string
	for _, s := range []string{ev.JobID, ev.Machine, ev.Project} {
		if s != "" {
			subj = append(subj, s)
		}
	}
	data := ""
	if len(ev.Data) > 0 {
		b, _ := json.Marshal(ev.Data)
		data = " " + string(b)
	}
	actor := ""
	if ev.Actor != "" {
		actor = " by " + ev.Actor
	}
	fmt.Fprintf(a.Stdout, "%d %s %s %s%s%s\n", ev.Seq, ev.At.Format(time.RFC3339), ev.Type, dash(strings.Join(subj, " ")), actor, data)
}

func (a *App) cmdEvents(ctx context.Context, args []string) int {
	cf := a.newFlags("events", "[--since N] [-f] [--type t]...   (--json prints one event per line)")
	since := cf.Int64("since", 0, "start after this sequence number")
	follow := cf.Bool("f", false, "follow the live stream")
	var types multi
	types.split = true
	cf.Var(&types, "type", "event type (repeatable)")
	limit := cf.Int("limit", 0, "max events (without -f)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if *follow {
		for {
			err := c.Events(ctx, *since, types.vals, func(ev api.Event) error {
				a.printEvent(cf.c.json, ev)
				*since = ev.Seq
				return nil
			})
			if ctx.Err() != nil {
				return 0
			}
			if err != nil && api.AsError(err).Code != api.CodeInternal {
				return a.fail(cf.c, err)
			}
			select { // the stream ended or the server went away: reconnect from the last event
			case <-time.After(a.RetryDelay):
			case <-ctx.Done():
				return 0
			}
		}
	}
	q := url.Values{}
	if *since > 0 {
		q.Set("since", strconv.FormatInt(*since, 10))
	}
	if len(types.vals) > 0 {
		q.Set("types", strings.Join(types.vals, ","))
	}
	if *limit > 0 {
		q.Set("limit", strconv.Itoa(*limit))
	}
	var evs []api.Event
	if err := c.Do(ctx, "events.list", nil, q, nil, &evs); err != nil {
		return a.fail(cf.c, err)
	}
	for _, ev := range evs {
		a.printEvent(cf.c.json, ev)
	}
	return 0
}

func (a *App) cmdUsage(ctx context.Context, args []string) int {
	cf := a.newFlags("usage", "[--from RFC3339]")
	from := cf.String("from", "", "start time (default 30 days ago)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	q := url.Values{}
	if *from != "" {
		q.Set("from", *from)
	}
	var u api.Usage
	if err := c.Do(ctx, "usage.report", nil, q, nil, &u); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(u)
		return 0
	}
	fmt.Fprintf(a.Stdout, "%s .. %s\njobs:          %d\njob hours:     %.1f\ncpu hours:     %.1f\nGiB hours:     %.1f\nlog bytes:     %d\nmachines:      %d\n",
		u.Since.Format(time.RFC3339), u.Until.Format(time.RFC3339), u.Jobs, u.JobSeconds/3600, u.CPUSeconds/3600, u.GiBSeconds/3600, u.LogBytes, u.Machines)
	return 0
}

// ---- login, schema ----

func (a *App) cmdLogin(ctx context.Context, args []string) int {
	cf := a.newFlags("login", "--server URL --token T [--pin sha256//…]   (writes ~/.config/pitlane/config.yaml, then checks the server)")
	cf.pinFlag()
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	if cf.c.server == "" || cf.c.token == "" {
		return a.usageErr(cf, "--server and --token are required")
	}
	pin, err := a.pin(cf)
	if err != nil {
		return a.usageErr(cf, "%v", err)
	}
	server := client.NormalizeServer(cf.c.server)
	if pin == "" && strings.HasPrefix(server, "https://") {
		pin = client.AgentPin(a.Env.AgentConfigPath(), server)
	}
	path := a.Env.ConfigPath()
	fc := client.FileConfig{Server: server, Token: cf.c.token, ServerPin: pin}
	if err := client.SaveFile(path, fc); err != nil {
		return a.fail(cf.c, err)
	}
	c := client.New(client.Config{Server: fc.Server, Token: fc.Token, Pin: pin})
	d, err := c.Doctor(ctx)
	if err != nil {
		e := api.AsError(err)
		if e.Next == "" {
			e.Next = "pitlane doctor"
		}
		fmt.Fprintf(a.Stderr, "pitlane: saved %s, but the server check failed\n", path)
		return a.fail(cf.c, e)
	}
	if cf.c.json {
		a.printJSON(map[string]any{"config": path, "server": fc.Server, "doctor": d})
		return 0
	}
	fmt.Fprintf(a.Stdout, "Saved %s; %s answers.\n", path, fc.Server)
	for _, ch := range d.Checks {
		if !ch.OK {
			fmt.Fprintf(a.Stdout, "warning: server check %s failed: %s (next: %s)\n", ch.Name, ch.Detail, dash(ch.Next))
		}
	}
	return 0
}

func (a *App) cmdSchema(ctx context.Context, args []string) int {
	cf := a.newFlags("schema", "   (always JSON; no server needed)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	doc := jsonschema.Document(Version)
	doc["exit_codes"] = map[string]string{
		"0-255": "the job ran: its exit code", "2": "usage, server or client error; job state error",
		"3": "not taken (declined or withdrawn)", "4": "lost", "130": "cancelled or interrupted",
	}
	doc["result_file"] = []string{"exit <n>", "declined <reason>", "lost", "cancelled", "error <reason>"}
	a.printJSON(doc)
	return 0
}

// ---- doctor ----

func (a *App) cmdDoctor(ctx context.Context, args []string) int {
	cf := a.newFlags("doctor", "   (local checks, then the server's own checks)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	var checks []api.Check
	add := func(ch api.Check) { checks = append(checks, ch) }
	add(api.Check{Name: "version", OK: true, Detail: fmt.Sprintf("pitlane %s %s/%s", Version, runtime.GOOS, runtime.GOARCH)})

	acfg, agentErr := agent.LoadConfig(a.Env.AgentConfigPath())
	cfg, err := a.Env.ResolvePinned(cf.c.server, cf.c.token, cf.c.pin)
	switch {
	case errors.Is(err, client.ErrNoServer) && agentErr == nil:
		// A machine with only the agent: its token cannot read the server's doctor, so check
		// that the agent's server answers and still accepts the agent's token.
		if err := probeHealth(ctx, client.New(client.Config{Server: acfg.Server, Pin: acfg.ServerPin})); err != nil {
			add(api.Check{Name: "server", Detail: acfg.Server + ": " + api.AsError(err).Message, Next: serverNext(acfg.Server, err)})
			break
		}
		add(api.Check{Name: "server", OK: true, Detail: acfg.Server + " is reachable (the server's own checks need `pitlane login`)"})
		if m, err := machineSelf(ctx, acfg.Server, acfg.Token, acfg.ServerPin); err != nil {
			e := api.AsError(err)
			next := e.Next
			if e.Code == api.CodeUnauthorized || e.Code == api.CodeForbidden {
				next = "re-run the installer with a new invite code"
			}
			add(api.Check{Name: "machine token", Detail: "the server does not accept the agent's token: " + e.Message, Next: next})
		} else {
			add(api.Check{Name: "machine token", OK: true, Detail: fmt.Sprintf("accepted; the server knows this machine as %q", m.Name)})
			if b := m.BudgetOverride; b != nil {
				add(api.Check{Name: "budget", OK: true, Detail: fmt.Sprintf("set on the server: %s (this machine's own: %s), until an admin runs `pitlane machine budget %s --reset`",
					budgetText(*b), budgetText(acfg.Budget), m.Name)})
			}
		}
	case err != nil:
		add(api.Check{Name: "config", Detail: err.Error(), Next: "pitlane login --server URL --token T"})
	default:
		add(api.Check{Name: "config", OK: true, Detail: fmt.Sprintf("server %s (from %s), token from %s", cfg.Server, cfg.ServerSource, dash(cfg.TokenSource))})
		c := client.New(cfg)
		if err := probeHealth(ctx, c); err != nil {
			add(api.Check{Name: "server", Detail: api.AsError(err).Message, Next: serverNext(cfg.Server, err)})
		} else {
			add(api.Check{Name: "server", OK: true, Detail: cfg.Server + " is reachable"})
			dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			d, err := c.Doctor(dctx)
			cancel()
			if err != nil {
				e := api.AsError(err)
				next := e.Next
				if e.Code == api.CodeUnauthorized {
					next = "pitlane login --server " + cfg.Server + " --token T (ask an admin for a token)"
				}
				add(api.Check{Name: "server doctor", Detail: e.Code + ": " + e.Message, Next: next})
			} else {
				for _, ch := range d.Checks {
					ch.Name = "server: " + ch.Name
					add(ch)
				}
			}
		}
	}
	if agentErr == nil {
		checks = append(checks, a.agentChecks(ctx, acfg)...)
	}

	failed := 0
	for _, ch := range checks {
		if !ch.OK {
			failed++
		}
	}
	if cf.c.json {
		a.printJSON(map[string]any{"ok": failed == 0, "checks": checks})
	} else {
		for _, ch := range checks {
			mark := "ok  "
			switch {
			case !ch.OK:
				mark = "FAIL"
			case ch.Warn:
				mark = "warn"
			}
			fmt.Fprintf(a.Stdout, "%s %s: %s\n", mark, ch.Name, ch.Detail)
			if (!ch.OK || ch.Warn) && ch.Next != "" {
				fmt.Fprintf(a.Stdout, "     next: %s\n", ch.Next)
			}
		}
	}
	if failed > 0 {
		return ExitFailed
	}
	return 0
}

// probeHealth checks that the server answers GET /healthz.
func probeHealth(ctx context.Context, c *client.Client) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var body []byte
	return c.Do(ctx, "health", nil, nil, nil, &body)
}

// dockerSockets are the sockets an agent would try, in order.
func (a *App) dockerSockets(cfg *agent.Config) []string {
	var socks []string
	for _, h := range []string{cfg.DockerHost, a.Env.Getenv("DOCKER_HOST")} {
		if strings.HasPrefix(h, "unix://") {
			socks = append(socks, strings.TrimPrefix(h, "unix://"))
		}
	}
	if a.DockerSockets != nil {
		return append(socks, a.DockerSockets...)
	}
	home := a.Env.Home
	return append(socks, "/var/run/docker.sock", filepath.Join(home, ".orbstack", "run", "docker.sock"),
		filepath.Join(home, ".docker", "run", "docker.sock"))
}

// serverNext is what to check when the server at server does not answer.
func serverNext(server string, err error) string {
	switch {
	case errors.Is(err, tlspin.ErrMismatch) || strings.Contains(err.Error(), tlspin.ErrMismatch.Error()):
		return "the server's key is not the pinned one: if the server's admin changed it, re-run the installer with a new invite (it carries the new pin)"
	case strings.Contains(err.Error(), "x509:") || strings.Contains(err.Error(), "certificate"):
		return "the server's certificate is not publicly trusted: pass the pin from the invite (--pin, or PITLANE_SERVER_PIN)"
	case strings.HasPrefix(server, "https://"):
		return "check the address, that `pitlane serve` runs there with serve.yaml tls, and that nothing blocks outgoing connections to it"
	}
	return "check the address and that `pitlane serve` runs there; on a tailnet: tailscale status (in your own tailnet, accept the server's share link)"
}

func pingSocket(ctx context.Context, path string) error {
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}}
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://docker/_ping", nil)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("ping: %s", resp.Status)
	}
	return nil
}

// buildsCheck says whether, and how bounded, this machine builds project images (the agent's
// buildRefusal): in a VM (macOS, Windows) the VM is the cap; on Linux only under cgroup_parent,
// whose pids.max it reads, or with allow_unbounded_builds.
func (a *App) buildsCheck(cfg *agent.Config) api.Check {
	ck := api.Check{Name: "image builds", OK: true}
	switch {
	case a.GOOS != "linux":
		ck.Detail = "builds run in the container runtime's VM; its CPU and memory limits bound them"
	case cfg.CgroupParent != "":
		root := a.CgroupRoot
		if root == "" {
			root = "/sys/fs/cgroup"
		}
		b, err := readPidsMax(root, cfg.CgroupParent)
		switch pids := strings.TrimSpace(string(b)); {
		case err != nil:
			ck.Warn, ck.Detail = true, "builds run under "+cfg.CgroupParent+", but its pids.max cannot be read ("+err.Error()+")"
			ck.Next = "check the slice exists and has TasksMax= (docs/operations.md, memory cap)"
		case pids == "max":
			ck.Warn, ck.Detail = true, "builds run under "+cfg.CgroupParent+", which has no process limit (pids.max is max)"
			ck.Next = "add TasksMax= to the slice"
		default:
			ck.Detail = "builds run under " + cfg.CgroupParent + " (pids.max " + pids + ")"
		}
	case cfg.AllowUnboundedBuilds:
		ck.Warn, ck.Detail = true, "allow_unbounded_builds: builds run without a pids limit or capability drop, and nothing caps them as a whole"
		ck.Next = "set cgroup_parent to a slice with TasksMax= and MemoryMax= instead"
	default:
		ck.Warn, ck.Detail = true, "this machine builds no images (no cgroup_parent): it loads the images other machines build"
		ck.Next = "to build here, set cgroup_parent to a slice with TasksMax= and MemoryMax= (or allow_unbounded_builds: true)"
	}
	return ck
}

// readPidsMax reads pids.max of the cgroup a container with this cgroup_parent lands in: the
// path itself (Docker's cgroupfs driver, or a top-level slice), else the systemd slice's own
// directory, where each dash nests a slice in its parent (a-b.slice is a.slice/a-b.slice).
func readPidsMax(root, parent string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.Clean("/"+parent), "pids.max"))
	if err == nil {
		return b, nil
	}
	if p := slicePath(parent); p != "" && p != parent {
		if b, err2 := os.ReadFile(filepath.Join(root, p, "pids.max")); err2 == nil {
			return b, nil
		}
	}
	return nil, err
}

// slicePath is where systemd puts a slice unit in the cgroup tree, "" for anything that is not a
// plain slice name.
func slicePath(name string) string {
	stem, ok := strings.CutSuffix(name, ".slice")
	if !ok || stem == "" || strings.Contains(stem, "/") {
		return ""
	}
	parts := strings.Split(stem, "-")
	dirs := make([]string, len(parts))
	for i := range parts {
		if parts[i] == "" {
			return ""
		}
		dirs[i] = strings.Join(parts[:i+1], "-") + ".slice"
	}
	return filepath.Join(dirs...)
}

func (a *App) agentChecks(ctx context.Context, cfg *agent.Config) []api.Check {
	var out []api.Check
	out = append(out, api.Check{Name: "agent config", OK: true, Detail: fmt.Sprintf("%s: machine %q, server %s", a.Env.AgentConfigPath(), cfg.Name, cfg.Server)})

	docker := api.Check{Name: "container runtime", Next: "start Docker, OrbStack or Docker Desktop (or set docker_host in the agent config)"}
	host := cfg.DockerHost // for the helper image check: the socket that answered, if one did
	if h := cfg.DockerHost; h != "" && !strings.HasPrefix(h, "unix://") {
		docker.Detail = "docker_host " + h + " is not a unix socket; not checked"
		docker.OK = true
	} else {
		var errs []string
		for _, s := range a.dockerSockets(cfg) {
			if err := pingSocket(ctx, s); err == nil {
				docker.OK, docker.Detail = true, "socket "+s+" answers"
				host = "unix://" + s
				break
			} else if !os.IsNotExist(err) {
				errs = append(errs, s+": "+err.Error())
			}
		}
		if !docker.OK {
			if _, err := a.LookPath("docker"); err == nil {
				if out, err := a.System(ctx, "docker", "info", "--format", "{{.ServerVersion}}"); err == nil {
					docker.OK, docker.Detail = true, "docker info: server "+strings.TrimSpace(string(out))
				} else {
					errs = append(errs, "docker info: "+strings.TrimSpace(string(out)))
				}
			}
		}
		if !docker.OK {
			docker.Detail = "no container runtime socket answers"
			if len(errs) > 0 {
				docker.Detail += ": " + strings.Join(errs, "; ")
			}
		}
	}
	out = append(out, docker)
	if docker.OK {
		out = append(out, a.helperCheck(ctx, host, cfg))
	}
	if a.GOOS == "linux" {
		cg := api.Check{Name: "memory cap", OK: true, Detail: "containers run under cgroup " + cfg.CgroupParent}
		if cfg.CgroupParent == "" {
			cg.Warn = true
			cg.Detail = "no cgroup_parent: jobs that each stay within their limits can still exhaust this machine's memory together"
			cg.Next = "create a slice with MemoryMax = the budget and set cgroup_parent in the agent config (docs/operations.md)"
		}
		out = append(out, cg)
	}
	out = append(out, a.buildsCheck(cfg))

	if _, err := a.LookPath("tailscale"); err == nil {
		ts := api.Check{Name: "tailscale"}
		if o, err := a.System(ctx, "tailscale", "status", "--peers=false"); err == nil {
			ts.OK, ts.Detail = true, "connected"
		} else {
			ts.Detail, ts.Next = strings.TrimSpace(string(o)), "tailscale up"
		}
		out = append(out, ts)
	}
	if s, err := a.agentService(""); err == nil {
		svc := api.Check{Name: "agent service", OK: true, Detail: s.path}
		if _, err := os.Stat(s.path); err != nil {
			svc.Detail = "no auto-start installed (" + s.path + "); run `pitlane agent` yourself"
		}
		out = append(out, svc)
	}
	return out
}

// ---- agents ----

func (a *App) cmdAgents(ctx context.Context, args []string) int {
	cf := a.newFlags("agents", "[--hours N]")
	hours := cf.Int("hours", 0, "sessions active in the last N hours (default 24, max 168)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	sessions, err := c.Agents(ctx, *hours)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(sessions)
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "SESSION\tAGENT\tMODEL\tBRANCH\tCURRENT\tPASSED\tFAILED\tLAST")
	for _, s := range sessions {
		current := "-"
		if j := s.Current; j != nil {
			current = j.ID + " " + j.State
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\n", cmp.Or(s.SessionTitle, s.Session, s.Agent, s.Token), dash(s.Agent),
			dash(s.Model), dash(s.Branch), current, s.Passed, s.Failed, ago(s.LastActivity))
	}
	tw.Flush()
	return 0
}

// ---- profiles ----

func (a *App) cmdProfiles(ctx context.Context, args []string) int {
	cf := a.newFlags("profiles", "[--project P]")
	project := cf.String("project", "", "only this project")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	ps, err := c.Profiles(ctx, *project)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(ps)
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "PROJECT\tSCOPE\tRUNS\tDECLARED\tMEASURED (cpu p75 of run p95, mem p90 x headroom)\tDURATION (p75/p90)\tSCHEDULED AS")
	for _, p := range ps {
		scope := p.Scope
		if p.CommandHash != "" {
			scope += " (" + p.CommandHash + ")"
		}
		cost := fmt.Sprintf("%g cpu / %s", p.SchedCost.CPUs, api.FormatMem(p.SchedCost.Memory))
		if !p.Active {
			cost += fmt.Sprintf(" (declared; learning needs %d passed runs)", sched.MinSamples)
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%g cpu / %s\t%.2f cpu / %s\t%s / %s\t%s\n", p.Project, scope, p.Estimate.Samples,
			p.Declared.CPUs, api.FormatMem(p.Declared.Memory), p.Estimate.CPUs, api.FormatMem(p.Estimate.Memory),
			secs(p.Estimate.DurationS), secs(p.Estimate.DurationP90), cost)
	}
	tw.Flush()
	return 0
}
