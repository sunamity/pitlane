package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

var sha = strings.Repeat("ab", 20)

type submitCase struct {
	ta         *testApp
	f          *clienttest.Fake
	resultFile string
	logFile    string
}

func newSubmit(t *testing.T) *submitCase {
	f := clienttest.New()
	t.Cleanup(f.Close)
	ta := newTestApp(t, f)
	dir := t.TempDir()
	return &submitCase{ta: ta, f: f, resultFile: filepath.Join(dir, "result"), logFile: filepath.Join(dir, "log")}
}

func (s *submitCase) submit(extra ...string) int {
	args := append([]string{"submit", "--project", "p", "--scope", "full", "--commit", sha,
		"--result-file", s.resultFile, "--log", s.logFile}, extra...)
	return s.ta.run(args...)
}

func (s *submitCase) result(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(s.resultFile)
	if err != nil {
		t.Fatalf("result file: %v (stderr: %s)", err, s.ta.errb.String())
	}
	if strings.Count(string(b), "\n") != 1 {
		t.Fatalf("result file must be one line: %q", b)
	}
	return strings.TrimSpace(string(b))
}

func TestSubmitClaimTimeoutDeclines(t *testing.T) {
	s := newSubmit(t)
	code := s.submit("--claim-timeout", "150ms")
	if code != ExitDeclined || s.result(t) != "declined claim_timeout" {
		t.Fatalf("code %d result %q", code, s.result(t))
	}
	if s.f.Get("j1").State != api.StateWithdrawn {
		t.Fatalf("state %s", s.f.Get("j1").State)
	}
	var req api.SubmitRequest
	json.Unmarshal(s.f.CallsOf("jobs.submit")[0].Body, &req)
	if !req.Handoff || req.IfIdle || req.Commit != sha {
		t.Fatalf("request %+v", req)
	}
}

func TestSubmitRaceCmdWithdraws(t *testing.T) {
	s := newSubmit(t)
	flag := filepath.Join(t.TempDir(), "free")
	go func() {
		time.Sleep(100 * time.Millisecond)
		os.WriteFile(flag, nil, 0o644)
	}()
	code := s.submit("--race-cmd", "test -f '"+flag+"'")
	if code != ExitDeclined || s.result(t) != "declined race" {
		t.Fatalf("code %d result %q", code, s.result(t))
	}
}

func TestSubmitWithdrawLosesRace(t *testing.T) {
	s := newSubmit(t)
	s.f.OnWithdraw = func(j *api.Job) *api.Error {
		// a machine claimed it a moment before the withdraw arrived
		if j.State == api.StateQueued {
			now := time.Now()
			j.State, j.Machine, j.Attempt, j.StartedAt = api.StateRunning, "m1", 1, &now
			go func() {
				time.Sleep(50 * time.Millisecond)
				s.f.AppendLog(j.ID, "remote output\n")
				s.f.Finish(j.ID, api.StatePassed, clienttest.Exit(0), "")
			}()
		}
		return api.E(api.CodeNotQueued, "jobs.wait", "job is running")
	}
	code := s.submit("--claim-timeout", "50ms")
	if code != 0 || s.result(t) != "exit 0" {
		t.Fatalf("code %d result %q stderr %s", code, s.result(t), s.ta.errb.String())
	}
	if b, _ := os.ReadFile(s.logFile); string(b) != "remote output\n" {
		t.Fatalf("log %q", b)
	}
	if n := len(s.f.CallsOf("jobs.withdraw")); n != 1 {
		t.Fatalf("withdraw called %d times", n)
	}
}

func TestSubmitDeclineOnRequeue(t *testing.T) {
	s := newSubmit(t)
	go func() {
		waitFor(t, "submit", hasJob(s.f, "j1"))
		s.f.Start("j1", "m1")
		s.f.AppendLog("j1", "partial\n")
		time.Sleep(60 * time.Millisecond)
		s.f.Requeue("j1")
	}()
	code := s.submit("--decline-on-requeue")
	if code != ExitDeclined || s.result(t) != "declined requeued" {
		t.Fatalf("code %d result %q stderr %s", code, s.result(t), s.ta.errb.String())
	}
}

