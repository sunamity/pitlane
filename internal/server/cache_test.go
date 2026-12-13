package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
	"github.com/sunamity/pitlane/internal/gitsnap"
)

func TestCacheFollowsTheShippedTree(t *testing.T) {
	h := newHarness(t)
	h.applyDemo()
	_, m := h.joinMachine("alpha")
	src := gittest.New(t)
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src.Dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "*.log\n")
	src.Git("add", ".gitignore")
	src.Commit()
	snapshot := func() string {
		t.Helper()
		c, err := gitsnap.Snapshot(context.Background(), src.Dir)
		if err != nil {
			t.Fatal(err)
		}
		src.Git("update-ref", "refs/snap/"+c, c)
		h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("refs/snap/"+c), &api.UploadResult{})
		return c
	}
	submit := func(commit string, noCache bool) api.Job {
		t.Helper()
		var res api.SubmitResult
		h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: commit, NoCache: noCache}, &res)
		return res.Job
	}

	first := snapshot()
	j := submit(first, false)
	if j.State != api.StateQueued || j.Fingerprint == "" {
		t.Fatalf("first: %+v", j)
	}
	h.report(m, h.lease(m), api.StatePassed, 0)

	src.Git("commit", "--quiet", "--allow-empty", "-m", "same tree, new commit")
	write("debug.log", "ignored, never shipped\n")
	other := snapshot()
	if other == first {
		t.Fatal("want a new commit")
	}
	if hit := submit(other, false); hit.CachedFrom != j.ID || hit.State != api.StatePassed {
		t.Fatalf("same tree on another commit, an ignored file changed: %+v", hit)
	}

	write("file1.txt", "changed, not committed\n")
	dirty := snapshot()
	if miss := submit(dirty, false); miss.CachedFrom != "" || miss.State != api.StateQueued || miss.Fingerprint == j.Fingerprint {
		t.Fatalf("an uncommitted change: %+v", miss)
	}
	h.report(m, h.lease(m), api.StatePassed, 0)
	if hit := submit(snapshot(), false); hit.CachedFrom == "" {
		t.Fatalf("the dirty tree again: %+v", hit)
	}

	write("new.txt", "untracked, shipped\n")
	if miss := submit(snapshot(), false); miss.CachedFrom != "" {
		t.Fatalf("an untracked file: %+v", miss)
	}
	h.report(m, h.lease(m), api.StatePassed, 0)

	if forced := submit(snapshot(), true); forced.CachedFrom != "" || forced.State != api.StateQueued {
		t.Fatalf("no_cache: %+v", forced)
	}

	var read api.Job
	h.call("GET", "/v1/jobs/"+j.ID, h.token("watcher", api.ScopeRead), nil, &read)
	if read.Fingerprint != api.Redacted {
		t.Fatalf("read sees the fingerprint: %q", read.Fingerprint)
	}
}
