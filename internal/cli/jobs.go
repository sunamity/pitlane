package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/gitsnap"
	"github.com/sunamity/pitlane/internal/report"
	"gopkg.in/yaml.v3"
)

// shellJoin turns argv into one sh command line; a single argument is passed through as is.
func shellJoin(args []string) string {
	if len(args) == 1 {
		return args[0]
	}
	q := make([]string, len(args))
	for i, s := range args {
		if s != "" && strings.IndexFunc(s, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:,+@%", r))
		}) < 0 {
			q[i] = s
		} else {
			q[i] = "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
		}
	}
	return strings.Join(q, " ")
}

// repoProject reads `project:` from .pitlane.yml in dir or at the root of its git work tree.
func repoProject(ctx context.Context, dir string) string {
	cands := []string{filepath.Join(dir, ".pitlane.yml")}
	if top, err := gitsnap.Toplevel(ctx, dir); err == nil {
		cands = append(cands, filepath.Join(top, ".pitlane.yml"))
	}
	for _, p := range cands {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var v struct {
			Project string `yaml:"project"`
		}
		if yaml.Unmarshal(b, &v) == nil && v.Project != "" {
			return v.Project
		}
	}
	return ""
}

// ship resolves the commit to run (a snapshot of the work tree, or a revision) and uploads it.
func (a *App) ship(ctx context.Context, c *client.Client, project, repo string, snapshot bool, rev string) (string, error) {
	var commit string
	var err error
	if snapshot {
		commit, err = gitsnap.Snapshot(ctx, repo)
	} else {
		commit, err = gitsnap.Resolve(ctx, repo, rev)
	}
	if err != nil {
		return "", err
	}
	top := repo
	if t, err := gitsnap.Toplevel(ctx, repo); err == nil {
		top = t
	}
	if _, err := gitsnap.Upload(ctx, c, project, top, commit); err != nil {
		return commit, err
	}
	return commit, nil
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// jobContext holds the --title, --description and --description-file flags of run and submit.
type jobContext struct{ title, desc, descFile *string }

func addJobContext(cf *cmdFlags) jobContext {
	return jobContext{
		title:    cf.String("title", "", "one line saying what the job is for (at most 120 characters)"),
		desc:     cf.String("description", "", "markdown: what the change does, why it is tested, links (at most 8 KiB)"),
		descFile: cf.String("description-file", "", "read the description from this file (- for stdin)"),
	}
}

// readFileArg reads a file named by a flag, "-" for stdin (at most max+1 bytes from stdin: the
// server refuses what is over max).
func (a *App) readFileArg(path string, max int64) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(io.LimitReader(a.Stdin, max+1))
	}
	return os.ReadFile(path)
}

// resolve returns the title and description, reading --description-file.
func (jc jobContext) resolve(a *App) (title, description string, err error) {
	if *jc.desc != "" && *jc.descFile != "" {
		return "", "", errors.New("--description and --description-file are exclusive")
	}
	description = *jc.desc
	if *jc.descFile != "" {
		b, err := a.readFileArg(*jc.descFile, api.DescriptionMax)
		if err != nil {
			return "", "", fmt.Errorf("--description-file: %w", err)
		}
		description = string(b)
	}
	return *jc.title, description, nil
}

