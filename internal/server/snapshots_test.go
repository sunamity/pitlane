package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

// snapProject applies a project with a snapshot cache: seed (write, one job), e2e (write, two
// shards), unit (read) and plain (none); with vcs unless noVCS. It returns two commits: main
// (on the trusted ref, per the fake vcs) and pr (not on it).
func (h *harness) snapProject(name string, noVCS bool) (main, pr string) {
	h.t.Helper()
	src := gittest.New(h.t)
	main = src.Commit()
	pr = src.Commit()
	cost := api.Cost{CPUs: 1, Memory: "1GiB"}
	spec := api.ProjectSpec{Image: "registry.example.com/x:1",
		Snapshots: &api.SnapshotSpec{Name: "e2e", EntryMax: "1KiB"},
		Scopes: map[string]api.ScopeSpec{
			"seed":  {Command: "make seed", Cost: cost, Snapshots: api.SnapshotWrite, AllowCommand: true},
			"e2e":   {Command: "make e2e", Cost: cost, Snapshots: api.SnapshotWrite, Shards: 2},
			"unit":  {Command: "make unit", Cost: cost, Snapshots: api.SnapshotRead},
			"plain": {Command: "make", Cost: cost},
		}}
	if !noVCS {
		spec.VCS = &api.VCSSpec{Provider: "github", Repo: "example/" + name}
	}
	h.call("POST", "/v1/projects/"+name+"/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	h.call("POST", "/v1/projects/"+name+"/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	h.srv.onBranch = func(_ context.Context, p api.Project, branch, commit string) (bool, error) {
		if branch != "main" {
			return false, errors.New("unexpected branch " + branch)
		}
		return commit == main, nil
	}
	return main, pr
}

func (h *harness) submitJob(tok string, req api.SubmitRequest) api.SubmitResult {
	h.t.Helper()
	var res api.SubmitResult
	h.call("POST", "/v1/jobs", tok, req, &res)
	return res
}

func (h *harness) leaseAny(mtok string) api.Lease {
	h.t.Helper()
	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 2000, Running: []string{}}, &l)
	if l.JobID == "" {
		h.t.Fatal("no lease")
	}
	return l
}

func snapPathOf(l api.Lease, leaf string) string {
	p := "/v1/snapshots/linux-amd64"
	if leaf != "" {
		p += "/" + leaf
	}
	return p + "?" + url.Values{"job": {l.JobID}, "lease": {l.LeaseID}}.Encode()
}

func shaOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

var keyA, keyB = strings.Repeat("a", 64), strings.Repeat("b", 64)

func (h *harness) putSnapshot(l api.Lease, tok, key string, body []byte) api.SnapshotPutResult {
	h.t.Helper()
	var r api.SnapshotPutResult
	h.call("PUT", snapPathOf(l, key)+"&sha256="+shaOf(body), tok, body, &r)
	return r
}

func (h *harness) finishSnap(l api.Lease, tok, state string) {
	h.t.Helper()
	exit := 0
	if state != api.StatePassed {
		exit = 1
	}
	h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, tok, api.Report{State: state, ExitCode: &exit}, nil)
}

func (h *harness) listSnapshots(l api.Lease, tok string) []api.SnapshotEntry {
	h.t.Helper()
	var ls api.SnapshotListing
	h.call("GET", snapPathOf(l, ""), tok, nil, &ls)
	return ls.Entries
}

