package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
)

// outcome is how following a job ended: a result-file line and a process exit code.
type outcome struct {
	Kind   string   `json:"result"` // exit | declined | lost | cancelled | error
	Exit   int      `json:"exit"`   // process exit code
	Code   *int     `json:"exit_code,omitempty"`
	Reason string   `json:"reason,omitempty"`
	Job    *api.Job `json:"job,omitempty"`
	// Group is the sharded run this outcome is the result of (Job is then unset); Summary says
	// how the shards fared.
	Group   *api.Group `json:"group,omitempty"`
	Summary string     `json:"summary,omitempty"`
	// Digest is the short result (report.Digest or report.GroupDigest) that --digest prints in
	// place of Job or Group.
	Digest any `json:"digest,omitempty"`
}

// Line is the --result-file line.
func (o outcome) Line() string {
	switch o.Kind {
	case "exit":
		return fmt.Sprintf("exit %d", *o.Code)
	case "declined", "error":
		return o.Kind + " " + oneLine(o.Reason)
	}
	return o.Kind
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "unknown"
	}
	return s
}

func declined(reason string, j *api.Job) outcome {
	return outcome{Kind: "declined", Exit: ExitDeclined, Reason: reason, Job: j}
}

func errOutcome(err error, j *api.Job) outcome {
	e := api.AsError(err)
	return outcome{Kind: "error", Exit: ExitUsage, Reason: e.Code + ": " + e.Message, Job: j}
}

// final maps a terminal job to an outcome.
func final(j api.Job) outcome {
	jp := &j
	switch j.State {
	case api.StatePassed, api.StateFailed:
		code := 0
		if j.ExitCode != nil {
			code = *j.ExitCode
		} else if j.State == api.StateFailed {
			code = 1
		}
		return outcome{Kind: "exit", Exit: code, Code: &code, Job: jp}
	case api.StateCancelled:
		return outcome{Kind: "cancelled", Exit: ExitCancelled, Reason: j.Reason, Job: jp}
	case api.StateWithdrawn:
		return declined("withdrawn", jp)
	case api.StateLost:
		return outcome{Kind: "lost", Exit: ExitLost, Reason: j.Reason, Job: jp}
	}
	r := j.Reason
	if r == "" {
		r = "job ended in state " + j.State
	}
	return outcome{Kind: "error", Exit: ExitUsage, Reason: r, Job: jp}
}

// followOpts control following a job. The hand-off fields only act while the job is queued.
type followOpts struct {
	Sink             io.Writer // log bytes (nil: discard)
	Handoff          bool
	ClaimTimeout     time.Duration
	RaceCmd          string
	DeclineOnRequeue bool
	OnStart          string
	Quiet            bool // no status lines on stderr
	Observe          bool // only watch: never withdraw or cancel the job (pitlane wait)
	// Joined: the submission joined someone else's identical job. A signal then only detaches
	// (result "error detached", exit 130); the shared job is never cancelled or withdrawn.
	Joined bool
}

func (a *App) status(o followOpts, format string, args ...any) {
	if !o.Quiet {
		fmt.Fprintf(a.Stderr, "pitlane: "+format+"\n", args...)
	}
}