func (a *App) cmdRun(ctx context.Context, args []string) int {
	cf := a.newFlags("run", "[--project P] [--scope S] [--title T] [--description MD] [--label k=v]... [--issue KEY] [--priority N] [--no-cache] [--detach] -- <command...>")
	project := cf.String("project", "", "project (default: `project:` in ./.pitlane.yml)")
	scope := cf.String("scope", "", "scope (default \"run\" when a command is given)")
	labels := kv{}
	cf.Var(labels, "label", "label k=v (repeatable)")
	issue := addIssueFlag(cf)
	prio := cf.Int("priority", 0, "priority (higher first)")
	preemptible := cf.Bool("preemptible", false, "may be stopped and requeued for a higher-priority job")
	shards := cf.Int("shards", 0, "run as this many shards at once (at most the scope's shards; 1: one plain job)")
	noCache := cf.Bool("no-cache", false, "run even when a job with the same inputs passed recently (no cache hit)")
	snapshotPrime := cf.Bool("snapshot-prime", false, "a trusted snapshot producer (operate scope; the scope must write snapshots, and with vcs the commit must be on the trusted ref)")
	noSupersede := cf.Bool("no-supersede", false, "keep older queued runs of this scope and command on this branch (by default this run replaces them)")
	digest := cf.Bool("digest", a.getenv("PITLANE_AGENT") != "", "print a short result instead of the log: failures with file and line, the log lines around the first error (default on when PITLANE_AGENT is set)")
	detach := cf.Bool("detach", false, "print the job id and return at once")
	jc := addJobContext(cf)
	cmdArgs, _, err := cf.parse(args, true)
	if err != nil {
		return exitForParse(err)
	}
	title, description, err := jc.resolve(a)
	if err != nil {
		return a.usageErr(cf, "%v", err)
	}
	wd, _ := a.Getwd()
	if *project == "" {
		*project = repoProject(ctx, wd)
	}
	if *project == "" {
		return a.usageErr(cf, "--project is required (or set `project:` in .pitlane.yml)")
	}
	command := ""
	if len(cmdArgs) > 0 {
		command = shellJoin(cmdArgs)
		if *scope == "" {
			*scope = "run"
		}
	}
	if *scope == "" {
		return a.usageErr(cf, "give a command after -- or a --scope")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if *issue != "" {
		if labels[api.LabelIssue], err = a.issueLabel(ctx, c, *project, *issue); err != nil {
			return a.fail(cf.c, err)
		}
	}
	commit, err := a.ship(ctx, c, *project, wd, true, "")
	if err != nil {
		return a.fail(cf.c, err)
	}
	branch, repo := gitsnap.Where(ctx, wd)
	req := api.SubmitRequest{Project: *project, Scope: *scope, Commit: commit, Command: command,
		Labels: api.WithAgentLabels(labels, a.Env.Getenv), Title: title, Description: description, Branch: branch, Repo: repo,
		Priority: *prio, Preemptible: *preemptible, Shards: *shards, NoCache: *noCache, SnapshotPrime: *snapshotPrime}
	if !*noSupersede {
		req.SupersedeKey = api.DefaultSupersedeKey(branch, req.Labels)
	}
	res, err := c.Submit(ctx, req)
	if err != nil {
		return a.fail(cf.c, err)
	}
	o := followOpts{Sink: a.Stdout, Quiet: cf.c.json, Joined: res.Joined}
	if *digest {
		o.Sink = nil
	}
	if len(res.Superseded) > 0 {
		a.status(o, "replaced older queued runs of %s/%s on %s: %s (--no-supersede keeps them)", *project, *scope, branch, strings.Join(res.Superseded, ", "))
	}
	if res.Group != nil {
		if *digest && !*detach {
			a.groupQueued(o, res, short(commit))
			return a.finishDigest(ctx, c, cf.c, a.followGroup(ctx, c, *res.Group, o), res)
		}
		return a.runGroup(ctx, c, cf.c, res, o, *detach, short(commit))
	}
	a.status(o, "job %s %s (%s/%s @ %s)%s", res.Job.ID, res.Job.State, *project, *scope, short(commit), joinedNote(res.Joined))
	if *detach {
		if cf.c.json {
			a.printJSON(res)
		} else {
			fmt.Fprintln(a.Stdout, res.Job.ID)
		}
		return 0
	}
	if *digest {
		return a.finishDigest(ctx, c, cf.c, a.follow(ctx, c, res.Job, o), res)
	}
	if cf.c.json {
		o.Sink = a.Stderr
	}
	out := a.follow(ctx, c, res.Job, o)
	return a.finish(cf.c, out)
}

// finishDigest prints the short result of a followed job or group (report.Digest) instead of the
// plain outcome line: as text on stdout, or with --json as the outcome whose digest replaces the
// job or group record. Without a job to describe, or when reading it fails, it falls back to
// finish.
func (a *App) finishDigest(ctx context.Context, c *client.Client, cc common, out outcome, res api.SubmitResult) int {
	ctx = context.WithoutCancel(ctx)
	var text string
	switch {
	case out.Group != nil:
		gd, err := c.GroupDigest(ctx, *out.Group)
		if err != nil {
			fmt.Fprintf(a.Stderr, "pitlane: result: %v\n", err)
			return a.finish(cc, out)
		}
		gd.Joined, gd.Superseded = res.Joined, res.Superseded
		out.Digest, out.Group, text = gd, nil, report.GroupText(gd)
	case out.Job != nil:
		d, err := c.Digest(ctx, *out.Job)
		if err != nil {
			fmt.Fprintf(a.Stderr, "pitlane: result: %v\n", err)
			return a.finish(cc, out)
		}
		d.Joined, d.Superseded = res.Joined, res.Superseded
		out.Digest, out.Job, text = d, nil, report.Text(d)
	default:
		return a.finish(cc, out)
	}
	if cc.json {
		a.printJSON(out)
		return out.Exit
	}
	fmt.Fprint(a.Stdout, text)
	return out.Exit
}

func joinedNote(joined bool) string {
	if joined {
		return ", joined an identical active job"
	}
	return ""
}

// finish prints the outcome and returns its exit code.
func (a *App) finish(c common, out outcome) int {
	if c.json {
		a.printJSON(out)
		return out.Exit
	}
	if out.Summary != "" {
		fmt.Fprintf(a.Stderr, "pitlane: %s\n", out.Summary)
	}
	fmt.Fprintf(a.Stderr, "pitlane: %s\n", out.Line())
	return out.Exit
}

func exitForParse(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return ExitUsage
}

// parseEnvFile reads KEY=VALUE lines (blank lines, # comments and `export ` prefixes allowed).
func parseEnvFile(path string, into map[string]string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return fmt.Errorf("%s:%d: want KEY=VALUE", path, n)
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		into[strings.TrimSpace(k)] = v
	}
	return sc.Err()
}

