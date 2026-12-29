package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

// shardsOf waits for the sharded submission and returns its group id and shard job ids.
func (s *submitCase) shardsOf(t *testing.T) (string, []string) {
	t.Helper()
	waitFor(t, "submit", func() bool { return len(s.f.CallsOf("jobs.submit")) > 0 && len(s.f.GroupJobs("g1")) > 0 })
	var ids []string
	for _, j := range s.f.GroupJobs("g1") {
		ids = append(ids, j.ID)
	}
	return "g1", ids
}

func (s *submitCase) submitShards(extra ...string) int {
	return s.submit(append([]string{"--shards", "3"}, extra...)...)
}

// Every shard passes: the group exits 0, the logs come behind their shard prefix, and the request
// asked for the shards.
func TestShardedSubmitPasses(t *testing.T) {
	s := newSubmit(t)
	go func() {
		_, ids := s.shardsOf(t)
		for i, id := range ids {
			s.f.Start(id, "m"+string(rune('1'+i)))
			s.f.AppendLog(id, "line from "+id+"\npartial")
		}
		time.Sleep(100 * time.Millisecond)
		for _, id := range ids {
			s.f.Finish(id, api.StatePassed, clienttest.Exit(0), "")
		}
	}()
	if code := s.submitShards(); code != 0 || s.result(t) != "exit 0" {
		t.Fatalf("code %d result %q stderr %s", code, s.result(t), s.ta.errb.String())
	}
	var req api.SubmitRequest
	json.Unmarshal(s.f.CallsOf("jobs.submit")[0].Body, &req)
	if req.Shards != 3 {
		t.Fatalf("request %+v", req)
	}
	b, _ := os.ReadFile(s.logFile)
	for i, id := range []string{"j2", "j3", "j4"} {
		prefix := "[" + string(rune('1'+i)) + "/3] "
		if !strings.Contains(string(b), prefix+"line from "+id+"\n") || !strings.Contains(string(b), prefix+"partial\n") {
			t.Fatalf("log of shard %d: %q", i+1, b)
		}
	}
	for _, want := range []string{"group g1 queued", "j2 (shard 1/3) running on m1", "group g1 passed: 3 of 3 shards passed"} {
		if !strings.Contains(s.ta.errb.String(), want) {
			t.Errorf("stderr lacks %q: %s", want, s.ta.errb.String())
		}
	}
}

// A failed shard fails the group with that shard's exit code; the queued shard is cancelled and
// the running one finishes, and its own result does not hide the failure.
func TestShardedSubmitFails(t *testing.T) {
	s := newSubmit(t)
	go func() {
		_, ids := s.shardsOf(t)
		s.f.Start(ids[0], "m1")
		s.f.Start(ids[1], "m2")
		time.Sleep(30 * time.Millisecond)
		s.f.Finish(ids[1], api.StateFailed, clienttest.Exit(7), "") // shard 3 is still queued: cancelled
		time.Sleep(30 * time.Millisecond)
		s.f.Finish(ids[0], api.StatePassed, clienttest.Exit(0), "")
	}()
	code := s.submitShards("--json")
	if code != 7 || s.result(t) != "exit 7" {
		t.Fatalf("code %d result %q stderr %s", code, s.result(t), s.ta.errb.String())
	}
	var out struct {
		Result  string     `json:"result"`
		Summary string     `json:"summary"`
		Group   *api.Group `json:"group"`
	}
	if err := json.Unmarshal(s.ta.out.b.Bytes(), &out); err != nil {
		t.Fatalf("json: %v: %s", err, s.ta.out.String())
	}
	if out.Result != "exit" || out.Group == nil || out.Group.State != api.StateFailed || out.Group.Counts[api.StateCancelled] != 1 ||
		out.Group.Counts[api.StatePassed] != 1 || !strings.Contains(out.Summary, "1 of 3 shards passed; shard 2/3 exited 7") {
		t.Fatalf("result: %+v", out)
	}
}

