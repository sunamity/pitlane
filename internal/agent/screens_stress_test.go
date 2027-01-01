package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/screens"
)

// request packs the work tree as it is now into a capture request.
func (r *screensRig) request(ask screens.Ask) api.ScreensRequest {
	r.t.Helper()
	p, err := screens.Pack(context.Background(), r.c, "demo", r.tree.dir, "main", "")
	if err != nil {
		r.t.Fatal(err)
	}
	return api.ScreensRequest{Project: "demo", BaseCommit: p.BaseCommit, Patch: screens.EncodePatch(p.Patch), Targets: screens.Targets(ask)}
}

// slotsClean waits until every slot's worktree is at its base commit with nothing changed (the
// last run's reset may still be going on after its answer), at most 30 s.
func (r *screensRig) slotsClean() {
	r.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		problem := r.slotProblem()
		if problem == "" {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatal(problem)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (r *screensRig) slotProblem() string {
	root := filepath.Join(r.work, "screens", "projects", "demo")
	dirs, _ := filepath.Glob(filepath.Join(root, "slot-*"))
	var n int
	for _, d := range dirs {
		if strings.HasSuffix(d, ".log") || strings.HasSuffix(d, ".state") {
			if strings.HasSuffix(d, ".state") {
				if b, _ := os.ReadFile(d); strings.Contains(string(b), "patched") {
					return fmt.Sprintf("slot state %s still names patched files: %s", d, b)
				}
			}
			continue
		}
		n++
		out, err := exec.Command("git", "-C", d, "status", "--porcelain", "--untracked-files=all").CombinedOutput()
		if err != nil || len(out) > 0 {
			return fmt.Sprintf("slot %s is not clean after the runs: %v\n%s", d, err, out)
		}
	}
	if n == 0 {
		return "no slot worktrees"
	}
	return ""
}

// stress fires one request per color at once, each with a diff of its own (the color, and an
// untracked file of its own), against the rig's 2 slots, and checks every picture shows its own
// request's color: no request saw another's files, dev server state or browser state.
func (r *screensRig) stress(colorFile string, colorOf func(string) string, colors []string, ask screens.Ask) {
	t := r.t
	t.Helper()
	base := r.tree.git("rev-parse", "HEAD")
	var reqs []api.ScreensRequest
	for i, c := range colors {
		r.tree.git("checkout", "-q", "-f", base)
		r.tree.git("clean", "-q", "-fdx", "-e", "node_modules")
		r.tree.write(colorFile, colorOf(c))
		r.tree.write(fmt.Sprintf("web/only-request-%d.txt", i), c+"\n") // an untracked file a slot must drop after
		req := r.request(ask)
		req.WaitS = 300
		reqs = append(reqs, req)
	}
	r.tree.git("checkout", "-q", "-f", base)
	r.tree.git("clean", "-q", "-fdx", "-e", "node_modules")

	var maxRunning int
	var mmu sync.Mutex
	stop := make(chan struct{})
	watched := make(chan struct{})
	go func() { // the queue as the server sees it: never more than 2 runs at once
		defer close(watched)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			if q, err := r.c.ScreensQueue(context.Background(), "demo"); err == nil {
				mmu.Lock()
				maxRunning = max(maxRunning, q.Running)
				mmu.Unlock()
			}
		}
	}()

	type out struct {
		res  api.ScreensResult
		err  error
		took time.Duration
	}
	outs := make([]out, len(reqs))
	var wg sync.WaitGroup
	gate := make(chan struct{})
	start := time.Now()
	for i, req := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			t0 := time.Now()
			res, err := r.c.Screens(context.Background(), req)
			outs[i] = out{res, err, time.Since(t0)}
		}()
	}
	close(gate)
	wg.Wait()
	all := time.Since(start)
	close(stop)
	<-watched

	var waited int
	var took []time.Duration
	for i, o := range outs {
		if o.err != nil {
			t.Fatalf("request %d (%s) failed: %v", i, colors[i], o.err)
		}
		want := strings.Trim(strings.TrimPrefix(colors[i], "rgb"), "()")
		for j, s := range o.res.Screens {
			if s.Error != nil {
				t.Fatalf("request %d screen %d: %s", i, j, *s.Error)
			}
			if s.Cached {
				t.Fatalf("request %d screen %d came from the cache: the diffs must differ", i, j)
			}
			if got := r.rgb(s); got != want {
				t.Fatalf("request %d screen %d shows %s, want its own %s: cross-contamination", i, j, got, want)
			}
		}
		if o.res.QueuedMs > 200 {
			waited++
		}
		took = append(took, o.took)
		t.Logf("request %d: %d screens, %s, queue position %d, estimate %d ms, queued %d ms, on %s %+v", i, len(o.res.Screens),
			o.took.Round(time.Millisecond), o.res.QueuePosition, o.res.WaitEstimateMs, o.res.QueuedMs, o.res.Worker, o.res.TimingsMs)
	}
	slices.Sort(took)
	t.Logf("%d simultaneous requests, %d screens each, on 2 slots: all done in %s (fastest %s, slowest %s); %d waited in the queue; at most %d ran at once",
		len(reqs), len(outs[0].res.Screens), all.Round(time.Millisecond), took[0].Round(time.Millisecond), took[len(took)-1].Round(time.Millisecond), waited, maxRunning)
	if maxRunning > 2 {
		t.Fatalf("%d runs at once on 2 slots", maxRunning)
	}
	if waited < len(reqs)-2 {
		t.Fatalf("only %d of %d requests waited in the queue: with 2 slots, %d must", waited, len(reqs), len(reqs)-2)
	}
	r.slotsClean()
}