func (a *App) cmdSubmit(ctx context.Context, args []string) int {
	cf := a.newFlags("submit", "--project P --scope S [--commit REV | --snapshot] [flags]  (hand-off primitive; see `pitlane help exit-codes`)")
	project := cf.String("project", "", "project (required)")
	scope := cf.String("scope", "", "scope (required)")
	rev := cf.String("commit", "", "commit or revision to run (default HEAD)")
	snapshot := cf.Bool("snapshot", false, "run a snapshot of the work tree (uncommitted changes included)")
	repo := cf.String("repo", ".", "git work tree")
	command := cf.String("command", "", "command for an allow_command scope")
	env := kv{}
	cf.Var(env, "env", "extra env K=V (repeatable)")
	envFile := cf.String("env-file", "", "file of KEY=VALUE lines")
	labels := kv{}
	cf.Var(labels, "label", "label k=v (repeatable)")
	issue := addIssueFlag(cf)
	prio := cf.Int("priority", 0, "priority (higher first)")
	preemptible := cf.Bool("preemptible", false, "may be stopped and requeued for a higher-priority job")
	shards := cf.Int("shards", 0, "run as this many shards at once (at most the scope's shards; 1: one plain job)")
	noCache := cf.Bool("no-cache", false, "run even when a job with the same inputs passed recently (no cache hit)")
	snapshotPrime := cf.Bool("snapshot-prime", false, "a trusted snapshot producer (operate scope; the scope must write snapshots, and with vcs the commit must be on the trusted ref)")
	detach := cf.Bool("detach", false, "print the job and return at once")
	logFile := cf.String("log", "", "append log bytes to this file (default stdout)")
	outDir := cf.String("out-dir", "", "write the job's output files here when it ends")
	resultFile := cf.String("result-file", "", "write one result line here: exit <n> | declined <reason> | lost | cancelled | error <reason>")
	handoff := cf.Bool("handoff", false, "the job may be withdrawn (never joins another job)")
	ifIdle := cf.Bool("if-idle", false, "decline unless a matching machine is waiting now (implies --handoff)")
	claimTimeout := cf.Duration("claim-timeout", 0, "withdraw if no machine claims the job within this time (implies --handoff)")
	raceCmd := cf.String("race-cmd", "", "while queued, run this (sh) every 2s; exit 0 withdraws the job (implies --handoff)")
	declineRequeue := cf.Bool("decline-on-requeue", false, "withdraw the job if it is requeued (implies --handoff)")
	onStart := cf.String("on-start", "", "run this (sh) once when the job starts; env PITLANE_JOB_ID, PITLANE_MACHINE")
	requestID := cf.String("request-id", "", "idempotency key")
	jc := addJobContext(cf)
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	// From here on every path writes exactly one result line.
	done := func(o outcome) int {
		if err := writeResult(*resultFile, o); err != nil {
			fmt.Fprintf(a.Stderr, "pitlane: writing %s: %v\n", *resultFile, err)
		}
		return a.finish(cf.c, o)
	}
	usage := func(format string, args ...any) int {
		msg := fmt.Sprintf(format, args...)
		_ = writeResult(*resultFile, outcome{Kind: "error", Reason: "usage: " + msg})
		return a.usageErr(cf, "%s", msg)
	}
	if *project == "" || *scope == "" {
		return usage("--project and --scope are required")
	}
	if *snapshot && *rev != "" {
		return usage("--commit and --snapshot are exclusive")
	}
	if *ifIdle || *claimTimeout > 0 || *raceCmd != "" || *declineRequeue {
		*handoff = true
	}
	if *detach && (*handoff || *logFile != "" || *outDir != "" || *resultFile != "" || *onStart != "") {
		return usage("%v", errDetachConflict)
	}
	if *envFile != "" {
		if err := parseEnvFile(*envFile, env); err != nil {
			return usage("%v", err)
		}
	}
	title, description, err := jc.resolve(a)
	if err != nil {
		return usage("%v", err)
	}
	if *rev == "" && !*snapshot {
		*rev = "HEAD"
	}
	c, err := a.client(cf.c)
	if err != nil {
		return done(errOutcome(err, nil))
	}
	if *issue != "" {
		if labels[api.LabelIssue], err = a.issueLabel(ctx, c, *project, *issue); err != nil {
			return done(errOutcome(err, nil))
		}
	}
	commit, err := a.ship(ctx, c, *project, *repo, *snapshot, *rev)
	if ctx.Err() != nil {
		return done(outcome{Kind: "cancelled", Exit: ExitCancelled, Reason: "interrupted"})
	}
	if err != nil {
		return done(errOutcome(err, nil))
	}
	branch, repoName := gitsnap.Where(ctx, *repo)
	req := api.SubmitRequest{Project: *project, Scope: *scope, Commit: commit, Command: *command, Env: env,
		Labels: api.WithAgentLabels(labels, a.Env.Getenv), Title: title, Description: description, Branch: branch, Repo: repoName,
		Priority: *prio, Handoff: *handoff, IfIdle: *ifIdle, RequestID: *requestID, Preemptible: *preemptible, Shards: *shards, NoCache: *noCache, SnapshotPrime: *snapshotPrime}
	if len(env) == 0 {
		req.Env = nil
	}
	res, err := c.Submit(ctx, req)
	switch {
	case ctx.Err() != nil:
		return done(outcome{Kind: "cancelled", Exit: ExitCancelled, Reason: "interrupted"})
	case api.IsCode(err, api.CodeNoIdleMachine):
		return done(declined(api.CodeNoIdleMachine, nil))
	case api.IsCode(err, api.CodeNoCapacity) && *handoff:
		return done(declined(api.CodeNoCapacity, nil))
	case err != nil:
		return done(errOutcome(err, nil))
	}
	o := followOpts{Handoff: *handoff, ClaimTimeout: *claimTimeout, RaceCmd: *raceCmd,
		DeclineOnRequeue: *declineRequeue, OnStart: *onStart, Quiet: cf.c.json, Joined: res.Joined}
	if res.Group != nil {
		return a.submitGroup(ctx, c, cf.c, res, o, *detach, short(commit), *logFile, *outDir, *onStart, done)
	}
	a.status(o, "job %s %s (%s/%s @ %s)%s", res.Job.ID, res.Job.State, *project, *scope, short(commit), joinedNote(res.Joined))
	if *detach {
		if cf.c.json {
			a.printJSON(res)
		} else {
			fmt.Fprintln(a.Stdout, res.Job.ID)
		}
		return 0
	}
	switch {
	case *logFile != "":
		f, err := os.OpenFile(*logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return done(errOutcome(err, &res.Job))
		}
		defer f.Close()
		o.Sink = f
	case cf.c.json:
		o.Sink = a.Stderr
	default:
		o.Sink = a.Stdout
	}
	out := a.follow(ctx, c, res.Job, o)
	if *outDir != "" && (out.Kind == "exit" || out.Kind == "error" && out.Job != nil && api.Final(out.Job.State)) {
		files, err := c.Outputs(context.WithoutCancel(ctx), res.Job.ID)
		if err == nil {
			_, err = writeOutputs(*outDir, files)
		}
		if err != nil {
			fmt.Fprintf(a.Stderr, "pitlane: outputs: %v\n", err)
		}
	}
	return done(out)
}

