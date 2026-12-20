package report

import (
	"fmt"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// ExcerptLines is how many log lines a digest quotes for a job that did not pass.
const ExcerptLines = 40

// Digest is a job's result as a coding agent needs it: what happened, which tests failed where,
// and the log lines around the first error, instead of the whole job record and log.
type Digest struct {
	Job            string     `json:"job"`
	Project        string     `json:"project"`
	Scope          string     `json:"scope"`
	Shard          string     `json:"shard,omitempty"` // "2/4" for a shard job
	Commit         string     `json:"commit"`          // short
	State          string     `json:"state"`
	ExitCode       *int       `json:"exit_code,omitempty"`
	Reason         string     `json:"reason,omitempty"`
	Machine        string     `json:"machine,omitempty"`
	Duration       string     `json:"duration,omitempty"`
	CachedFrom     string     `json:"cached_from,omitempty"`
	Flaky          bool       `json:"flaky,omitempty"`
	WaitReason     string     `json:"wait_reason,omitempty"`
	EstimatedStart *time.Time `json:"estimated_start,omitempty"`
	Failures       []Failure  `json:"failures,omitempty"`
	MoreFailures   int        `json:"more_failures,omitempty"` // failures left out past FailuresMax
	LogExcerpt     string     `json:"log_excerpt,omitempty"`
	// Joined: the submission joined an identical active job; Superseded: the older queued jobs it
	// replaced. Set by the caller that submitted.
	Joined     bool     `json:"joined,omitempty"`
	Superseded []string `json:"superseded,omitempty"`
	// Advice says what the result means for the agent; Next what to call to go on.
	Advice string `json:"advice,omitempty"`
	Next   string `json:"next,omitempty"`
}

// GroupDigest is a sharded run's result: one digest per shard.
type GroupDigest struct {
	Group      string   `json:"group"`
	Project    string   `json:"project"`
	Scope      string   `json:"scope"`
	Commit     string   `json:"commit"`
	State      string   `json:"state"`
	Summary    string   `json:"summary"`
	Shards     []Digest `json:"shards"`
	Joined     bool     `json:"joined,omitempty"`
	Superseded []string `json:"superseded,omitempty"`
	Next       string   `json:"next,omitempty"`
}

// Summary says how a group's shards fared, e.g. "2 of 3 shards passed (1 cached)".
func Summary(g api.Group) string {
	s := fmt.Sprintf("%d of %d shards passed", g.Counts[api.StatePassed], g.Shards)
	if g.Cached > 0 {
		s += fmt.Sprintf(" (%d cached from earlier jobs with the same inputs)", g.Cached)
	}
	return s
}

// GroupText renders a group digest: its summary, then each shard that did not pass in full and
// one line for each that did.
func GroupText(g GroupDigest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s/%s @ %s: %s, %s\n", g.Group, g.Project, g.Scope, g.Commit, g.State, g.Summary)
	for _, d := range g.Shards {
		d.Next = ""
		if d.State == api.StatePassed {
			fmt.Fprintf(&b, "  shard %s %s: passed\n", d.Shard, d.Job)
			continue
		}
		for _, l := range strings.Split(strings.TrimRight(Text(d), "\n"), "\n") {
			b.WriteString("  " + l + "\n")
		}
	}
	if g.Next != "" {
		b.WriteString("next: " + g.Next + "\n")
	}
	return b.String()
}

// NeedsDetail reports whether a digest of j quotes failures and log: j ended without passing.
func NeedsDetail(j api.Job) bool { return api.Final(j.State) && j.State != api.StatePassed }

// Build makes the digest of j from its outputs and log (both only read when NeedsDetail).
func Build(j api.Job, outputs map[string][]byte, log []byte) Digest {
	d := Digest{Job: j.ID, Project: j.Project, Scope: j.Scope, Commit: j.Commit[:min(12, len(j.Commit))], State: j.State,
		ExitCode: j.ExitCode, Machine: j.Machine, CachedFrom: j.CachedFrom, Flaky: j.Flaky}
	if j.Shards > 0 {
		d.Shard = j.ShardLabel()
	}
	if j.State != api.StatePassed || j.CachedFrom == "" {
		d.Reason = j.Reason
	}
	if j.StartedAt != nil && j.FinishedAt != nil {
		d.Duration = j.FinishedAt.Sub(*j.StartedAt).Round(time.Second).String()
	}
	if j.State == api.StateQueued {
		d.WaitReason, d.EstimatedStart = j.WaitReason, j.EstimatedStart
	}
	if NeedsDetail(j) {
		fs := Files(outputs)
		if len(fs) == 0 {
			fs = Log(log)
		}
		if len(fs) > FailuresMax {
			d.MoreFailures = len(fs) - FailuresMax
			fs = fs[:FailuresMax]
		}
		d.Failures = fs
		d.LogExcerpt = Excerpt(log, ExcerptLines)
	}
	d.Advice = advice(j, len(d.Failures))
	return d
}

func advice(j api.Job, failures int) string {
	switch j.State {
	case api.StatePassed:
		if j.CachedFrom != "" && j.Flaky {
			return "passed from the cache of job " + j.CachedFrom + ", but these inputs also failed once: flaky. no_cache runs it again"
		}
		if j.CachedFrom != "" {
			return "passed: job " + j.CachedFrom + " passed with exactly these inputs, so this one was not run again (no_cache forces a run)"
		}
		if j.Flaky {
			return "passed, but the same inputs also failed: the suite is flaky here"
		}
		return "passed"
	case api.StateFailed:
		if j.Flaky {
			return "failed, but the same inputs also passed: likely a flaky test, not your change. Fix the flake or run again with no_cache"
		}
		if failures == 0 {
			return "failed; no test report was found (write JUnit XML, go test -json or TAP to $PITLANE_OUT for exact failures): read log_excerpt"
		}
		return "failed: fix the failures listed, then run again"
	case api.StateError, api.StateLost:
		return "an infrastructure problem, not a test failure: retry once at most, then report it"
	case api.StateCancelled:
		if strings.HasPrefix(j.Reason, "superseded by ") {
			return "superseded by a newer run of the same scope: follow that one"
		}
		return "cancelled"
	case api.StateQueued, api.StateRunning:
		return "not finished yet"
	}
	return ""
}

// Text renders d for a terminal: a few lines a person or an agent reads at a glance.
func Text(d Digest) string {
	var b strings.Builder
	head := d.State
	if d.ExitCode != nil && d.State != api.StatePassed {
		head += fmt.Sprintf(" (exit %d)", *d.ExitCode)
	}
	shard := ""
	if d.Shard != "" {
		shard = " shard " + d.Shard
	}
	fmt.Fprintf(&b, "%s %s/%s%s @ %s: %s", d.Job, d.Project, d.Scope, shard, d.Commit, head)
	if d.Duration != "" {
		fmt.Fprintf(&b, " in %s", d.Duration)
	}
	if d.Machine != "" {
		fmt.Fprintf(&b, " on %s", d.Machine)
	}
	b.WriteString("\n")
	for _, f := range d.Failures {
		b.WriteString("  FAIL " + f.Test)
		if f.File != "" {
			b.WriteString("  " + f.File)
			if f.Line > 0 {
				fmt.Fprintf(&b, ":%d", f.Line)
			}
		}
		b.WriteString("\n")
		if f.Message != "" {
			for _, l := range strings.Split(f.Message, "\n") {
				b.WriteString("       " + l + "\n")
			}
		}
	}
	if d.MoreFailures > 0 {
		fmt.Fprintf(&b, "  … and %d more failures\n", d.MoreFailures)
	}
	if d.LogExcerpt != "" {
		b.WriteString("log excerpt:\n")
		for _, l := range strings.Split(d.LogExcerpt, "\n") {
			b.WriteString("  | " + l + "\n")
		}
	}
	if d.Advice != "" {
		b.WriteString(d.Advice + "\n")
	}
	if d.Next != "" {
		b.WriteString("next: " + d.Next + "\n")
	}
	return b.String()
}
