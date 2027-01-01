package server

import (
	"encoding/json"
	"image/color"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/screens"
)

// asyncCapture posts a capture in the background; the result comes on the channel.
type captureResult struct {
	status int
	res    api.ScreensResult
	err    api.Error
}

func (h *harness) asyncCapture(token string, req api.ScreensRequest) <-chan captureResult {
	ch := make(chan captureResult, 1)
	go func() {
		resp, data := h.do("POST", "/v1/screens", token, req)
		out := captureResult{status: resp.StatusCode}
		if resp.StatusCode == http.StatusOK {
			json.Unmarshal(data, &out.res)
		} else {
			json.Unmarshal(data, &out.err)
		}
		ch <- out
	}()
	return ch
}

func (h *harness) screensQueueNow() api.ScreensQueue {
	h.t.Helper()
	var q api.ScreensQueue
	h.call("GET", "/v1/screens/queue?project=demo", h.admin, nil, &q)
	return q
}

// waitQueued waits until n runs of demo are queued (not taken).
func (h *harness) waitQueued(n int) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for h.screensQueueNow().Queued != n {
		if time.Now().After(deadline) {
			h.t.Fatalf("queue never reached %d queued runs: %+v", n, h.screensQueueNow())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func routeReq(base, path string) api.ScreensRequest {
	return screensReq(base, screens.Targets(screens.Ask{Routes: []string{path}, Themes: []string{"light"}, Devices: []string{"desktop"}})...)
}

// TestScreensQueueFIFO: with one slot, captures wait in order, each told its place and wait,
// and are taken in that order, one per free slot.
func TestScreensQueueFIFO(t *testing.T) {
	h := newHarness(t)
	base, _ := h.screensProject()
	sub := h.token("agent", "submit")
	f := h.screensMachine("shots-1", false)
	f.warm = []api.ScreensWarm{{Project: "demo", Ready: 1}}
	f.poll(10) // online, one slot warm

	var chans []<-chan captureResult
	for i, path := range []string{"/a", "/b", "/c"} {
		chans = append(chans, h.asyncCapture(sub, routeReq(base, path)))
		h.waitQueued(i + 1)
	}
	q := h.screensQueueNow()
	if q.Slots != 1 || q.Queued != 3 || q.Running != 0 || q.WaitEstimateMs != 3*screensRunGuess.Milliseconds() {
		t.Fatalf("queue %+v, want 1 slot, 3 queued, a wait of 3 runs", q)
	}
	// A poll with no free slot is a heartbeat: it takes nothing.
	f.free = 0
	if w := f.poll(10); w != nil {
		t.Fatalf("a machine without a free slot got %+v", w)
	}
	f.free = 1
	for _, want := range []string{"/a", "/b", "/c"} {
		w := f.poll(1000)
		if w == nil || w.Targets[0].Path != want {
			t.Fatalf("took %+v, want the run of %s: first in, first out", w, want)
		}
		if w.DeadlineMs <= 0 || w.DeadlineMs > screensWaitDefault.Milliseconds() {
			t.Fatalf("deadline %d ms: the machine must stop when the request does", w.DeadlineMs)
		}
	}
	for i, ch := range chans {
		r := <-ch
		if r.status != 200 {
			t.Fatalf("capture %d: %d %+v", i, r.status, r.err)
		}
		if r.res.QueuePosition != i || r.res.WaitEstimateMs != estimate(i, 1, screensRunGuess).Milliseconds() {
			t.Fatalf("capture %d: position %d, estimate %d ms", i, r.res.QueuePosition, r.res.WaitEstimateMs)
		}
		if i > 0 && r.res.QueuedMs <= 0 {
			t.Fatalf("capture %d waited in the queue but queued_ms is %d", i, r.res.QueuedMs)
		}
	}
	if q := h.screensQueueNow(); q.Queued != 0 || q.Running != 0 || q.AvgRunMs == screensRunGuess.Milliseconds() {
		t.Fatalf("after the runs %+v: empty, with a measured average", q)
	}
}

func TestScreensEstimate(t *testing.T) {
	avg := 10 * time.Second
	for _, c := range []struct {
		ahead, slots int
		want         time.Duration
	}{{0, 2, 0}, {1, 2, 0}, {2, 2, avg}, {3, 2, avg}, {4, 2, 2 * avg}, {6, 2, 3 * avg}, {0, 0, avg}, {2, 0, 3 * avg}} {
		if got := estimate(c.ahead, c.slots, avg); got != c.want {
			t.Errorf("estimate(%d ahead, %d slots) = %s, want %s", c.ahead, c.slots, got, c.want)
		}
	}
}

// TestScreensDedupe: the same pictures asked twice at once are taken once; when the request
// taking them fails them, the other takes them itself.
func TestScreensDedupe(t *testing.T) {
	h := newHarness(t)
	base, _ := h.screensProject()
	sub := h.token("agent", "submit")
	f := h.screensMachine("shots-1", true)
	f.poll(10)
	req := screensReq(base) // two targets
	a := h.asyncCapture(sub, req)
	h.waitQueued(1)
	b := h.asyncCapture(sub, req)
	partial := screensReq(base, append(req.Targets[:1:1], screens.Targets(screens.Ask{Routes: []string{"/other"}, Themes: []string{"light"}, Devices: []string{"desktop"}})...)...)
	c := h.asyncCapture(sub, partial) // one picture shared, one of its own
	h.waitQueued(2)
	time.Sleep(100 * time.Millisecond)
	if q := h.screensQueueNow(); q.Queued != 2 {
		t.Fatalf("queue %+v: the identical request queued a run of its own", q)
	}
	w1, w2 := f.poll(1000), f.poll(1000)
	if len(w1.Targets) != 2 || len(w2.Targets) != 1 || w2.Targets[0].Path != "/other" {
		t.Fatalf("runs %+v / %+v: the shared picture was taken twice", w1.Targets, w2.Targets)
	}
	ra, rb, rc := <-a, <-b, <-c
	if ra.status != 200 || rb.status != 200 || rc.status != 200 {
		t.Fatalf("statuses %d %d %d: %+v %+v %+v", ra.status, rb.status, rc.status, ra.err, rb.err, rc.err)
	}
	for i := range ra.res.Screens {
		if ra.res.Screens[i].ArtifactID != rb.res.Screens[i].ArtifactID {
			t.Fatalf("screen %d: artifacts %s and %s: not one picture", i, ra.res.Screens[i].ArtifactID, rb.res.Screens[i].ArtifactID)
		}
	}
	if rc.res.Screens[0].ArtifactID != ra.res.Screens[0].ArtifactID || rc.res.Screens[1].ArtifactID == "" {
		t.Fatalf("partial overlap: %+v", rc.res.Screens)
	}

	// The request taking the pictures fails them: the one waiting takes them itself.
	fresh := routeReq(base, "/flaky")
	f.fail = map[int]string{0: "the page threw"}
	a = h.asyncCapture(sub, fresh)
	h.waitQueued(1)
	b = h.asyncCapture(sub, fresh)
	time.Sleep(100 * time.Millisecond)
	f.poll(1000) // a's run fails
	f.fail = nil
	ra = <-a
	if ra.status != 200 || ra.res.Screens[0].Error == nil {
		t.Fatalf("the failed run: %d %+v", ra.status, ra.res.Screens)
	}
	h.waitQueued(1) // b's own run
	f.poll(1000)
	rb = <-b
	if rb.status != 200 || rb.res.Screens[0].Error != nil || rb.res.Screens[0].ArtifactID == "" {
		t.Fatalf("the waiting request did not take the picture itself: %d %+v", rb.status, rb.res.Screens)
	}

	// A key twice in one request is its own, not borrowed from itself: a target asked twice, and
	// a baseline at the base with no patch (the same key as the target).
	twice := routeReq(base, "/twice")
	twice.Targets = append(twice.Targets, twice.Targets[0])
	a = h.asyncCapture(sub, twice)
	h.waitQueued(1)
	f.poll(1000)
	if r := <-a; r.status != 200 || len(r.res.Screens) != 2 || r.res.Screens[1].Error != nil {
		t.Fatalf("a target asked twice: %d %+v %+v", r.status, r.err, r.res.Screens)
	}
	same := routeReq(base, "/same")
	same.BaselineCommit = base
	a = h.asyncCapture(sub, same)
	h.waitQueued(1)
	f.poll(1000)
	if r := <-a; r.status != 200 || r.res.Screens[0].Error != nil || r.res.Screens[0].DiffPct == nil || *r.res.Screens[0].DiffPct != 0 {
		t.Fatalf("a baseline equal to the base: %d %+v %+v", r.status, r.err, r.res.Screens)
	}

	// no_cache neither waits for nor joins another request.
	nc := routeReq(base, "/fresh")
	nc.NoCache = true
	a = h.asyncCapture(sub, nc)
	h.waitQueued(1)
	b = h.asyncCapture(sub, nc)
	h.waitQueued(2)
	f.poll(1000)
	f.poll(1000)
	if ra, rb = <-a, <-b; ra.status != 200 || rb.status != 200 || ra.res.Screens[0].ArtifactID == rb.res.Screens[0].ArtifactID {
		t.Fatal("no_cache requests shared a picture")
	}
}

// TestScreensSilentMachine: a run whose machine stops saying it has it goes to the next free
// slot; the silent machine's late upload is refused. A busy machine that keeps polling (with no
// free slot) keeps its run and stays online.
func TestScreensSilentMachine(t *testing.T) {
	old := screensSilent
	screensSilent = 1500 * time.Millisecond
	t.Cleanup(func() { screensSilent = old })
	h := newHarness(t)
	base, _ := h.screensProject()
	sub := h.token("agent", "submit")

	// Busy, not silent: heartbeats keep the run where it is.
	busy := h.screensMachine("shots-busy", true)
	busy.hold = true
	busy.poll(10)
	a := h.asyncCapture(sub, routeReq(base, "/busy"))
	h.waitQueued(1)
	w := busy.poll(1000)
	busy.held, busy.free = []string{w.RunID}, 0
	for range 4 {
		busy.poll(500)
	}
	if q := h.screensQueueNow(); q.Running != 1 || q.Queued != 0 {
		t.Fatalf("a busy machine's run was taken from it: %+v", q)
	}
	busy.held, busy.free = nil, 1
	busy.hold = false
	h.call("PUT", "/v1/machine/screens/"+w.RunID+"/screens/0", busy.token, pngOf(color.White), nil)
	h.call("POST", "/v1/machine/screens/"+w.RunID+"/report", busy.token, api.ScreensReport{}, nil)
	if r := <-a; r.status != 200 {
		t.Fatalf("the busy machine's run: %d %+v", r.status, r.err)
	}

	// Silent: it took the run and went away.
	gone := h.screensMachine("shots-gone", true)
	gone.hold = true
	gone.poll(10)
	b := h.asyncCapture(sub, routeReq(base, "/silent"))
	h.waitQueued(1)
	lost := gone.poll(1000)
	if lost == nil {
		t.Fatal("no run")
	}
	next := h.screensMachine("shots-next", true)
	next.poll(10)
	h.waitQueued(1) // back at the head of the queue
	w = next.poll(1000)
	if w == nil || w.RunID != lost.RunID {
		t.Fatalf("the silent machine's run did not go to the next machine: %+v", w)
	}
	if r := <-b; r.status != 200 || r.res.Worker != "shots-next" {
		t.Fatalf("after the requeue: %d worker %q %+v", r.status, r.res.Worker, r.err)
	}
	e, _ := h.fail("PUT", "/v1/machine/screens/"+lost.RunID+"/screens/0", gone.token, pngOf(color.Black), api.CodeStaleLease)
	if !strings.Contains(e.Message, "another machine") {
		t.Fatalf("late upload: %s", e.Message)
	}
}
