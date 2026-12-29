package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
)

// shardWriter writes a shard's log lines to the shared sink, each behind "[2/4] ", whole lines
// at a time so the shards' output never interleaves within a line.
type shardWriter struct {
	mu     *sync.Mutex
	sink   io.Writer
	prefix string
	part   []byte
}

func (w *shardWriter) Write(p []byte) (int, error) {
	w.part = append(w.part, p...)
	var out []byte
	for {
		i := strings.IndexByte(string(w.part), '\n')
		if i < 0 {
			break
		}
		out = append(out, w.prefix...)
		out = append(out, w.part[:i+1]...)
		w.part = w.part[i+1:]
	}
	if len(out) > 0 {
		w.mu.Lock()
		defer w.mu.Unlock()
		if _, err := w.sink.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// flush writes a last line that had no newline.
func (w *shardWriter) flush() {
	if len(w.part) > 0 {
		w.Write([]byte("\n"))
	}
}

// groupSeverity ranks the outcomes of failed shards: the group exits with the worst one's code.
func groupSeverity(o outcome) int {
	switch {
	case o.Kind == "exit" && *o.Code != 0:
		return 4
	case o.Kind == "error":
		return 3
	case o.Kind == "lost":
		return 2
	case o.Kind == "cancelled" || o.Kind == "declined":
		return 1
	}
	return 0
}

// groupOutcome is the group's result from its shards': 0 when every shard passed, else the exit
// of the first shard that ran and failed (its own code), else an error, a lost or a cancelled one.
func groupOutcome(g api.Group, outs []outcome) outcome {
	passed := 0
	var worst *outcome
	for i := range outs {
		o := outs[i]
		if groupSeverity(o) == 0 {
			passed++
		} else if worst == nil || groupSeverity(o) > groupSeverity(*worst) {
			worst = &outs[i]
		}
	}
	res := outcome{Group: &g}
	switch {
	case worst == nil:
		zero := 0
		res.Kind, res.Code = "exit", &zero
	default:
		res.Kind, res.Exit, res.Code, res.Reason = worst.Kind, worst.Exit, worst.Code, worst.Reason
	}
	res.Summary = fmt.Sprintf("group %s %s: %d of %d shards passed", g.ID, g.State, passed, g.Shards)
	if g.Cached > 0 {
		res.Summary += fmt.Sprintf(" (%d cached)", g.Cached)
	}
	if worst != nil {
		res.Summary += "; " + describeShard(*worst)
	}
	return res
}

func describeShard(o outcome) string {
	name := "a shard"
	if o.Job != nil {
		name = "shard " + o.Job.ShardLabel()
	}
	switch o.Kind {
	case "exit":
		return fmt.Sprintf("%s exited %d", name, *o.Code)
	case "cancelled", "lost":
		return name + " " + o.Kind
	}
	return fmt.Sprintf("%s %s %s", name, o.Kind, oneLine(o.Reason))
}

// followGroup follows every shard of a group at once, streaming each log behind its "[i/n] "
// prefix, and returns the group's outcome. A signal cancels the whole group (or only detaches
// from one the submission joined).
func (a *App) followGroup(ctx context.Context, c *client.Client, g api.Group, o followOpts) outcome {
	sink := o.Sink
	if sink == nil {
		sink = io.Discard
	}
	var mu sync.Mutex
	outs := make([]outcome, len(g.Jobs))
	var wg sync.WaitGroup
	for i, j := range g.Jobs {
		so := followOpts{Quiet: o.Quiet, Observe: true, Joined: o.Joined}
		w := &shardWriter{mu: &mu, sink: sink, prefix: fmt.Sprintf("[%s] ", j.ShardLabel())}
		so.Sink = w
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer w.flush()
			outs[i] = a.follow(ctx, c, j, so)
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		if o.Observe { // pitlane wait / logs: the group is not ours to cancel
			return outcome{Kind: "cancelled", Exit: ExitCancelled, Reason: "interrupted"}
		}
		if o.Joined {
			a.status(o, "interrupted: detached from group %s, which this submission joined; it keeps running for its other submitters", g.ID)
			return outcome{Kind: "error", Exit: ExitCancelled, Reason: "detached"}
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if _, err := c.CancelGroup(cctx, g.ID, "interrupted"); err != nil {
			a.status(o, "interrupted: cancelling group %s failed: %v", g.ID, err)
		} else {
			a.status(o, "interrupted: cancelled group %s", g.ID)
		}
		return outcome{Kind: "cancelled", Exit: ExitCancelled, Reason: "interrupted"}
	}
	for _, out := range outs {
		if !o.Observe && out.Kind == "error" && (out.Job == nil || !api.Final(out.Job.State)) {
			a.abandonGroup(c, g.ID, o)
			break
		}
	}
	if fresh, err := c.Group(context.WithoutCancel(ctx), g.ID); err == nil {
		g = fresh
		for i := range outs { // the shards' final jobs
			for _, j := range g.Jobs {
				if outs[i].Job != nil && j.ID == outs[i].Job.ID {
					*outs[i].Job = j
				}
			}
		}
	}
	return groupOutcome(g, outs)
}

// abandonGroup stops a group the client gives up on (a shard could not be followed), so an
// `error` result never leaves shards queued or running; a joined group is never stopped.
func (a *App) abandonGroup(c *client.Client, id string, o followOpts) {
	if o.Joined {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := c.CancelGroup(ctx, id, "client gave up"); err != nil {
		a.status(o, "client gave up: cancelling group %s failed: %v", id, err)
	}
}

// groupFinal is a finished group's outcome, from the shards' jobs.
func groupFinal(g api.Group) outcome {
	outs := make([]outcome, len(g.Jobs))
	for i, j := range g.Jobs {
		outs[i] = final(j)
	}
	return groupOutcome(g, outs)
}

// waitGroup long-polls until the group is final.
func (a *App) waitGroup(ctx context.Context, c *client.Client, g api.Group) (api.Group, error) {
	var err error
	for !api.Final(g.State) {
		if g, err = c.WaitGroup(ctx, g.ID, 60000); err != nil {
			return g, err
		}
	}
	return g, nil
}

// groupOutputs writes each shard's output files under dir/shard-<i>.
func (a *App) groupOutputs(ctx context.Context, c *client.Client, g api.Group, dir string) error {
	for _, j := range g.Jobs {
		files, err := c.Outputs(ctx, j.ID)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			continue
		}
		if _, err := writeOutputs(filepath.Join(dir, fmt.Sprintf("shard-%d", j.Shard)), files); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) printGroup(g api.Group) {
	tw := a.table()
	row := func(k string, v any) { fmt.Fprintf(tw, "%s:\t%v\n", k, v) }
	row("id", g.ID)
	if g.Title != "" {
		row("title", g.Title)
	}
	row("state", g.State)
	row("project", fmt.Sprintf("%s (version %d)", g.Project, g.ProjectVer))
	row("scope", fmt.Sprintf("%s (%d shards)", g.Scope, g.Shards))
	row("commit", g.Commit)
	row("labels", labelString(g.Labels))
	row("priority", g.Priority)
	row("submitted", fmt.Sprintf("%s by %s", g.CreatedAt.Format(time.RFC3339), dash(g.SubmittedBy)))
	if g.FinishedAt != nil {
		row("finished", g.FinishedAt.Format(time.RFC3339))
	}
	tw.Flush()
	fmt.Fprintln(a.Stdout)
	a.shardTable(g.Jobs)
	if g.Description != "" {
		fmt.Fprintf(a.Stdout, "\n%s\n", g.Description)
	}
}

func (a *App) shardTable(jobs []api.Job) {
	tw := a.table()
	fmt.Fprintln(tw, "SHARD\tJOB\tSTATE\tMACHINE\tEXIT\tREASON")
	for _, j := range jobs {
		exit := "-"
		if j.ExitCode != nil {
			exit = fmt.Sprint(*j.ExitCode)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", j.ShardLabel(), j.ID, j.State, dash(j.Machine), exit, dash(cmp.Or(jobReason(j), j.Reason)))
	}
	tw.Flush()
}

func (a *App) cmdGroups(ctx context.Context, args []string) int {
	cf := a.newFlags("groups", "[--state s[,s]] [--label k=v]... [--project p] [--limit N]")
	var states multi
	states.split = true
	cf.Var(&states, "state", "states (repeatable or comma-separated)")
	labels := kv{}
	cf.Var(labels, "label", "label k=v (repeatable)")
	project := cf.String("project", "", "project")
	limit := cf.Int("limit", 0, "max groups")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	groups, err := c.ListGroups(ctx, api.JobFilter{States: states.vals, Project: *project, Labels: labels, Limit: *limit})
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(groups)
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "ID\tSTATE\tPROJECT\tSCOPE\tCOMMIT\tSHARDS\tAGE\tLABELS")
	for _, g := range groups {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", g.ID, g.State, g.Project, g.Scope, short(g.Commit), shardCounts(g), ago(g.CreatedAt), labelString(g.Labels))
	}
	tw.Flush()
	return 0
}

// shardCounts is "3/4 passed" style: the shards that passed of all, plus the failed ones.
func shardCounts(g api.Group) string {
	s := fmt.Sprintf("%d/%d passed", g.Counts[api.StatePassed], g.Shards)
	if n := g.Counts[api.StateFailed] + g.Counts[api.StateError] + g.Counts[api.StateLost]; n > 0 {
		s += fmt.Sprintf(", %d failed", n)
	}
	return s
}

func (a *App) cmdRetry(ctx context.Context, args []string) int {
	cf := a.newFlags("retry", "GROUP [--shard N] | JOB")
	shard := cf.Int("shard", 0, "run only this shard again (default: every shard that did not pass)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if !api.IsGroupID(pos[0]) {
		if *shard != 0 {
			return a.usageErr(cf, "--shard is for a group id (g...)")
		}
		j, err := c.RetryJob(ctx, pos[0])
		if err != nil {
			return a.fail(cf.c, err)
		}
		if cf.c.json {
			a.printJSON(j)
			return 0
		}
		fmt.Fprintf(a.Stdout, "job %s %s (retry of %s)\n", j.ID, j.State, j.RetryOf)
		return 0
	}
	g, err := c.RetryGroup(ctx, pos[0], *shard)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(g)
		return 0
	}
	fmt.Fprintf(a.Stdout, "group %s %s\n", g.ID, g.State)
	a.shardTable(g.Jobs)
	return 0
}

func (a *App) groupQueued(o followOpts, res api.SubmitResult, commit string) {
	g := res.Group
	a.status(o, "group %s %s (%s/%s, %d shards @ %s)%s", g.ID, g.State, g.Project, g.Scope, g.Shards, commit, strings.Replace(joinedNote(res.Joined), "job", "group", 1))
}

// runGroup is `pitlane run` after the submission made a group.
func (a *App) runGroup(ctx context.Context, c *client.Client, cc common, res api.SubmitResult, o followOpts, detach bool, commit string) int {
	a.groupQueued(o, res, commit)
	if detach {
		if cc.json {
			a.printJSON(res)
		} else {
			fmt.Fprintln(a.Stdout, res.Group.ID)
		}
		return 0
	}
	if cc.json {
		o.Sink = a.Stderr
	}
	return a.finish(cc, a.followGroup(ctx, c, *res.Group, o))
}

// submitGroup is `pitlane submit` after the submission made a group: --log gets every shard's
// log behind its prefix, --out-dir one shard-<i> directory per shard, --result-file the group's.
func (a *App) submitGroup(ctx context.Context, c *client.Client, cc common, res api.SubmitResult, o followOpts, detach bool, commit, logFile, outDir, onStart string, done func(outcome) int) int {
	a.groupQueued(o, res, commit)
	if detach {
		if cc.json {
			a.printJSON(res)
		} else {
			fmt.Fprintln(a.Stdout, res.Group.ID)
		}
		return 0
	}
	if onStart != "" {
		a.status(o, "--on-start is not run for a sharded run")
	}
	switch {
	case logFile != "":
		f, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return done(errOutcome(err, nil))
		}
		defer f.Close()
		o.Sink = f
	case cc.json:
		o.Sink = a.Stderr
	default:
		o.Sink = a.Stdout
	}
	out := a.followGroup(ctx, c, *res.Group, o)
	if outDir != "" && out.Group != nil && (out.Kind == "exit" || out.Kind == "error" && api.Final(out.Group.State)) {
		if err := a.groupOutputs(context.WithoutCancel(ctx), c, *out.Group, outDir); err != nil {
			fmt.Fprintf(a.Stderr, "pitlane: outputs: %v\n", err)
		}
	}
	return done(out)
}

// scopeShard is a job's scope, with its place in its group ("unit 2/4") for a shard.
func scopeShard(j api.Job) string {
	if j.Shards == 0 {
		return j.Scope
	}
	return j.Scope + " " + j.ShardLabel()
}

// waitGroupCmd is `pitlane wait` on a group: it never cancels it.
func (a *App) waitGroupCmd(ctx context.Context, c *client.Client, cc common, id, logFile string) int {
	g, err := c.Group(ctx, id)
	if err != nil {
		return a.fail(cc, err)
	}
	if logFile != "" {
		f, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return a.fail(cc, err)
		}
		defer f.Close()
		return a.finish(cc, a.followGroup(ctx, c, g, followOpts{Quiet: true, Observe: true, Sink: f}))
	}
	if g, err = a.waitGroup(ctx, c, g); err != nil {
		if ctx.Err() != nil {
			return ExitCancelled
		}
		return a.fail(cc, err)
	}
	return a.finish(cc, groupFinal(g))
}

// groupLogs is `pitlane logs` on a group: every shard's log behind its prefix; with -f, all of
// them live until the group ends.
func (a *App) groupLogs(ctx context.Context, c *client.Client, cc common, id string, follow bool) int {
	g, err := c.Group(ctx, id)
	if err != nil {
		return a.fail(cc, err)
	}
	if follow {
		a.followGroup(ctx, c, g, followOpts{Quiet: true, Observe: true, Sink: a.Stdout})
		return 0
	}
	var mu sync.Mutex
	for _, j := range g.Jobs {
		w := &shardWriter{mu: &mu, sink: a.Stdout, prefix: fmt.Sprintf("[%s] ", j.ShardLabel())}
		var off int64
		for {
			ch, err := c.Log(ctx, j.ID, off, 0)
			if err != nil {
				if ctx.Err() != nil {
					return 0
				}
				return a.fail(cc, err)
			}
			w.Write(ch.Data)
			off += int64(len(ch.Data))
			if len(ch.Data) == 0 || ch.Size >= 0 && off >= ch.Size {
				break
			}
		}
		w.flush()
	}
	return 0
}

// groupOutputsCmd is `pitlane outputs` on a group: shard-<i> directories under dir.
func (a *App) groupOutputsCmd(ctx context.Context, c *client.Client, cc common, id, dir string) int {
	g, err := c.Group(ctx, id)
	if err != nil {
		return a.fail(cc, err)
	}
	if dir != "" {
		if err := a.groupOutputs(ctx, c, g, dir); err != nil {
			return a.fail(cc, err)
		}
		var written []string
		for _, j := range g.Jobs {
			written = append(written, filepath.Join(dir, fmt.Sprintf("shard-%d", j.Shard)))
		}
		if cc.json {
			a.printJSON(map[string]any{"written": written})
		} else {
			fmt.Fprintln(a.Stdout, strings.Join(written, "\n"))
		}
		return 0
	}
	files := map[string]map[string][]byte{}
	for _, j := range g.Jobs {
		if files[fmt.Sprintf("shard-%d", j.Shard)], err = c.Outputs(ctx, j.ID); err != nil {
			return a.fail(cc, err)
		}
	}
	a.printJSON(files)
	return 0
}