func (a *App) cmdWait(ctx context.Context, args []string) int {
	cf := a.newFlags("wait", "JOB|GROUP [--log FILE] [--digest]")
	logFile := cf.String("log", "", "append the job's log to this file while waiting")
	digest := cf.Bool("digest", a.getenv("PITLANE_AGENT") != "", "print a short result: failures with file and line, the log lines around the first error (default on when PITLANE_AGENT is set)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if *digest && *logFile == "" {
		return a.waitDigest(ctx, c, cf.c, pos[0])
	}
	if api.IsGroupID(pos[0]) {
		return a.waitGroupCmd(ctx, c, cf.c, pos[0], *logFile)
	}
	j, err := c.Job(ctx, pos[0])
	if err != nil {
		return a.fail(cf.c, err)
	}
	o := followOpts{Quiet: true, Observe: true}
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return a.fail(cf.c, err)
		}
		defer f.Close()
		o.Sink = f
		return a.finish(cf.c, a.follow(ctx, c, j, o))
	}
	for !api.Final(j.State) {
		if j, err = c.Wait(ctx, j.ID, 60000); err != nil {
			if ctx.Err() != nil {
				return ExitCancelled // waiting was interrupted; the job is not ours to cancel
			}
			return a.fail(cf.c, err)
		}
	}
	return a.finish(cf.c, final(j))
}