// follow streams a job's log to o.Sink until the job is final, applying the hand-off rules, and
// returns the outcome. When ctx ends (a signal), the job is withdrawn if queued, else cancelled.
func (a *App) follow(ctx context.Context, c *client.Client, job api.Job, o followOpts) outcome {
	sink := o.Sink
	if sink == nil {
		sink = io.Discard
	}
	var (
		offset       int64
		firstAttempt = job.Attempt
		attempt      = job.Attempt
		state        = job.State
		sawRunning   = job.State == api.StateRunning
		queuedAt     = time.Now()
		nextRace     time.Time
		claimFired   bool
		started      bool
		hooks        sync.WaitGroup
		failures     int
	)
	defer hooks.Wait()
	tag := job.ID
	if job.Shards > 0 {
		tag += " (shard " + job.ShardLabel() + ")"
	}
	if job.CachedFrom != "" {
		a.status(o, "job %s cached from job %s: it passed with the same inputs, so it was not run again (--no-cache runs it)", tag, job.CachedFrom)
	}

	startHook := func(machine string) {
		if started || o.OnStart == "" {
			started = true
			return
		}
		started = true
		hooks.Add(1)
		go func() {
			defer hooks.Done()
			cmd := exec.CommandContext(ctx, "sh", "-c", o.OnStart)
			cmd.Env = append(os.Environ(), "PITLANE_JOB_ID="+job.ID, "PITLANE_MACHINE="+machine)
			cmd.Stdout, cmd.Stderr = a.Stderr, a.Stderr
			if err := cmd.Run(); err != nil && ctx.Err() == nil {
				a.status(o, "--on-start: %v", err)
			}
		}()
	}

	// withdraw tries to take the queued job back. done=false means a machine claimed it first.
	withdraw := func(reason string) (outcome, bool) {
		j, err := c.Withdraw(ctx, job.ID)
		switch {
		case err == nil:
			a.status(o, "withdrew job %s (%s)", job.ID, reason)
			return declined(reason, &j), true
		case api.IsCode(err, api.CodeNotQueued):
			a.status(o, "job %s was claimed before it could be withdrawn; following it", job.ID)
			return outcome{}, false
		case ctx.Err() != nil:
			return outcome{}, false // interrupted; handled by the loop
		}
		a.abandon(c, job.ID, state, o)
		return errOutcome(err, &job), true
	}

	for {
		if ctx.Err() != nil {
			return a.interrupt(c, job.ID, state, o)
		}
		wait := o.pollWait(a, state)
		ch, err := c.Log(ctx, job.ID, offset, wait.Milliseconds())
		if err != nil {
			if ctx.Err() != nil {
				return a.interrupt(c, job.ID, state, o)
			}
			if e := api.AsError(err); e.Code == api.CodeInternal && failures < a.RetryMax {
				failures++
				select {
				case <-time.After(a.RetryDelay):
				case <-ctx.Done():
				}
				continue
			}
			a.abandon(c, job.ID, state, o)
			return errOutcome(err, &job)
		}
		failures = 0
		if ch.State == "" { // no state headers: ask for the job
			if j, err := c.Job(ctx, job.ID); err == nil {
				ch.State, ch.Attempt, ch.Machine = j.State, j.Attempt, j.Machine
			}
		}
		if ch.Size >= 0 && ch.Size < offset {
			// the log restarted (a new attempt): read it again from the start
			offset = 0
			continue
		}
		if len(ch.Data) > 0 {
			if _, err := sink.Write(ch.Data); err != nil {
				a.status(o, "writing log: %v", err)
				sink = io.Discard
			}
			offset += int64(len(ch.Data))
		}
		if ch.State != "" && (ch.State != state || ch.Attempt != attempt) {
			switch ch.State {
			case api.StateRunning:
				a.status(o, "job %s running on %s (attempt %d)", tag, ch.Machine, ch.Attempt)
				sawRunning = true
				startHook(ch.Machine)
			case api.StateQueued:
				if sawRunning || ch.Attempt > firstAttempt {
					a.status(o, "job %s requeued (attempt %d)", tag, ch.Attempt)
					queuedAt, claimFired = time.Now(), false
					if o.DeclineOnRequeue {
						if res, done := withdraw("requeued"); done {
							return res
						}
					}
				}
			}
			state, attempt = ch.State, ch.Attempt
		}
		if api.Final(state) {
			if len(ch.Data) > 0 && (ch.Size < 0 || offset < ch.Size) {
				continue // drain the rest of the log
			}
			j, err := c.Job(context.WithoutCancel(ctx), job.ID)
			if err != nil {
				return errOutcome(err, &job)
			}
			if !started && (j.StartedAt != nil || j.Machine != "") {
				startHook(j.Machine) // it ran between two polls
			}
			return final(j)
		}
		if state == api.StateQueued && o.Handoff {
			now := time.Now()
			if o.ClaimTimeout > 0 && !claimFired && now.Sub(queuedAt) >= o.ClaimTimeout {
				claimFired = true
				if res, done := withdraw("claim_timeout"); done {
					return res
				}
				continue
			}
			if o.RaceCmd != "" && !now.Before(nextRace) {
				nextRace = now.Add(a.RaceInterval)
				cmd := exec.CommandContext(ctx, "sh", "-c", o.RaceCmd)
				cmd.Env = append(os.Environ(), "PITLANE_JOB_ID="+job.ID)
				cmd.Stdout, cmd.Stderr = a.Stderr, a.Stderr
				if cmd.Run() == nil && ctx.Err() == nil {
					if res, done := withdraw("race"); done {
						return res
					}
				}
			}
		}
	}
}