var stressColors = []string{"rgb(255,0,0)", "rgb(0,128,0)", "rgb(0,0,255)", "rgb(255,255,0)",
	"rgb(255,0,255)", "rgb(0,255,255)", "rgb(128,0,128)", "rgb(255,128,0)"}

// TestScreensConcurrencyStress: 8 requests at once, each with a different diff, on 2 slots. Every
// request completes, every picture is of its own diff, at most 2 run at once and the rest wait in
// the queue, and the slots are clean after.
func TestScreensConcurrencyStress(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		skipScreens(t, "node is not installed")
	}
	spec := api.ScreensSpec{WebDir: "web", DevCmd: "PORT={port} exec node server.js", HealthPath: "/health", SettleMs: 50}
	r := newScreensRig(t, spec, nil, map[string]string{"web/server.js": screensServerJS, "web/color.txt": "rgb(0,0,0)\n"})
	r.capture(screens.Ask{Routes: []string{"/"}, Themes: []string{"light"}, Devices: []string{"desktop"}}, "", 90*time.Second) // warm
	r.stress("web/color.txt", func(c string) string { return c + "\n" }, stressColors, screens.Ask{Routes: []string{"/"}})

	// After them, the base as it is: nothing of any request left behind.
	req := r.request(screens.Ask{Routes: []string{"/"}, Themes: []string{"dark"}, Devices: []string{"mobile"}})
	req.NoCache = true
	res, err := r.c.Screens(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.rgb(res.Screens[0]); got != "0,0,0" {
		t.Fatalf("the base after the stress shows %s", got)
	}
}

// TestScreensTimeoutFreesSlot: a capture that hangs past its wait ends in screens_timeout; the
// machine stops it, resets the slot and frees it, and the next requests get both slots back.
func TestScreensTimeoutFreesSlot(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		skipScreens(t, "node is not installed")
	}
	spec := api.ScreensSpec{WebDir: "web", DevCmd: "PORT={port} exec node server.js", HealthPath: "/health", SettleMs: 50}
	r := newScreensRig(t, spec, nil, map[string]string{"web/server.js": screensServerJS, "web/color.txt": "rgb(0,0,0)\n"})
	one := screens.Ask{Routes: []string{"/"}, Themes: []string{"light"}, Devices: []string{"desktop"}}
	r.capture(one, "", 90*time.Second)

	r.tree.write("web/color.txt", "rgb(255,0,0)\n")
	r.tree.write("web/hung.txt", "x\n")
	hung := r.request(one)
	r.tree.git("checkout", "-q", "-f", "--", ".")
	r.tree.git("clean", "-q", "-fd")
	hung.Flow = "await new Promise(() => {})" // never ends
	hung.WaitS = 4
	start := time.Now()
	_, err := r.c.Screens(context.Background(), hung)
	if e := api.AsError(err); err == nil || e.Code != api.CodeScreensTimeout {
		t.Fatalf("a hung capture: %v, want screens_timeout", err)
	}
	t.Logf("the hung capture timed out after %s", time.Since(start).Round(time.Millisecond))
	// Both slots serve again: two different requests at once.
	var wg sync.WaitGroup
	colors := []string{"rgb(0,128,0)", "rgb(0,0,255)"}
	errs := make([]error, 2)
	ress := make([]api.ScreensResult, 2)
	for i, c := range colors {
		r.tree.write("web/color.txt", c+"\n")
		req := r.request(one)
		req.WaitS = 60
		wg.Add(1)
		go func() {
			defer wg.Done()
			ress[i], errs[i] = r.c.Screens(context.Background(), req)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("request %d after the timeout: %v", i, err)
		}
		if got, want := r.rgb(ress[i].Screens[0]), strings.Trim(strings.TrimPrefix(colors[i], "rgb"), "()"); got != want {
			t.Fatalf("request %d after the timeout shows %s, want %s", i, got, want)
		}
	}
	r.tree.git("checkout", "-q", "-f", "--", ".")
	r.slotsClean()
}