// waitDigest is `pitlane wait --digest`: wait for the job or group to end, then print its short
// result.
func (a *App) waitDigest(ctx context.Context, c *client.Client, cc common, id string) int {
	interrupted := func(err error) int {
		if ctx.Err() != nil {
			return ExitCancelled // waiting was interrupted; the job is not ours to cancel
		}
		return a.fail(cc, err)
	}
	if api.IsGroupID(id) {
		g, err := c.Group(ctx, id)
		for err == nil && !api.Final(g.State) {
			g, err = c.WaitGroup(ctx, id, 60000)
		}
		if err != nil {
			return interrupted(err)
		}
		outs := make([]outcome, 0, len(g.Jobs))
		for _, j := range g.Jobs {
			outs = append(outs, final(j))
		}
		return a.finishDigest(ctx, c, cc, groupOutcome(g, outs), api.SubmitResult{})
	}
	j, err := c.Job(ctx, id)
	for err == nil && !api.Final(j.State) {
		j, err = c.Wait(ctx, id, 60000)
	}
	if err != nil {
		return interrupted(err)
	}
	return a.finishDigest(ctx, c, cc, final(j), api.SubmitResult{})
}

func (a *App) cmdLogs(ctx context.Context, args []string) int {
	cf := a.newFlags("logs", "JOB|GROUP [-f]")
	follow := cf.Bool("f", false, "follow until the job ends")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if api.IsGroupID(pos[0]) {
		return a.groupLogs(ctx, c, cf.c, pos[0], *follow)
	}
	var off int64
	for {
		wait := int64(0)
		if *follow {
			wait = 30000
		}
		ch, err := c.Log(ctx, pos[0], off, wait)
		if err != nil {
			if ctx.Err() != nil {
				return 0
			}
			return a.fail(cf.c, err)
		}
		a.Stdout.Write(ch.Data)
		off += int64(len(ch.Data))
		more := len(ch.Data) > 0 && (ch.Size < 0 || off < ch.Size)
		if !more && (!*follow || api.Final(ch.State)) {
			return 0
		}
	}
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t).Round(time.Second)
	switch {
	case d < time.Minute:
		return d.String()
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func labelString(m map[string]string) string {
	if len(m) == 0 {
		return "-"
	}
	return kv(m).String()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (a *App) table() *tabwriter.Writer { return tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0) }

func (a *App) cmdJobs(ctx context.Context, args []string) int {
	cf := a.newFlags("jobs", "[--state s[,s]] [--label k=v]... [--project p] [--limit N]")
	var states multi
	states.split = true
	cf.Var(&states, "state", "states (repeatable or comma-separated)")
	labels := kv{}
	cf.Var(labels, "label", "label k=v (repeatable)")
	project := cf.String("project", "", "project")
	limit := cf.Int("limit", 0, "max jobs")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	jobs, err := c.ListJobs(ctx, api.JobFilter{States: states.vals, Project: *project, Labels: labels, Limit: *limit})
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(jobs)
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "ID\tSTATE\tPROJECT\tSCOPE\tCOMMIT\tMACHINE\tEXIT\tAGE\tREASON\tLABELS")
	for _, j := range jobs {
		exit := "-"
		if j.ExitCode != nil {
			exit = fmt.Sprint(*j.ExitCode)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, j.State, j.Project, scopeShard(j), short(j.Commit),
			dash(j.Machine), exit, ago(j.CreatedAt), dash(jobReason(j)), labelString(j.Labels))
	}
	tw.Flush()
	return 0
}