func TestSubmitRequeueDetectedByAttempt(t *testing.T) {
	// the follower never sees "running": the attempt counter alone reveals the requeue
	s := newSubmit(t)
	go func() {
		waitFor(t, "submit", hasJob(s.f, "j1"))
		time.Sleep(30 * time.Millisecond)
		s.f.Start("j1", "m1")
		s.f.Requeue("j1")
	}()
	code := s.submit("--decline-on-requeue")
	if code != ExitDeclined || s.result(t) != "declined requeued" {
		t.Fatalf("code %d result %q", code, s.result(t))
	}
}

func TestSubmitExit3IsNotDeclined(t *testing.T) {
	s := newSubmit(t)
	s.f.SetOutputs("j1", map[string][]byte{"report.xml": []byte("<r/>"), "sub/x.txt": []byte("x")})
	go func() {
		waitFor(t, "submit", hasJob(s.f, "j1"))
		s.f.Start("j1", "m1")
		s.f.AppendLog("j1", "line 1\n")
		time.Sleep(30 * time.Millisecond)
		s.f.AppendLog("j1", "line 2\n")
		s.f.Finish("j1", api.StateFailed, clienttest.Exit(3), "")
	}()
	out := t.TempDir()
	code := s.submit("--handoff", "--out-dir", out)
	if code != 3 || s.result(t) != "exit 3" {
		t.Fatalf("code %d result %q", code, s.result(t))
	}
	if b, _ := os.ReadFile(s.logFile); string(b) != "line 1\nline 2\n" {
		t.Fatalf("log %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "sub", "x.txt")); string(b) != "x" {
		t.Fatalf("output %q", b)
	}
}

func TestSubmitIfIdleRefused(t *testing.T) {
	s := newSubmit(t)
	s.f.OnSubmit = func(r api.SubmitRequest, j *api.Job) *api.Error {
		if !r.IfIdle || !r.Handoff {
			t.Errorf("request %+v", r)
		}
		return api.E(api.CodeNoIdleMachine, "", "no idle machine")
	}
	if code := s.submit("--if-idle"); code != ExitDeclined || s.result(t) != "declined no_idle_machine" {
		t.Fatalf("code %d result %q", code, s.result(t))
	}
}

func TestSubmitFinalStates(t *testing.T) {
	for _, tc := range []struct {
		state  string
		exit   *int
		code   int
		result string
	}{
		{api.StateLost, nil, ExitLost, "lost"},
		{api.StateCancelled, nil, ExitCancelled, "cancelled"},
		{api.StateError, nil, ExitUsage, "error image pull failed"},
		{api.StateFailed, nil, 1, "exit 1"},
		{api.StateFailed, clienttest.Exit(124), 124, "exit 124"},
		{api.StatePassed, nil, 0, "exit 0"},
	} {
		t.Run(tc.state+tc.result, func(t *testing.T) {
			s := newSubmit(t)
			go func() {
				waitFor(t, "submit", hasJob(s.f, "j1"))
				s.f.Start("j1", "m1")
				reason := ""
				if tc.state == api.StateError {
					reason = "image pull\nfailed"
				}
				s.f.Finish("j1", tc.state, tc.exit, reason)
			}()
			if code := s.submit(); code != tc.code || s.result(t) != tc.result {
				t.Fatalf("code %d result %q", code, s.result(t))
			}
		})
	}
}

func TestSubmitErrorsWriteResult(t *testing.T) {
	s := newSubmit(t)
	s.f.Errors["git.negotiate"] = api.E(api.CodeUnknownProject, "projects.list", "no project p")
	if code := s.submit(); code != ExitUsage || !strings.HasPrefix(s.result(t), "error unknown_project:") {
		t.Fatalf("code %d result %q", code, s.result(t))
	}
	// usage errors after flag parsing still replace the result line
	s2 := newSubmit(t)
	os.WriteFile(s2.resultFile, []byte("exit 0\n"), 0o644)
	if code := s2.ta.run("submit", "--project", "p", "--result-file", s2.resultFile); code != ExitUsage || !strings.HasPrefix(s2.result(t), "error usage: --project and --scope") {
		t.Fatalf("code %d result %q", code, s2.result(t))
	}
}

func TestSubmitWithdrawFailureStopsJob(t *testing.T) {
	s := newSubmit(t)
	s.f.Errors["jobs.withdraw"] = &api.Error{Code: api.CodeInternal, Message: "boom", Status: 500}
	code := s.submit("--claim-timeout", "50ms")
	if code != ExitUsage || !strings.HasPrefix(s.result(t), "error internal: boom") {
		t.Fatalf("code %d result %q", code, s.result(t))
	}
	if st := s.f.Get("j1").State; st != api.StateCancelled {
		t.Fatalf("job left %s", st)
	}
}

func TestWaitLogInterruptDoesNotCancel(t *testing.T) {
	s := newSubmit(t)
	id := s.f.AddJob(api.Job{Project: "p", State: api.StateRunning, Machine: "m1"})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(60 * time.Millisecond); cancel() }()
	if code := s.ta.Run(ctx, []string{"wait", id, "--log", s.logFile}); code != ExitCancelled {
		t.Fatal(code)
	}
	if len(s.f.CallsOf("jobs.cancel")) != 0 || len(s.f.CallsOf("jobs.withdraw")) != 0 {
		t.Fatal("wait touched the job")
	}
}

