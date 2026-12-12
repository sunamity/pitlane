package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

func TestPublicAndAuth(t *testing.T) {
	h := newHarness(t)
	resp, body := h.do("GET", "/healthz", "garbage", nil)
	if resp.StatusCode != 200 || string(body) != "ok\n" {
		t.Fatalf("health: %d %q", resp.StatusCode, body)
	}
	var schema struct {
		Ops        []schemaOp `json:"ops"`
		EventTypes []string   `json:"event_types"`
		ErrorCodes []string   `json:"error_codes"`
	}
	h.call("GET", "/v1/schema", "", nil, &schema)
	if len(schema.Ops) != len(api.Ops) || !slices.Contains(schema.ErrorCodes, api.CodeStaleLease) || !slices.Contains(schema.EventTypes, api.EvJobFinished) {
		t.Fatalf("schema: %+v", schema)
	}

	h.fail("GET", "/v1/jobs", "", nil, api.CodeUnauthorized)
	h.fail("GET", "/v1/jobs", "not-a-token", nil, api.CodeUnauthorized)
	dev := h.token("dev", "submit")
	h.fail("POST", "/v1/projects/demo/apply", dev, api.ApplyRequest{}, api.CodeForbidden)
	h.fail("POST", "/v1/machine/lease", dev, api.LeaseRequest{}, api.CodeForbidden)
	h.fail("POST", "/v1/machine/lease", h.admin, api.LeaseRequest{}, api.CodeForbidden)
	h.fail("GET", "/v1/nope", dev, nil, api.CodeNotFound)
	h.fail("POST", "/v1/tokens", h.admin, api.TokenRequest{Name: "m", Scopes: []string{"machine"}}, api.CodeBadRequest)
	h.fail("POST", "/v1/jobs", dev, []byte("{not json"), api.CodeBadRequest)

	var toks []map[string]any
	h.call("GET", "/v1/tokens", h.admin, nil, &toks)
	if len(toks) != 2 {
		t.Fatalf("tokens: %v", toks)
	}
	for _, tok := range toks {
		if _, ok := tok["token"]; ok {
			t.Fatalf("tokens.list leaked a secret: %v", tok)
		}
	}
	h.call("DELETE", "/v1/tokens/dev", h.admin, nil, nil)
	h.fail("GET", "/v1/jobs", dev, nil, api.CodeUnauthorized)

	// read sees what submit sees and changes nothing.
	viewer := h.token("viewer", "read")
	for _, p := range []string{"/v1/jobs", "/v1/agents", "/v1/machines", "/v1/projects", "/v1/settings", "/v1/profiles", "/v1/events/list", "/v1/doctor"} {
		h.call("GET", p, viewer, nil, &json.RawMessage{})
	}
	h.fail("POST", "/v1/jobs", viewer, api.SubmitRequest{Project: "demo", Scope: "unit"}, api.CodeForbidden)
	h.fail("POST", "/v1/projects/demo/git/negotiate", viewer, api.NegotiateRequest{}, api.CodeForbidden)
	h.fail("POST", "/v1/jobs/j0000000000000000/cancel", viewer, nil, api.CodeForbidden)
	h.fail("GET", "/v1/tokens", viewer, nil, api.CodeForbidden)

	h.joinMachine("worker")
	var ms []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	if len(ms) != 1 || !slices.Contains(ms[0].Labels, "linux") || ms[0].Jobs == nil {
		t.Fatalf("machines: %+v", ms)
	}

	// jobs.stats is its own route, not jobs.get with id "stats".
	var st api.JobStats
	h.call("GET", "/v1/jobs/stats?hours=3", h.admin, nil, &st)
	if len(st.Counts) != len(api.AllStates) || len(st.Hourly) < 3 || st.Finished == nil {
		t.Fatalf("jobs.stats: %+v", st)
	}
	h.fail("GET", "/v1/jobs/stats?label=nope", h.admin, nil, api.CodeBadRequest)
	var evs []api.Event
	h.call("GET", "/v1/events/list?newest=true&limit=2", h.admin, nil, &evs)
	if len(evs) != 2 || evs[0].Seq <= evs[1].Seq {
		t.Fatalf("events.list newest: %+v", evs)
	}
}