func (a *App) printJob(j api.Job) {
	tw := a.table()
	row := func(k string, v any) { fmt.Fprintf(tw, "%s:\t%v\n", k, v) }
	row("id", j.ID)
	if j.Title != "" {
		row("title", j.Title)
	}
	row("state", j.State)
	row("project", fmt.Sprintf("%s (version %d)", j.Project, j.ProjectVer))
	row("scope", j.Scope)
	row("commit", j.Commit)
	row("command", j.Spec.Command)
	row("image", dash(j.Spec.Image))
	row("cost", fmt.Sprintf("%g cpus, %s%s", j.Spec.Cost.CPUs, dash(j.Spec.Cost.Memory), map[bool]string{true: ", class " + j.Spec.Cost.Class}[j.Spec.Cost.Class != ""]))
	if j.SchedCost != nil {
		row("scheduled as", fmt.Sprintf("%g cpus, %s (with services; min of declared and estimate)", j.SchedCost.CPUs, api.FormatMem(j.SchedCost.Memory)))
	}
	if e := j.Estimate; e != nil {
		row("estimate", fmt.Sprintf("%.2f cpus, %s, %s (p90 %s) from %d runs", e.CPUs, api.FormatMem(e.Memory),
			secs(e.DurationS), secs(e.DurationP90), e.Samples))
	}
	if u := j.Usage; u != nil {
		row("measured", fmt.Sprintf("peak %s, %.2f cpus average (p95 %.2f), %s", api.FormatMem(u.PeakMemory), u.AvgCPUs, u.P95CPUs,
			secs(float64(u.DurationMs)/1000)))
	}
	if j.WaitReason != "" {
		row("waiting", jobReason(j))
	}
	if j.Preemptible || j.Preemptions > 0 {
		row("preemptible", fmt.Sprintf("%v (preempted %d times%s)", j.Preemptible, j.Preemptions,
			map[bool]string{true: "; stop requested"}[j.PreemptReq]))
	}
	row("labels", labelString(j.Labels))
	row("priority", j.Priority)
	row("attempt", j.Attempt)
	row("machine", dash(j.Machine))
	if j.ExitCode != nil {
		row("exit code", *j.ExitCode)
	}
	if j.Reason != "" {
		row("reason", j.Reason)
	}
	if j.WaitReason != "" {
		row("waiting", j.WaitReason)
	}
	row("submitted", fmt.Sprintf("%s by %s", j.CreatedAt.Format(time.RFC3339), dash(j.SubmittedBy)))
	if j.StartedAt != nil {
		row("started", j.StartedAt.Format(time.RFC3339))
	}
	if j.FinishedAt != nil {
		row("finished", j.FinishedAt.Format(time.RFC3339))
	}
	tw.Flush()
	if j.Description != "" {
		fmt.Fprintf(a.Stdout, "\n%s\n", j.Description)
	}
}

