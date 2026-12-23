package agent

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

// With Once (the VM of a prepared disk's build), the agent holds one attempt at a time and stops
// polling only once the server has taken an attempt's result: an attempt that went stale, or
// whose report the server refuses, leaves it polling for the job's next lease. No container
// runtime: a fake one answers the agent's pings, and a stand-in for runJob ends each attempt as
// runJob does (no report when stale; the report's answer otherwise).
func TestOnceStopsOnAcceptedResult(t *testing.T) {
	rt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			w.Header().Set("Api-Version", "1.43")
			w.Write([]byte("OK"))
			return
		}
		http.NotFound(w, r)
	}))
	defer rt.Close()
	dk, err := docker.New("tcp://" + strings.TrimPrefix(rt.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var leased, taken []string
	var pollsBusy int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/machine/lease":
			var req api.LeaseRequest
			json.NewDecoder(r.Body).Decode(&req)
			if len(req.Running) > 0 {
				pollsBusy++
			}
			if len(leased) == 5 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			// The same job again and again, as the server hands it back after a lost attempt.
			l := api.Lease{JobID: "j1", LeaseID: "l" + string(rune('1'+len(leased))), Project: "p", Scope: "s"}
			leased = append(leased, l.LeaseID)
			json.NewEncoder(w).Encode(l)
		case r.URL.Path == jobPath("j1", "report"):
			if lease := r.URL.Query().Get("lease"); lease == "l2" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				json.NewEncoder(w).Encode(api.Error{Code: api.CodeStaleLease, Message: "lease l2 is stale"})
				return
			}
			taken = append(taken, r.URL.Query().Get("lease"))
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := &Agent{Once: true, Grace: time.Minute, cfg: &Config{Budget: api.Budget{CPUs: 8, Memory: "16GiB"}}, budgetMem: 16 << 30, dk: dk,
		mc: newMachineClient(srv.URL, "tok", ""), logger: log.New(io.Discard, "", 0), lastPrune: time.Now(),
		running: map[string]*runningJob{}, wake: make(chan struct{}, 1), statsWake: make(chan struct{}, 1)}
	var now, most atomic.Int32
	run := func(ctx context.Context, l *api.Lease) bool {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(50 * time.Millisecond) // a poll meanwhile would take a second job
		if l.LeaseID == "l1" {
			return false // its lease went stale: stopped without a report
		}
		return a.report(ctx, l, api.Report{State: api.StatePassed, ExitCode: new(int)}) == nil
	}
	done := make(chan error, 1)
	go func() { done <- a.serve(context.Background(), run) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("still polling after the server took a result")
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(leased, " ") != "l1 l2 l3" || strings.Join(taken, " ") != "l3" {
		t.Fatalf("leased %v, the server took %v: want l1 (stale) and l2 (refused) to keep it polling, l3 to stop it", leased, taken)
	}
	if most.Load() != 1 || pollsBusy != 0 {
		t.Fatalf("%d attempts at once, %d polls while one ran", most.Load(), pollsBusy)
	}
}