func TestSubmitOnStartWhenRunMissed(t *testing.T) {
	s := newSubmit(t)
	marker := filepath.Join(t.TempDir(), "started")
	s.f.OnSubmit = func(r api.SubmitRequest, j *api.Job) *api.Error {
		go func() { // starts and ends between two polls
			waitFor(t, "submit", hasJob(s.f, "j1"))
			s.f.StartAndFinish("j1", "m9", api.StatePassed, clienttest.Exit(0))
		}()
		return nil
	}
	code := s.submit("--on-start", `echo "$PITLANE_MACHINE" > '`+marker+`'`)
	if code != 0 {
		t.Fatalf("code %d", code)
	}
	if b, _ := os.ReadFile(marker); string(b) != "m9\n" {
		t.Fatalf("on-start: %q", b)
	}
}

func TestSubmitInterruptWithdrawsQueued(t *testing.T) {
	s := newSubmit(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		waitFor(t, "submit", hasJob(s.f, "j1"))
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	code := s.ta.Run(ctx, []string{"submit", "--project", "p", "--scope", "full", "--commit", sha, "--handoff", "--result-file", s.resultFile})
	if code != ExitCancelled || s.result(t) != "cancelled" {
		t.Fatalf("code %d result %q", code, s.result(t))
	}
	if s.f.Get("j1").State != api.StateWithdrawn || len(s.f.CallsOf("jobs.cancel")) != 0 {
		t.Fatalf("state %s", s.f.Get("j1").State)
	}
}

func TestSubmitInterruptCancelsRunning(t *testing.T) {
	s := newSubmit(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		waitFor(t, "submit", hasJob(s.f, "j1"))
		s.f.Start("j1", "m1")
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	code := s.ta.Run(ctx, []string{"submit", "--project", "p", "--scope", "full", "--commit", sha, "--handoff", "--result-file", s.resultFile, "--log", s.logFile})
	if code != ExitCancelled || s.result(t) != "cancelled" {
		t.Fatalf("code %d result %q", code, s.result(t))
	}
	if len(s.f.CallsOf("jobs.cancel")) != 1 || len(s.f.CallsOf("jobs.withdraw")) != 0 {
		t.Fatal("expected one cancel and no withdraw")
	}
}

func TestSubmitOnStartOnce(t *testing.T) {
	s := newSubmit(t)
	marker := filepath.Join(t.TempDir(), "started")
	go func() {
		waitFor(t, "submit", hasJob(s.f, "j1"))
		s.f.Start("j1", "m1")
		waitFor(t, "on-start", func() bool { b, _ := os.ReadFile(marker); return len(b) > 0 })
		s.f.Requeue("j1")
		time.Sleep(50 * time.Millisecond)
		s.f.Start("j1", "m2")
		time.Sleep(50 * time.Millisecond)
		s.f.Finish("j1", api.StatePassed, clienttest.Exit(0), "")
	}()
	code := s.submit("--on-start", `echo "$PITLANE_JOB_ID $PITLANE_MACHINE" >> '`+marker+`'`)
	if code != 0 {
		t.Fatalf("code %d stderr %s", code, s.ta.errb.String())
	}
	if b, _ := os.ReadFile(marker); string(b) != "j1 m1\n" {
		t.Fatalf("on-start ran: %q", b)
	}
}

func TestSubmitJSONAndDetach(t *testing.T) {
	s := newSubmit(t)
	if code := s.ta.run("submit", "--project", "p", "--scope", "s", "--commit", sha, "--detach"); code != 0 {
		t.Fatal(code)
	}
	if strings.TrimSpace(s.ta.out.String()) != "j1" {
		t.Fatalf("stdout %q", s.ta.out.String())
	}
	if code := s.ta.run("submit", "--project", "p", "--scope", "s", "--commit", sha, "--detach", "--handoff"); code != ExitUsage {
		t.Fatal("detach + handoff accepted")
	}
	s2 := newSubmit(t)
	go func() {
		waitFor(t, "submit", hasJob(s2.f, "j1"))
		s2.f.Start("j1", "m1")
		s2.f.AppendLog("j1", "log-bytes\n")
		s2.f.Finish("j1", api.StatePassed, clienttest.Exit(0), "")
	}()
	if code := s2.ta.run("submit", "--project", "p", "--scope", "s", "--commit", sha, "--json"); code != 0 {
		t.Fatal(code)
	}
	var out struct {
		Result string `json:"result"`
		Exit   int    `json:"exit"`
		Job    api.Job
	}
	if err := json.Unmarshal([]byte(s2.ta.out.String()), &out); err != nil || out.Result != "exit" || out.Job.ID != "j1" {
		t.Fatalf("%v %q", err, s2.ta.out.String())
	}
	if !strings.Contains(s2.ta.errb.String(), "log-bytes") {
		t.Fatal("with --json the log goes to stderr")
	}
}

func TestEnvFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "env")
	os.WriteFile(p, []byte("# c\nA=1\nexport B=\"two words\"\n\nC='x=y'\n"), 0o600)
	m := map[string]string{}
	if err := parseEnvFile(p, m); err != nil || m["A"] != "1" || m["B"] != "two words" || m["C"] != "x=y" {
		t.Fatalf("%v %v", m, err)
	}
	os.WriteFile(p, []byte("bad line\n"), 0o600)
	if err := parseEnvFile(p, m); err == nil {
		t.Fatal("bad line accepted")
	}
}