func TestGroupOutcomeExitCodes(t *testing.T) {
	zero, three := 0, 3
	exit := func(shard, code int) outcome {
		return outcome{Kind: "exit", Exit: code, Code: &code, Job: &api.Job{Shard: shard, Shards: 4}}
	}
	pass := outcome{Kind: "exit", Code: &zero}
	errored := outcome{Kind: "error", Exit: ExitUsage, Reason: "image: pull failed"}
	lost := outcome{Kind: "lost", Exit: ExitLost}
	cancelled := outcome{Kind: "cancelled", Exit: ExitCancelled}
	for _, c := range []struct {
		name string
		outs []outcome
		kind string
		exit int
	}{
		{"all pass", []outcome{pass, pass}, "exit", 0},
		{"a failure", []outcome{pass, exit(2, 5)}, "exit", 5},
		{"failure beats error, lost and cancelled", []outcome{cancelled, lost, errored, exit(4, three)}, "exit", 3},
		{"the first failure wins a tie", []outcome{exit(1, 9), exit(2, 5)}, "exit", 9},
		{"error beats lost", []outcome{lost, errored, pass}, "error", ExitUsage},
		{"lost", []outcome{pass, lost, cancelled}, "lost", ExitLost},
		{"all cancelled", []outcome{cancelled, cancelled}, "cancelled", ExitCancelled},
	} {
		got := groupOutcome(api.Group{ID: "g1", Shards: len(c.outs), State: api.StateFailed}, c.outs)
		if got.Kind != c.kind || got.Exit != c.exit {
			t.Errorf("%s: %s %d, want %s %d", c.name, got.Kind, got.Exit, c.kind, c.exit)
		}
	}
	if line := groupOutcome(api.Group{ID: "g1"}, []outcome{exit(1, 5)}).Line(); line != "exit 5" {
		t.Errorf("result line %q", line)
	}
}

// A signal cancels the group as a whole, not the shards one by one.
func TestShardedSubmitInterruptCancelsGroup(t *testing.T) {
	s := newSubmit(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, ids := s.shardsOf(t)
		s.f.Start(ids[0], "m1")
		time.Sleep(60 * time.Millisecond)
		cancel()
	}()
	code := s.ta.Run(ctx, []string{"submit", "--project", "p", "--scope", "full", "--commit", sha, "--shards", "3", "--result-file", s.resultFile, "--log", s.logFile})
	if code != ExitCancelled || s.result(t) != "cancelled" {
		t.Fatalf("code %d result %q", code, s.result(t))
	}
	if len(s.f.CallsOf("groups.cancel")) != 1 || len(s.f.CallsOf("jobs.cancel")) != 0 {
		t.Fatalf("calls: %d group cancels, %d job cancels", len(s.f.CallsOf("groups.cancel")), len(s.f.CallsOf("jobs.cancel")))
	}
}

func TestShardedDetach(t *testing.T) {
	s := newSubmit(t)
	if code := s.ta.run("submit", "--project", "p", "--scope", "full", "--commit", sha, "--shards", "2", "--detach"); code != 0 {
		t.Fatalf("code %d %s", code, s.ta.errb.String())
	}
	if strings.TrimSpace(s.ta.out.String()) != "g1" {
		t.Fatalf("detach prints the group: %q", s.ta.out.String())
	}
}

