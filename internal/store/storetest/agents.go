package storetest

import (
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func labels(kv ...string) sub {
	return func(s *store.Submission) {
		s.Request.Labels = map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			s.Request.Labels[kv[i]] = kv[i+1]
		}
	}
}

func onBranch(b, repo string) sub {
	return func(s *store.Submission) { s.Request.Branch, s.Request.Repo = b, repo }
}

// testAgents: jobs grouped by session, else agent, else token; old finished jobs drop out,
// active ones stay; branch and repo are stored and not part of the dedupe key.
func testAgents(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 8, "16GiB")
	// An old session whose jobs all finished long ago: not listed.
	old := e.submit("unit", labels("session", "s-old", "agent", "coder"))
	l := e.claim(m)
	e.must(e.s.Report(e.ctx, org, m, old.ID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	// A queued job from long ago stays listed: it is still active.
	stale := e.submit("unit", labels("agent", "reviewer"), by("bot"))
	e.clock.Advance(48 * time.Hour)

	a1 := e.submit("unit", labels("session", "s1", "agent", "coder", "session_title", "VAT export", "model", "model-a",
		"link", "https://agents.example.com/s1"), onBranch("feature/vat", "git.example.com/example-org/app"), prio(5))
	if a1.Branch != "feature/vat" || a1.Repo != "git.example.com/example-org/app" {
		t.Fatalf("branch and repo: %+v", a1)
	}
	if l = e.claim(m); l.JobID != a1.ID {
		t.Fatalf("claimed %s", l.JobID)
	}
	e.must(e.s.Report(e.ctx, org, m, a1.ID, l.LeaseID, api.Report{State: api.StateFailed, ExitCode: new(int)}))
	e.clock.Advance(time.Minute)
	a2 := e.submit("unit", labels("session", "s1", "agent", "coder"), onBranch("feature/vat", ""), prio(5))
	if l := e.claim(m); l.JobID != a2.ID {
		t.Fatalf("claimed %s", l.JobID)
	}
	e.clock.Advance(time.Minute)
	tok := e.submit("unit", by("carol"))
	// Same commit and scope from another branch joins: the job keeps its first branch.
	again, err := e.submitErr("unit", onCommit(tok.Commit), by("carol"), onBranch("other", "x/y"))
	e.must(err)
	if !again.Joined || again.Job.Branch != "" {
		t.Fatalf("joined %+v", again)
	}

	got, err := e.s.Agents(e.ctx, org, e.clock.Now().Add(-24*time.Hour))
	e.must(err)
	keys := map[string]api.AgentSession{}
	for _, g := range got {
		keys[g.Key] = g
	}
	if len(got) != 3 || got[0].Key != "token:carol" {
		t.Fatalf("sessions %+v", got)
	}
	s1 := keys["session:s1"]
	if s1.Agent != "coder" || s1.SessionTitle != "VAT export" || s1.Model != "model-a" || s1.Link != "https://agents.example.com/s1" ||
		s1.Token != "alice" || s1.Branch != "feature/vat" || s1.Failed != 1 || len(s1.Jobs) != 2 || s1.Jobs[0].ID != a2.ID ||
		s1.Current == nil || s1.Current.ID != a2.ID || s1.Running != 1 {
		t.Fatalf("s1 %+v", s1)
	}
	if r := keys["agent:reviewer"]; r.Token != "bot" || r.Current == nil || r.Current.ID != stale.ID || r.Queued != 1 || len(r.Jobs) != 1 {
		t.Fatalf("reviewer %+v", r)
	}
	if _, ok := keys["session:s-old"]; ok {
		t.Fatal("a session idle for 48h is listed")
	}
}
