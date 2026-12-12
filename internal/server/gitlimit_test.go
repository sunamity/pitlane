package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

// At most gitConcurrency uploads and bundle builds run at once: another upload gets `busy` (429,
// next: retry); a machine's bundle download waits for a slot instead of failing.
func TestGitConcurrencyLimit(t *testing.T) {
	h := newHarness(t)
	h.srv.uploadWait = 50 * time.Millisecond
	h.applyDemo()
	_, mtok := h.joinMachine("worker")
	src := gittest.New(t)
	c1 := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	var sub api.SubmitResult
	h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1}, &sub)
	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 1000, Running: []string{}}, &l)

	for i := 0; i < gitConcurrency; i++ { // every slot busy
		h.srv.gitSlots <- struct{}{}
	}
	c2 := src.Commit()
	e, resp := h.fail("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD", c1), api.CodeBusy)
	if resp.StatusCode != http.StatusTooManyRequests || e.Next != "retry" {
		t.Fatalf("busy upload: %d %+v", resp.StatusCode, e)
	}

	got := make(chan int, 1)
	go func() {
		resp, _ := h.do("GET", "/v1/jobs/"+sub.Job.ID+"/attempt/bundle?lease="+l.LeaseID, mtok, nil)
		got <- resp.StatusCode
	}()
	select {
	case code := <-got:
		t.Fatalf("bundle did not wait for a slot: %d", code)
	case <-time.After(200 * time.Millisecond):
	}
	<-h.srv.gitSlots // one slot frees up
	select {
	case code := <-got:
		if code != 200 {
			t.Fatalf("bundle: %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bundle still waiting after a slot freed")
	}
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD", c1), &api.UploadResult{})
	if ok, _ := h.srv.relay.Has(t.Context(), api.DefaultOrg, "demo", c2); !ok {
		t.Fatal("upload after a slot freed")
	}
}