// wait, logs, job, outputs and cancel take a group id; wait never cancels it.
func TestGroupCommands(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	ta := newTestApp(t, f)
	g := f.AddGroup("p", "full", 2)
	ids := []string{f.GroupJobs(g)[0].ID, f.GroupJobs(g)[1].ID}
	f.Start(ids[0], "m1")
	f.AppendLog(ids[0], "one\n")
	f.AppendLog(ids[1], "two\n")
	f.SetOutputs(ids[1], map[string][]byte{"cov/a.txt": []byte("a")})

	if code := ta.run("job", g); code != 0 || !strings.Contains(ta.out.String(), "full (2 shards)") || !strings.Contains(ta.out.String(), "1/2") {
		t.Fatalf("job %d: %s", code, ta.out.String())
	}
	ta.out.b.Reset()
	if code := ta.run("logs", g); code != 0 || ta.out.String() != "[1/2] one\n[2/2] two\n" {
		t.Fatalf("logs %d: %q", code, ta.out.String())
	}
	ta.out.b.Reset()
	if code := ta.run("groups"); code != 0 || !strings.Contains(ta.out.String(), g) || !strings.Contains(ta.out.String(), "0/2 passed") {
		t.Fatalf("groups %d: %s", code, ta.out.String())
	}
	ta.out.b.Reset()
	dir := t.TempDir()
	if code := ta.run("outputs", g, "--out-dir", dir); code != 0 {
		t.Fatalf("outputs %d", code)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "shard-2", "cov", "a.txt")); err != nil || string(b) != "a" {
		t.Fatalf("outputs of shard 2: %q %v", b, err)
	}

	// wait exits with the group's result.
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.Finish(ids[0], api.StatePassed, clienttest.Exit(0), "")
		f.Finish(ids[1], api.StateFailed, clienttest.Exit(4), "")
	}()
	if code := ta.run("wait", g); code != 4 {
		t.Fatalf("wait %d: %s", code, ta.errb.String())
	}
	if len(f.CallsOf("groups.cancel")) != 0 {
		t.Fatal("wait cancelled the group")
	}

	if code := ta.run("retry", g, "--shard", "2"); code != 0 {
		t.Fatalf("retry %d: %s", code, ta.errb.String())
	}
	var rr api.RetryRequest
	json.Unmarshal(f.CallsOf("groups.retry")[0].Body, &rr)
	if rr.Shard != 2 {
		t.Fatalf("retry body %+v", rr)
	}
	if code := ta.run("retry", ids[0]); code != 0 || len(f.CallsOf("jobs.retry")) != 1 {
		t.Fatalf("retry of a job id: %d %s", code, ta.errb.String())
	}
	if code := ta.run("retry", ids[0], "--shard", "1"); code != ExitUsage {
		t.Fatalf("retry of a job id with --shard: %d", code)
	}
	if code := ta.run("cancel", g); code != 0 || len(f.CallsOf("groups.cancel")) != 1 || len(f.CallsOf("jobs.cancel")) != 0 {
		t.Fatalf("cancel %d", code)
	}
}

func TestShardWriterKeepsLinesWhole(t *testing.T) {
	var sb syncBuf
	var mu sync.Mutex
	a := &shardWriter{mu: &mu, sink: &sb, prefix: "[1/2] "}
	b := &shardWriter{mu: &mu, sink: &sb, prefix: "[2/2] "}
	a.Write([]byte("he"))
	b.Write([]byte("x\ny"))
	a.Write([]byte("llo\n"))
	a.flush()
	b.flush()
	if got := sb.String(); got != "[2/2] x\n[1/2] hello\n[2/2] y\n" {
		t.Fatalf("%q", got)
	}
}

// pitlane run --shards follows the group and exits with its result (a failed shard without an
// exit code gives 1).
func TestRunSharded(t *testing.T) {
	s := newSubmit(t)
	s.f.OnNegotiate = func(string, api.NegotiateRequest) api.NegotiateResult { return api.NegotiateResult{Present: true} }
	repo := s.ta.home
	gitRun(t, repo, "init", "-q")
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a"), 0o644)
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "init")
	go func() {
		_, ids := s.shardsOf(t)
		s.f.Start(ids[0], "m1")
		s.f.Start(ids[1], "m2")
		time.Sleep(60 * time.Millisecond)
		s.f.Finish(ids[0], api.StatePassed, clienttest.Exit(0), "")
		s.f.Finish(ids[1], api.StateFailed, nil, "")
	}()
	if code := s.ta.run("run", "--project", "p", "--scope", "full", "--shards", "2"); code != 1 {
		t.Fatalf("code %d stderr %s", code, s.ta.errb.String())
	}
	if !strings.Contains(s.ta.errb.String(), "shard 2/2") {
		t.Fatalf("stderr: %s", s.ta.errb.String())
	}
}