func TestSnapshotGrant(t *testing.T) {
	h := newHarness(t)
	main, pr := h.snapProject("app", false)
	sub := h.token("agent", "submit")
	op := h.token("ops", "operate")
	never := ""
	access := func(tok string, req api.SubmitRequest) *api.JobSnapshots {
		t.Helper()
		req.Project, req.DedupeKey = "app", &never
		res := h.submitJob(tok, req)
		if res.Group != nil {
			return res.Group.Jobs[0].Spec.Snapshots
		}
		return res.Job.Spec.Snapshots
	}

	if a := access(sub, api.SubmitRequest{Scope: "seed", Commit: main}); a == nil || !a.Write || a.Why != "commit on main" || a.Name != "e2e" || a.EntryMax != 1024 {
		t.Fatalf("a main commit: %+v", a)
	}
	// Every shard of a trusted group is trusted; the claim picks the producer.
	if a := access(sub, api.SubmitRequest{Scope: "e2e", Commit: main}); a == nil || !a.Write {
		t.Fatalf("a main group: %+v", a)
	}
	// What the submitter says about itself grants nothing: env, a branch name, labels.
	for _, req := range []api.SubmitRequest{
		{Scope: "seed", Commit: main, Env: map[string]string{"PITLANE_SNAPSHOT_WRITE": "/x"}},
		{Scope: "seed", Commit: pr, Branch: "main", Labels: map[string]string{"branch": "main"}},
		{Scope: "seed", Commit: main, Command: "make other"},
	} {
		if a := access(sub, req); a == nil || a.Write || !strings.HasPrefix(a.Why, "read only:") {
			t.Fatalf("%+v: %+v", req, a)
		}
	}
	if a := access(sub, api.SubmitRequest{Scope: "unit", Commit: main}); a == nil || a.Write {
		t.Fatalf("a read scope: %+v", a)
	}
	if a := access(sub, api.SubmitRequest{Scope: "plain", Commit: main}); a != nil {
		t.Fatalf("a scope without snapshots: %+v", a)
	}
	// The vcs cannot answer: read only, never an error.
	h.srv.onBranch = func(context.Context, api.Project, string, string) (bool, error) {
		return false, errors.New("rate limited")
	}
	if a := access(sub, api.SubmitRequest{Scope: "seed", Commit: pr}); a == nil || a.Write || !strings.Contains(a.Why, "could not check") {
		t.Fatalf("vcs down: %+v", a)
	}
	// ... but a yes is remembered for a while.
	if a := access(sub, api.SubmitRequest{Scope: "seed", Commit: main}); a == nil || !a.Write {
		t.Fatalf("a remembered main commit: %+v", a)
	}

	// Priming: operate scope only, and with vcs the commit must still be on the trusted ref.
	h.fail("POST", "/v1/jobs", sub, api.SubmitRequest{Project: "app", Scope: "seed", Commit: main, SnapshotPrime: true}, api.CodeForbidden)
	h.fail("POST", "/v1/jobs", op, api.SubmitRequest{Project: "app", Scope: "seed", Commit: pr, SnapshotPrime: true}, api.CodeForbidden)
	h.fail("POST", "/v1/jobs", op, api.SubmitRequest{Project: "app", Scope: "seed", Commit: main, SnapshotPrime: true, Env: map[string]string{"A": "1"}}, api.CodeForbidden)
	h.fail("POST", "/v1/jobs", op, api.SubmitRequest{Project: "app", Scope: "unit", Commit: main, SnapshotPrime: true}, api.CodeBadRequest)
	res := h.submitJob(op, api.SubmitRequest{Project: "app", Scope: "seed", Commit: main, SnapshotPrime: true})
	if a := res.Job.Spec.Snapshots; a == nil || !a.Write || !strings.HasPrefix(a.Why, "primed by ops") {
		t.Fatalf("prime: %+v", a)
	}

	// Without vcs only a prime may write.
	nmain, _ := h.snapProject("novcs", true)
	if r := h.submitJob(sub, api.SubmitRequest{Project: "novcs", Scope: "seed", Commit: nmain}); r.Job.Spec.Snapshots.Write {
		t.Fatalf("no vcs: %+v", r.Job.Spec.Snapshots)
	}
	if r := h.submitJob(op, api.SubmitRequest{Project: "novcs", Scope: "seed", Commit: nmain, SnapshotPrime: true}); !r.Job.Spec.Snapshots.Write {
		t.Fatalf("no vcs, primed: %+v", r.Job.Spec.Snapshots)
	}
}