// pollWait is how long one log long-poll may block: short while queued with hand-off timers.
func (o followOpts) pollWait(a *App, state string) time.Duration {
	if state != api.StateQueued {
		return a.RunningPoll
	}
	w := a.QueuedPoll
	if o.RaceCmd != "" && a.RaceInterval < w {
		w = a.RaceInterval
	}
	if o.ClaimTimeout > 0 && o.ClaimTimeout < w {
		w = o.ClaimTimeout
	}
	if w <= 0 {
		w = 10 * time.Millisecond
	}
	return w
}

// interrupt withdraws (hand-off, queued) or cancels the job after a signal. A joined job belongs
// to someone else too: the signal only detaches from it.
func (a *App) interrupt(c *client.Client, id, state string, o followOpts) outcome {
	if o.Joined {
		a.status(o, "interrupted: detached from job %s, which this submission joined; it keeps running for its other submitters", id)
		return outcome{Kind: "error", Exit: ExitCancelled, Reason: "detached"}
	}
	if !o.Observe {
		a.stop(c, id, state, o, "interrupted")
	}
	return outcome{Kind: "cancelled", Exit: ExitCancelled, Reason: "interrupted"}
}

// abandon stops a job we are giving up on, so an `error` result never leaves it queued or running.
// A joined job is never stopped: others are waiting for it.
func (a *App) abandon(c *client.Client, id, state string, o followOpts) {
	if !o.Observe && !o.Joined && !api.Final(state) {
		a.stop(c, id, state, o, "client gave up")
	}
}

// stop withdraws the job if it is a queued hand-off job, else cancels it (fresh context: the
// caller's may be dead).
func (a *App) stop(c *client.Client, id, state string, o followOpts, why string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if o.Handoff && state == api.StateQueued {
		if _, err := c.Withdraw(ctx, id); err == nil {
			a.status(o, "%s: withdrew job %s", why, id)
			return
		}
	}
	if _, err := c.Cancel(ctx, id, why); err != nil {
		a.status(o, "%s: cancelling job %s failed: %v", why, id, err)
	} else {
		a.status(o, "%s: cancelled job %s", why, id)
	}
}

// writeResult writes the result line atomically: a unique temp file in the same directory,
// renamed over path, so concurrent writers never share a temp file.
func writeResult(path string, o outcome) error {
	if path == "" {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.WriteString(o.Line() + "\n")
	if err == nil {
		err = f.Chmod(0o644) // CreateTemp makes 0600; keep the result file readable as before
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// writeOutputs saves output files under dir, refusing names that leave it.
func writeOutputs(dir string, files map[string][]byte) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	var written []string
	for name, data := range files {
		clean := filepath.Clean(filepath.FromSlash(name))
		if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return written, fmt.Errorf("refusing output name %q", name)
		}
		p := filepath.Join(dir, clean)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return written, err
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return written, err
		}
		written = append(written, p)
	}
	return written, nil
}

var errDetachConflict = errors.New("--detach cannot be combined with hand-off flags, --log, --out-dir, --result-file or --on-start")