func TestWriteOutputsConfined(t *testing.T) {
	dir := t.TempDir()
	for _, bad := range []string{"../x", "/etc/x", "a/../../x", ".."} {
		if _, err := writeOutputs(dir, map[string][]byte{bad: nil}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := writeOutputs(dir, map[string][]byte{"a/./b": []byte("1")}); err != nil {
		t.Fatal(err)
	}
}

// A submission that joined someone else's job only detaches on a signal: the shared job is never
// cancelled or withdrawn, and the result says so.
func TestSubmitInterruptJoinedDetaches(t *testing.T) {
	for _, running := range []bool{false, true} {
		s := newSubmit(t)
		state := api.StateQueued
		if running {
			state = api.StateRunning
		}
		other := s.f.AddJob(api.Job{Project: "p", Scope: "full", Commit: sha, State: state, Machine: "m1"})
		s.f.Join = other
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			waitFor(t, "submit", func() bool { return len(s.f.CallsOf("jobs.submit")) > 0 })
			time.Sleep(60 * time.Millisecond)
			cancel()
		}()
		code := s.ta.Run(ctx, []string{"submit", "--project", "p", "--scope", "full", "--commit", sha,
			"--result-file", s.resultFile, "--log", s.logFile})
		if code != ExitCancelled || s.result(t) != "error detached" {
			t.Fatalf("running=%v: code %d result %q", running, code, s.result(t))
		}
		if len(s.f.CallsOf("jobs.cancel")) != 0 || len(s.f.CallsOf("jobs.withdraw")) != 0 || s.f.Get(other).State != state {
			t.Fatalf("running=%v: the joined job was touched: %s", running, s.f.Get(other).State)
		}
	}
}

// pitlane run joins the same way.
func TestRunInterruptJoinedDetaches(t *testing.T) {
	s := newSubmit(t)
	other := s.f.AddJob(api.Job{Project: "p", Scope: "full", Commit: sha, State: api.StateRunning, Machine: "m1"})
	s.f.Join = other
	s.f.OnNegotiate = func(string, api.NegotiateRequest) api.NegotiateResult { return api.NegotiateResult{Present: true} }
	repo := s.ta.home // the app's work dir
	gitRun(t, repo, "init", "-q")
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a"), 0o644)
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "init")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		waitFor(t, "submit", func() bool { return len(s.f.CallsOf("jobs.submit")) > 0 })
		time.Sleep(60 * time.Millisecond)
		cancel()
	}()
	if code := s.ta.Run(ctx, []string{"run", "--project", "p", "--scope", "full"}); code != ExitCancelled {
		t.Fatalf("code %d stderr %s", code, s.ta.errb.String())
	}
	if len(s.f.CallsOf("jobs.cancel")) != 0 || s.f.Get(other).State != api.StateRunning {
		t.Fatal("pitlane run cancelled a job it had joined")
	}
}

func TestWriteResultAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "result")
	os.WriteFile(path+".tmp", []byte("someone else's temp file\n"), 0o600)
	code := 3
	if err := writeResult(path, outcome{Kind: "exit", Code: &code}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	fi, _ := os.Stat(path)
	if string(b) != "exit 3\n" || fi.Mode().Perm() != 0o644 {
		t.Fatalf("result %q mode %v", b, fi.Mode().Perm())
	}
	if other, _ := os.ReadFile(path + ".tmp"); string(other) != "someone else's temp file\n" {
		t.Fatal("writeResult used the fixed .tmp name")
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 {
		t.Fatalf("temp files left: %d entries", len(ents))
	}
}

// --title and --description(-file) go into the submit request; a description file of "-" is stdin.
func TestSubmitTitleAndDescription(t *testing.T) {
	s := newSubmit(t)
	file := filepath.Join(t.TempDir(), "desc.md")
	os.WriteFile(file, []byte("Adds **VAT** export.\n"), 0o600)
	if code := s.ta.run("submit", "--project", "p", "--scope", "s", "--commit", sha, "--detach",
		"--title", "Add VAT export", "--description-file", file); code != 0 {
		t.Fatalf("code %d: %s", code, s.ta.errb.String())
	}
	var req api.SubmitRequest
	json.Unmarshal(s.f.CallsOf("jobs.submit")[0].Body, &req)
	if req.Title != "Add VAT export" || req.Description != "Adds **VAT** export.\n" {
		t.Fatalf("request %+v", req)
	}

	s2 := newSubmit(t)
	s2.ta.App.Stdin = strings.NewReader("from stdin")
	if code := s2.ta.run("submit", "--project", "p", "--scope", "s", "--commit", sha, "--detach", "--description-file", "-"); code != 0 {
		t.Fatalf("code %d: %s", code, s2.ta.errb.String())
	}
	req = api.SubmitRequest{}
	json.Unmarshal(s2.f.CallsOf("jobs.submit")[0].Body, &req)
	if req.Description != "from stdin" || req.Title != "" {
		t.Fatalf("request %+v", req)
	}
	if code := s2.ta.run("submit", "--project", "p", "--scope", "s", "--commit", sha, "--detach",
		"--description", "x", "--description-file", file); code != ExitUsage {
		t.Fatalf("both description flags: code %d", code)
	}
}

func TestSubmitCacheHitAndBypass(t *testing.T) {
	s := newSubmit(t)
	var noCache []bool
	s.f.OnSubmit = func(r api.SubmitRequest, j *api.Job) *api.Error {
		noCache = append(noCache, r.NoCache)
		if !r.NoCache {
			j.State, j.ExitCode, j.CachedFrom = api.StatePassed, clienttest.Exit(0), "j0"
			now := time.Now()
			j.FinishedAt = &now
		}
		return nil
	}
	if code := s.submit(); code != 0 || s.result(t) != "exit 0" {
		t.Fatalf("hit: code %d result %q", code, s.result(t))
	}
	if !strings.Contains(s.ta.errb.String(), "cached from job j0") {
		t.Fatalf("stderr: %s", s.ta.errb.String())
	}
	go func() {
		waitFor(t, "submit", hasJob(s.f, "j2"))
		s.f.StartAndFinish("j2", "m1", api.StatePassed, nil)
	}()
	if code := s.submit("--no-cache"); code != 0 || len(noCache) != 2 || noCache[0] || !noCache[1] {
		t.Fatalf("bypass: code %d, no_cache %v", code, noCache)
	}
}