func TestSnapshotPublishAfterPass(t *testing.T) {
	h := newHarness(t)
	main, pr := h.snapProject("app", false)
	_, tok := h.joinMachine("a")
	sub := h.token("agent", "submit")
	never := ""

	h.submitJob(sub, api.SubmitRequest{Project: "app", Scope: "seed", Commit: main, DedupeKey: &never})
	l := h.leaseAny(tok)
	if n := h.listSnapshots(l, tok); len(n) != 0 {
		t.Fatalf("a new cache lists %v", n)
	}
	var cl api.SnapshotClaim
	h.call("POST", snapPathOf(l, "claim"), tok, nil, &cl)
	if !cl.Write {
		t.Fatalf("claim: %+v", cl)
	}
	body := []byte("tar bytes")
	// A body that is not what its digest says, or larger than entry_max, is refused.
	h.fail("PUT", snapPathOf(l, keyA)+"&sha256="+shaOf([]byte("other")), tok, body, api.CodeBadRequest)
	big := make([]byte, 2048)
	h.fail("PUT", snapPathOf(l, keyA)+"&sha256="+shaOf(big), tok, big, api.CodeTooLarge)
	h.fail("PUT", snapPathOf(l, "not-a-key"), tok, body, api.CodeBadRequest)
	if !h.putSnapshot(l, tok, keyA, body).Created {
		t.Fatal("candidate not stored")
	}
	if n := h.listSnapshots(l, tok); len(n) != 0 {
		t.Fatalf("a candidate is listed before its job passed: %v", n)
	}
	var sums []api.SnapshotSummary
	h.call("GET", "/v1/snapshots?project=app", h.token("viewer", "read"), nil, &sums)
	if len(sums) != 1 || sums[0].Pending != 1 || len(sums[0].Entries) != 0 {
		t.Fatalf("summaries while pending: %+v", sums)
	}
	h.finishSnap(l, tok, api.StatePassed)

	h.submitJob(sub, api.SubmitRequest{Project: "app", Scope: "unit", Commit: pr, DedupeKey: &never})
	r := h.leaseAny(tok)
	es := h.listSnapshots(r, tok)
	if len(es) != 1 || es[0].Key != keyA || es[0].SHA256 != shaOf(body) || es[0].Size != int64(len(body)) || es[0].Job != l.JobID || es[0].Commit != main {
		t.Fatalf("published: %+v", es)
	}
	resp, got := h.do("GET", snapPathOf(r, keyA), tok, nil)
	if resp.StatusCode != 200 || string(got) != string(body) || resp.Header.Get(api.HeaderSHA256) != shaOf(body) {
		t.Fatalf("get: %d %q", resp.StatusCode, got)
	}
	h.fail("GET", snapPathOf(r, keyB), tok, nil, api.CodeNotFound)
	// A reader may not claim or upload.
	h.call("POST", snapPathOf(r, "claim"), tok, nil, &cl)
	if cl.Write {
		t.Fatal("a read-only job got the claim")
	}
	h.fail("PUT", snapPathOf(r, keyB)+"&sha256="+shaOf(body), tok, body, api.CodeForbidden)
	h.finishSnap(r, tok, api.StatePassed)

	// A trusted job that fails publishes nothing.
	h.submitJob(sub, api.SubmitRequest{Project: "app", Scope: "seed", Commit: main, DedupeKey: &never})
	f := h.leaseAny(tok)
	h.call("POST", snapPathOf(f, "claim"), tok, nil, &cl)
	h.putSnapshot(f, tok, keyB, body)
	h.finishSnap(f, tok, api.StateFailed)
	if es, _ := h.srv.snapshots.List(api.DefaultOrg, "app", "linux/amd64"); len(es) != 1 {
		t.Fatalf("a failed job's candidate was published: %+v", es)
	}
	if pj, _ := h.srv.snapshots.Pending(); len(pj) != 0 {
		t.Fatalf("a failed job's candidate is still kept: %+v", pj)
	}

	// The first publish of a key wins; a repeat upload of a published key is a no-op.
	h.submitJob(sub, api.SubmitRequest{Project: "app", Scope: "seed", Commit: main, DedupeKey: &never})
	again := h.leaseAny(tok)
	h.call("POST", snapPathOf(again, "claim"), tok, nil, &cl)
	if h.putSnapshot(again, tok, keyA, []byte("different")).Created {
		t.Fatal("a published key was uploaded again")
	}
	h.finishSnap(again, tok, api.StatePassed)

	// Scoping: no token but a machine's, and only with the lease of a job of the project.
	for _, bad := range []string{"", sub, h.admin} {
		resp, _ := h.do("GET", snapPathOf(again, keyA), bad, nil)
		if resp.StatusCode != 401 && resp.StatusCode != 403 {
			t.Errorf("token %q: status %d", bad, resp.StatusCode)
		}
	}
	h.fail("GET", snapPathOf(again, keyA), tok, nil, api.CodeStaleLease)
	h.submitJob(sub, api.SubmitRequest{Project: "app", Scope: "plain", Commit: main, DedupeKey: &never})
	p := h.leaseAny(tok)
	h.fail("GET", snapPathOf(p, ""), tok, nil, api.CodeNotFound)

	var del api.SnapshotDeleteResult
	h.fail("POST", "/v1/snapshots/delete", sub, api.SnapshotDeleteRequest{Project: "app"}, api.CodeForbidden)
	h.call("POST", "/v1/snapshots/delete", h.token("ops", "operate"), api.SnapshotDeleteRequest{Project: "app", Key: keyA}, &del)
	if del.Removed != 1 {
		t.Fatalf("delete: %+v", del)
	}
}