func TestJobLifecycle(t *testing.T) {
	h := newHarness(t)
	dev := h.token("dev", "submit")
	dev2 := h.token("dev2", "submit")
	ops := h.token("ops", "operate")
	h.applyDemo()
	machine, mtok := h.joinMachine("worker")
	h.fail("GET", "/v1/jobs", mtok, nil, api.CodeForbidden)

	// Upload the code.
	src := gittest.New(t)
	c1 := src.Commit()
	var neg api.NegotiateResult
	h.call("POST", "/v1/projects/demo/git/negotiate", dev, api.NegotiateRequest{Commit: c1}, &neg)
	if neg.Present || neg.Tips == nil {
		t.Fatalf("negotiate: %+v", neg)
	}
	h.fail("POST", "/v1/projects/nope/git/negotiate", dev, api.NegotiateRequest{Commit: c1}, api.CodeUnknownProject)
	h.fail("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1}, api.CodeCommitMissing)
	var up api.UploadResult
	h.call("POST", "/v1/projects/demo/git/upload", dev, src.Bundle("HEAD"), &up)
	if !slices.Equal(up.Commits, []string{c1}) {
		t.Fatalf("upload: %+v", up)
	}
	h.fail("POST", "/v1/projects/demo/git/upload", dev, []byte("junk"), api.CodeBadRequest)

	// A machine waiting in a long poll gets the job as soon as it is submitted.
	leaseCh := make(chan api.Lease, 1)
	go func() {
		var l api.Lease
		h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 20000, Running: []string{}}, &l)
		leaseCh <- l
	}()
	waitUntil(t, func() bool {
		var ms []api.Machine
		h.call("GET", "/v1/machines", dev, nil, &ms)
		return ms[0].Waiting
	})
	var sub api.SubmitResult
	h.call("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1, Labels: map[string]string{"branch": "main"}}, &sub)
	var lease api.Lease
	select {
	case lease = <-leaseCh:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting machine did not get the job")
	}
	job := sub.Job.ID
	if lease.JobID != job || lease.Attempt != 1 || lease.HeartbeatMs != 3000 || lease.Spec.Command != "make unit" {
		t.Fatalf("lease: %+v", lease)
	}
	var joined api.SubmitResult
	h.call("POST", "/v1/jobs", dev2, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1}, &joined)
	if !joined.Joined || joined.Job.ID != job {
		t.Fatalf("dedupe: %+v", joined)
	}

	// The machine fetches the code.
	attempt := "/v1/jobs/" + job + "/attempt/"
	q := "?lease=" + lease.LeaseID
	dst := gittest.NewBare(t)
	resp, bundle := h.do("GET", attempt+"bundle"+q, mtok, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-git-bundle" {
		t.Fatalf("bundle: %d %s", resp.StatusCode, bundle)
	}
	if got := dst.FetchBundle(bundle); !slices.Equal(got, []string{c1}) {
		t.Fatalf("fetched %v", got)
	}
	h.fail("GET", attempt+"bundle?lease=l-old", mtok, nil, api.CodeStaleLease)
	h.fail("GET", attempt+"bundle"+q+"&have=xyz", mtok, nil, api.CodeBadRequest)

	// Log and heartbeat.
	var reply api.LogReply
	h.call("POST", attempt+"log"+q+"&offset=0", mtok, []byte("hello\n"), &reply)
	if reply.Accepted != 6 || reply.Cancel {
		t.Fatalf("log: %+v", reply)
	}
	_, resp = h.fail("POST", attempt+"log"+q+"&offset=99", mtok, []byte("x"), api.CodeConflict)
	if resp.Header.Get(api.HeaderAccepted) != "6" {
		t.Fatalf("conflict header: %v", resp.Header)
	}
	h.fail("POST", attempt+"log?lease=l-old&offset=6", mtok, []byte("x"), api.CodeStaleLease)

	resp, body := h.do("GET", "/v1/jobs/"+job+"/log?offset=0", dev, nil)
	if !strings.Contains(string(body), "[pitlane] attempt 1 on "+machine+"\nhello\n") ||
		resp.Header.Get(api.HeaderState) != "running" || resp.Header.Get(api.HeaderAttempt) != "1" ||
		resp.Header.Get(api.HeaderMachine) != machine || resp.Header.Get(api.HeaderLogSize) != strconv.Itoa(len(body)) {
		t.Fatalf("logs.get: %v %q", resp.Header, body)
	}
	size := len(body)
	start := time.Now()
	resp, body = h.do("GET", "/v1/jobs/"+job+"/log?offset="+strconv.Itoa(size)+"&wait_ms=300", dev, nil)
	if len(body) != 0 || time.Since(start) < 250*time.Millisecond || resp.StatusCode != 200 {
		t.Fatalf("idle long poll returned early: %q after %v", body, time.Since(start))
	}
	resp, _ = h.do("GET", "/v1/jobs/"+job+"/log?offset="+strconv.Itoa(size)+"&wait_ms=5000&state=queued", dev, nil)
	if resp.Header.Get(api.HeaderState) != "running" {
		t.Fatal("a state other than the caller's must return at once")
	}

	// A waiter sees the result as soon as the machine reports.
	waitCh := make(chan api.Job, 1)
	go func() {
		var j api.Job
		h.call("GET", "/v1/jobs/"+job+"/wait?wait_ms=20000", dev2, nil, &j)
		waitCh <- j
	}()
	exit := 0
	h.call("POST", attempt+"report"+q, mtok, api.Report{State: api.StatePassed, ExitCode: &exit, Outputs: map[string][]byte{"r.txt": []byte("ok")}}, nil)
	select {
	case j := <-waitCh:
		if j.State != api.StatePassed || j.ExitCode == nil || *j.ExitCode != 0 {
			t.Fatalf("wait: %+v", j)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("jobs.wait did not return")
	}
	h.fail("POST", attempt+"report"+q, mtok, api.Report{State: api.StatePassed}, api.CodeStaleLease)
	start = time.Now()
	resp, _ = h.do("GET", "/v1/jobs/"+job+"/log?offset=100000&wait_ms=5000", dev, nil)
	if time.Since(start) > 2*time.Second || resp.Header.Get(api.HeaderState) != "passed" {
		t.Fatal("logs.get on a final job must not wait")
	}
	var outputs map[string][]byte
	h.call("GET", "/v1/jobs/"+job+"/outputs", dev, nil, &outputs)
	if string(outputs["r.txt"]) != "ok" {
		t.Fatalf("outputs: %v", outputs)
	}

	// Second commit: thin upload, thin machine bundle.
	c2 := src.Commit()
	h.call("POST", "/v1/projects/demo/git/negotiate", dev, api.NegotiateRequest{Commit: c2}, &neg)
	if neg.Present || !slices.Equal(neg.Tips, []string{c1}) {
		t.Fatalf("negotiate c2: %+v", neg)
	}
	h.call("POST", "/v1/projects/demo/git/upload", dev, src.Bundle("HEAD", neg.Tips...), &up)
	h.call("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c2}, &sub)
	job2 := sub.Job.ID
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{WaitMs: 1000}, &lease)
	if lease.JobID != job2 {
		t.Fatalf("lease 2: %+v", lease)
	}
	attempt2 := "/v1/jobs/" + job2 + "/attempt/"
	q2 := "?lease=" + lease.LeaseID
	resp, bundle = h.do("GET", attempt2+"bundle"+q2+"&have="+c1, mtok, nil)
	if resp.StatusCode != 200 || !slices.Contains(dst.FetchBundle(bundle), c2) {
		t.Fatalf("thin bundle: %d", resp.StatusCode)
	}
	if resp, _ = h.do("GET", attempt2+"bundle"+q2+"&have="+c2, mtok, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("nothing missing: %d", resp.StatusCode)
	}

	// Cancel: only the owner or an operator; the machine sees it on its next heartbeat.
	h.fail("POST", "/v1/jobs/"+job2+"/cancel", dev2, nil, api.CodeForbidden)
	h.fail("POST", "/v1/jobs/"+job2+"/withdraw", dev, nil, api.CodeNotWithdrawable)
	h.fail("POST", "/v1/jobs/"+job2+"/prioritize", ops, nil, api.CodeNotQueued)
	var cr api.CancelResult
	h.call("POST", "/v1/jobs/"+job2+"/cancel", ops, api.CancelRequest{Reason: "superseded"}, &cr)
	if len(cr.Stopping) != 1 || cr.Cancelled == nil {
		t.Fatalf("cancel: %+v", cr)
	}
	h.call("POST", attempt2+"log"+q2+"&offset=0", mtok, []byte{}, &reply)
	if !reply.Cancel {
		t.Fatal("heartbeat should carry cancel")
	}
	h.call("POST", attempt2+"report"+q2, mtok, api.Report{State: api.StateCancelled}, nil)
	h.fail("POST", "/v1/jobs/cancel", ops, api.CancelRequest{}, api.CodeBadRequest)
	h.fail("POST", "/v1/jobs/cancel", dev, api.CancelRequest{}, api.CodeForbidden)

	// if_idle with no machine waiting.
	h.fail("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c2, Handoff: true, IfIdle: true}, api.CodeNoIdleMachine)
	h.fail("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c2, Command: "x"}, api.CodeCommandRefused)
	h.fail("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "nope", Commit: c2}, api.CodeUnknownScope)
	h.fail("GET", "/v1/jobs/nope", dev, nil, api.CodeNotFound)

	var jobs []api.Job
	h.call("GET", "/v1/jobs?state=passed,cancelled&label=branch=main", dev, nil, &jobs)
	if len(jobs) != 1 || jobs[0].ID != job {
		t.Fatalf("jobs.list: %+v", jobs)
	}
	var evs []api.Event
	h.call("GET", "/v1/events/list?types=job.finished", dev, nil, &evs)
	if len(evs) != 2 || evs[0].JobID != job || evs[0].Labels["branch"] != "main" || evs[1].Actor != "machine:worker" {
		t.Fatalf("events: %+v", evs)
	}
	var doc api.Doctor
	h.call("GET", "/v1/doctor", dev, nil, &doc)
	for _, c := range doc.Checks {
		if c.Name != "disk" && !c.OK {
			t.Errorf("doctor check failed: %+v", c)
		}
	}
	var usage api.Usage
	h.call("GET", "/v1/usage", h.admin, nil, &usage)
	if usage.Jobs != 2 || usage.Machines != 1 {
		t.Fatalf("usage: %+v", usage)
	}
	var m api.Machine
	h.call("POST", "/v1/machines/"+machine+"/drain", ops, nil, &m)
	if m.State != "draining" {
		t.Fatalf("drain: %+v", m)
	}
	h.call("DELETE", "/v1/machines/"+machine, h.admin, nil, nil)
	h.fail("POST", "/v1/machine/lease", mtok, api.LeaseRequest{}, api.CodeUnauthorized)
	h.fail("GET", "/v1/machine", mtok, nil, api.CodeUnauthorized)
}

func TestMachineSelf(t *testing.T) {
	h := newHarness(t)
	name, mtok := h.joinMachine("box")
	var before []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &before)
	time.Sleep(5 * time.Millisecond) // a touch would move last_seen

	var m api.Machine
	h.call("GET", "/v1/machine", mtok, nil, &m)
	if m.Name != name || m.Budget.CPUs != 4 || !slices.Equal(m.Labels, []string{"linux"}) {
		t.Fatalf("machine.self: %+v", m)
	}
	// Side-effect free: last_seen is unchanged.
	var after []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &after)
	if !after[0].LastSeen.Equal(before[0].LastSeen) {
		t.Fatalf("last_seen moved: %v -> %v", before[0].LastSeen, after[0].LastSeen)
	}
	// Machine tokens only.
	h.fail("GET", "/v1/machine", h.admin, nil, api.CodeForbidden)
	h.fail("GET", "/v1/machine", "", nil, api.CodeUnauthorized)
	h.fail("GET", "/v1/machine", "plm_unknown", nil, api.CodeUnauthorized)
}

func TestProjectsAndSettings(t *testing.T) {
	h := newHarness(t)
	h.applyDemo()
	var res api.ApplyResult
	spec := api.ProjectSpec{Project: "demo", Image: "registry.example.com/demo:2", Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec, DryRun: true}, &res)
	if !res.DryRun || !strings.Contains(res.Diff, "+image: registry.example.com/demo:2") {
		t.Fatalf("dry run: %+v", res)
	}
	h.fail("POST", "/v1/projects/other/apply", h.admin, api.ApplyRequest{Spec: spec}, api.CodeBadRequest)
	spec.Scopes = nil
	h.fail("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, api.CodeInvalidSpec)
	h.call("POST", "/v1/projects/demo/rollback", h.admin, api.RollbackRequest{Version: 1}, &res)
	if res.Changed {
		t.Fatalf("rollback to the current spec changes nothing: %+v", res)
	}
	var hist []api.Project
	h.call("GET", "/v1/projects/demo/history", h.admin, nil, &hist)
	if len(hist) != 1 {
		t.Fatalf("history: %+v", hist)
	}
	h.fail("GET", "/v1/projects/nope", h.admin, nil, api.CodeUnknownProject)

	var st api.Settings
	h.call("PUT", "/v1/settings", h.admin, api.Settings{Limits: map[string]int{"full": 1}}, &st)
	if st.LeaseTTL != "30s" || st.MaxAttempts != 2 || st.Limits["full"] != 1 {
		t.Fatalf("settings: %+v", st)
	}
	h.fail("PUT", "/v1/settings", h.admin, api.Settings{MaxAttempts: -1}, api.CodeBadRequest)
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