func (a *App) cmdJob(ctx context.Context, args []string) int {
	cf := a.newFlags("job", "JOB|GROUP")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if api.IsGroupID(pos[0]) {
		g, err := c.Group(ctx, pos[0])
		if err != nil {
			return a.fail(cf.c, err)
		}
		if cf.c.json {
			a.printJSON(g)
		} else {
			a.printGroup(g)
		}
		return 0
	}
	j, err := c.Job(ctx, pos[0])
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(j)
	} else {
		a.printJob(j)
	}
	return 0
}

func (a *App) cmdCancel(ctx context.Context, args []string) int {
	cf := a.newFlags("cancel", "JOB | GROUP | --label k=v... [--project p] [--state s]")
	labels := kv{}
	cf.Var(labels, "label", "cancel every queued or running job with these labels (repeatable)")
	project := cf.String("project", "", "with --label: only this project")
	var states multi
	states.split = true
	cf.Var(&states, "state", "with --label: only these states")
	reason := cf.String("reason", "", "reason recorded on the job")
	pos, code, ok := a.parseExact(cf, args, -1)
	if !ok {
		return code
	}
	if len(pos) == 1 == (len(labels) > 0) || len(pos) > 1 {
		return a.usageErr(cf, "give one JOB or --label filters")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var res api.CancelResult
	if len(pos) == 1 && api.IsGroupID(pos[0]) {
		res, err = c.CancelGroup(ctx, pos[0], *reason)
	} else if len(pos) == 1 {
		res, err = c.Cancel(ctx, pos[0], *reason)
	} else {
		res, err = c.CancelMatching(ctx, api.JobFilter{Labels: labels, Project: *project, States: states.vals}, *reason)
	}
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(res)
		return 0
	}
	fmt.Fprintf(a.Stdout, "cancelled: %s\nstopping:  %s\n", dash(strings.Join(res.Cancelled, " ")), dash(strings.Join(res.Stopping, " ")))
	return 0
}

// jobOp runs a single-job op that returns the job.
func (a *App) jobOp(ctx context.Context, name, op string, args []string) int {
	cf := a.newFlags(name, "JOB")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var j api.Job
	if err := c.Do(ctx, op, map[string]string{"id": pos[0]}, nil, nil, &j); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(j)
	} else {
		fmt.Fprintf(a.Stdout, "%s %s (priority %d)\n", j.ID, j.State, j.Priority)
	}
	return 0
}

func (a *App) cmdWithdraw(ctx context.Context, args []string) int {
	return a.jobOp(ctx, "withdraw", "jobs.withdraw", args)
}

func (a *App) cmdPrioritize(ctx context.Context, args []string) int {
	return a.jobOp(ctx, "prioritize", "jobs.prioritize", args)
}

func (a *App) cmdOutputs(ctx context.Context, args []string) int {
	cf := a.newFlags("outputs", "JOB|GROUP --out-dir DIR")
	dir := cf.String("out-dir", "", "directory to write the files into (required unless --json)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	if *dir == "" && !cf.c.json {
		return a.usageErr(cf, "--out-dir is required")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if api.IsGroupID(pos[0]) {
		return a.groupOutputsCmd(ctx, c, cf.c, pos[0], *dir)
	}
	files, err := c.Outputs(ctx, pos[0])
	if err != nil {
		return a.fail(cf.c, err)
	}
	var written []string
	if *dir != "" {
		if written, err = writeOutputs(*dir, files); err != nil {
			return a.fail(cf.c, err)
		}
	}
	sort.Strings(written)
	if cf.c.json {
		if *dir == "" {
			a.printJSON(files)
		} else {
			a.printJSON(map[string]any{"written": written})
		}
		return 0
	}
	for _, p := range written {
		fmt.Fprintln(a.Stdout, p)
	}
	return 0
}

// jobReason is a queued job's wait reason, with its estimated start when the reason does not
// already say it.
func jobReason(j api.Job) string {
	r := j.WaitReason
	if j.EstimatedStart != nil && r != "" && !strings.HasPrefix(r, "starts ") {
		r += "; starts ~" + api.FormatWait(time.Until(*j.EstimatedStart))
	}
	return r
}

// secs renders seconds as a rounded duration.
func secs(s float64) string {
	d := time.Duration(s * float64(time.Second))
	if d >= time.Minute {
		return d.Round(time.Second).String()
	}
	return d.Round(100 * time.Millisecond).String()
}