func TestSnapshotGroupGate(t *testing.T) {
	h := newHarness(t)
	main, _ := h.snapProject("app", false)
	_, tokA := h.joinMachine("a")
	_, tokB := h.joinMachine("b")
	sub := h.token("agent", "submit")
	never := ""
	body := []byte("tar")

	run := func(stateB string) {
		t.Helper()
		h.submitJob(sub, api.SubmitRequest{Project: "app", Scope: "e2e", Commit: main, DedupeKey: &never})
		la, lb := h.leaseAny(tokA), h.leaseAny(tokB)
		var ca, cb api.SnapshotClaim
		h.call("POST", snapPathOf(la, "claim"), tokA, nil, &ca)
		h.call("POST", snapPathOf(lb, "claim"), tokB, nil, &cb)
		if !ca.Write || cb.Write || !strings.Contains(cb.Why, la.JobID) {
			t.Fatalf("claims: %+v %+v", ca, cb)
		}
		h.fail("PUT", snapPathOf(lb, keyA)+"&sha256="+shaOf(body), tokB, body, api.CodeForbidden)
		h.putSnapshot(la, tokA, keyA, body)
		h.finishSnap(la, tokA, api.StatePassed)
		if es, _ := h.srv.snapshots.List(api.DefaultOrg, "app", "linux/amd64"); len(es) != 0 {
			t.Fatalf("published before the group ended: %+v", es)
		}
		h.finishSnap(lb, tokB, stateB)
	}
	// A failed sibling shard blocks the publish.
	run(api.StateFailed)
	if es, _ := h.srv.snapshots.List(api.DefaultOrg, "app", "linux/amd64"); len(es) != 0 {
		t.Fatalf("published after the group failed: %+v", es)
	}
	if pj, _ := h.srv.snapshots.Pending(); len(pj) != 0 {
		t.Fatalf("candidates kept after the group failed: %+v", pj)
	}
	run(api.StatePassed)
	if es, _ := h.srv.snapshots.List(api.DefaultOrg, "app", "linux/amd64"); len(es) != 1 || es[0].Key != keyA {
		t.Fatalf("not published after the group passed: %+v", es)
	}
}
