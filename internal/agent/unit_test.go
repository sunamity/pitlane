package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

func TestLogBufferPendingAck(t *testing.T) {
	var b logBuffer
	b.Write([]byte("hello "))
	b.Write([]byte("world"))
	off, p := b.pending(4)
	if off != 0 || string(p) != "hell" {
		t.Fatalf("pending = %d %q", off, p)
	}
	b.ack(4)
	off, p = b.pending(100)
	if off != 4 || string(p) != "o world" {
		t.Fatalf("after ack: %d %q", off, p)
	}
	if b.base != 4 || len(b.data) != 7 {
		t.Fatalf("accepted bytes are not dropped: base %d len %d", b.base, len(b.data))
	}
	b.ack(100) // the server can't hold more than we wrote: clamp
	if off, p = b.pending(100); off != 11 || len(p) != 0 || b.unsent() != 0 || b.Size() != 11 {
		t.Fatalf("after full ack: %d %q unsent %d", off, p, b.unsent())
	}
	b.Write([]byte("!"))
	if off, p = b.pending(100); off != 11 || string(p) != "!" {
		t.Fatalf("after more writes: %d %q", off, p)
	}
}

// fakeLog is a machine.log endpoint with knobs, used through a logClient.
type fakeLog struct {
	mu        sync.Mutex
	log       []byte
	calls     []int64 // offsets posted
	conflicts int     // answer the next N posts with 409 conflict + accepted
	lose      int     // pretend the first N bytes ever accepted were lost (server restart)
	stale     bool
	cancel    bool
	preempt   bool
	capBody   int // accept at most this many bytes per post (0 = all)
}

func (f *fakeLog) Log(_ context.Context, _, _ string, off int64, p []byte, _ int64, _ string) (api.LogReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, off)
	if f.stale {
		return api.LogReply{}, &api.Error{Code: api.CodeStaleLease, Status: 409}
	}
	if f.conflicts > 0 {
		f.conflicts--
		return api.LogReply{}, &logConflict{err: &api.Error{Code: api.CodeConflict, Status: 409}, accepted: int64(len(f.log))}
	}
	if off > int64(len(f.log)) {
		return api.LogReply{}, &logConflict{err: &api.Error{Code: api.CodeConflict, Status: 409}, accepted: int64(len(f.log))}
	}
	p = p[int64(len(f.log))-off:] // overlap: keep only the new part
	if f.capBody > 0 && len(p) > f.capBody {
		p = p[:f.capBody]
	}
	f.log = append(f.log, p...)
	return api.LogReply{Accepted: int64(len(f.log)), Cancel: f.cancel, Preempt: f.preempt}, nil
}

func TestUploaderSendsAtOffsetsInChunks(t *testing.T) {
	f := &fakeLog{}
	b := &logBuffer{}
	u := &uploader{c: f, jobID: "j", lease: "l", buf: b, chunk: 4}
	ctx := context.Background()
	if err := u.sync(ctx); err != nil { // heartbeat with nothing to send
		t.Fatal(err)
	}
	b.Write([]byte("0123456789"))
	if err := u.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if string(f.log) != "0123456789" {
		t.Fatalf("server log %q", f.log)
	}
	want := []int64{0, 0, 4, 8}
	if len(f.calls) != len(want) {
		t.Fatalf("offsets %v want %v", f.calls, want)
	}
	for i := range want {
		if f.calls[i] != want[i] {
			t.Fatalf("offsets %v want %v", f.calls, want)
		}
	}
	// A server that takes less than sent: the rest goes from its accepted offset.
	f.capBody = 3
	b.Write([]byte("abcdefg"))
	if err := u.flush(ctx); err != nil {
		t.Fatal(err)
	}
	if string(f.log) != "0123456789abcdefg" {
		t.Fatalf("server log %q", f.log)
	}
}

func TestUploaderResendsFromAcceptedOnConflict(t *testing.T) {
	f := &fakeLog{}
	b := &logBuffer{}
	u := &uploader{c: f, jobID: "j", lease: "l", buf: b}
	ctx := context.Background()
	b.Write([]byte("first "))
	if err := u.sync(ctx); err != nil {
		t.Fatal(err)
	}
	// The server holds more than we think (it stored a post whose reply we never saw): its 409
	// carries accepted, and we continue from there instead of sending those bytes twice.
	f.log = append(f.log, []byte("second ")...)
	b.Write([]byte("second third"))
	f.conflicts = 1
	if err := u.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if string(f.log) != "first second third" {
		t.Fatalf("server log %q", f.log)
	}
}

func TestUploaderStaleAndCancel(t *testing.T) {
	f := &fakeLog{cancel: true}
	b := &logBuffer{}
	var cancelled, stale bool
	u := &uploader{c: f, buf: b, onCancel: func() { cancelled = true }, onStale: func() { stale = true }}
	if err := u.sync(context.Background()); err != nil || !cancelled {
		t.Fatalf("cancel flag not seen: %v %v", err, cancelled)
	}
	f.stale = true
	b.Write([]byte("x"))
	if err := u.sync(context.Background()); !errors.Is(err, errStaleLease) || !stale {
		t.Fatalf("stale: %v %v", err, stale)
	}
	if err := u.flush(context.Background()); !errors.Is(err, errStaleLease) {
		t.Fatalf("flush on stale: %v", err)
	}
}

func TestUploaderLoopHeartbeats(t *testing.T) {
	f := &fakeLog{}
	u := &uploader{c: f, buf: &logBuffer{}, interval: 10 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	u.loop(ctx, nil)
	f.mu.Lock()
	n := len(f.calls)
	f.mu.Unlock()
	if n < 3 {
		t.Fatalf("only %d heartbeats in 100ms at a 10ms interval", n)
	}
}

// manualClock is a fake monotonic clock for the uploader.
type manualClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *manualClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *manualClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// failingLog answers every post with err (after blocking until ctx ends, if hang is set).
type failingLog struct {
	err   error
	hang  bool
	mu    sync.Mutex
	calls int
}

func (f *failingLog) Log(ctx context.Context, _, _ string, _ int64, _ []byte, _ int64, _ string) (api.LogReply, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.hang {
		<-ctx.Done()
		return api.LogReply{}, ctx.Err()
	}
	return api.LogReply{}, f.err
}

func (f *failingLog) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// A machine cut off from the server keeps the job and retries heartbeats past a full lease TTL
// (the server may have stalled and kept the lease), until four TTLs have passed since the last
// successful one; then it stops the job (no report): the server has surely requeued it.
// Measured on the injected clock, so the test does not wait minutes.
func TestUploaderStopsAfterGiveUpWithoutHeartbeat(t *testing.T) {
	clk := &manualClock{t: time.Unix(1000, 0)}
	f := &fakeLog{}
	stale := make(chan struct{})
	u := &uploader{c: f, jobID: "j", buf: &logBuffer{}, interval: time.Millisecond, ttl: 30 * time.Second,
		now: clk.now, onStale: func() { close(stale) }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); u.loop(ctx, t.Logf) }()

	// Healthy heartbeats for a while: the reference moves along with the clock. Two posts after
	// each step guarantee one was sent after it.
	healthy := func() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }
	for i := 0; i < 5; i++ {
		clk.advance(20 * time.Second)
		waitCalls(t, healthy, healthy()+2)
	}
	// The server stops answering: every post fails. A full TTL later, and 119 s later, the job
	// still runs and posts.
	down := &failingLog{err: errors.New("context deadline exceeded")}
	u.mu.Lock()
	u.c = down
	u.mu.Unlock()
	waitCalls(t, down.n, 1)
	for _, d := range []time.Duration{31 * time.Second, 88 * time.Second} {
		clk.advance(d)
		waitCalls(t, down.n, down.n()+2)
		select {
		case <-stale:
			t.Fatal("stopped before four lease TTLs without heartbeat")
		default:
		}
	}
	clk.advance(2 * time.Second)
	select {
	case <-stale:
	case <-time.After(5 * time.Second):
		t.Fatal("still running four lease TTLs after the last successful heartbeat")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not return after stopping the job")
	}
}

// The server comes back after a stall longer than the TTL and kept the lease: the next post
// succeeds and the job goes on.
func TestUploaderOutlivesServerStall(t *testing.T) {
	clk := &manualClock{t: time.Unix(1000, 0)}
	f := &fakeLog{}
	stale := make(chan struct{})
	u := &uploader{c: f, jobID: "j", buf: &logBuffer{}, interval: time.Millisecond, ttl: 30 * time.Second,
		now: clk.now, onStale: func() { close(stale) }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); u.loop(ctx, t.Logf) }()
	healthy := func() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }
	waitCalls(t, healthy, 2)
	down := &failingLog{err: errors.New("context deadline exceeded")}
	u.mu.Lock()
	u.c = down
	u.mu.Unlock()
	waitCalls(t, down.n, 1)
	clk.advance(50 * time.Second) // a stall longer than the TTL
	waitCalls(t, down.n, down.n()+2)
	u.mu.Lock()
	u.c = f
	u.mu.Unlock()
	n := healthy()
	waitCalls(t, healthy, n+2)
	clk.advance(100 * time.Second) // well past four TTLs from the stall's start: posts succeed
	waitCalls(t, healthy, healthy()+2)
	select {
	case <-stale:
		t.Fatal("the job was stopped though the server took its heartbeats again")
	default:
	}
	cancel()
	<-done
}

func waitCalls(t *testing.T, n func() int, want int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); n() < want; {
		if time.Now().After(deadline) {
			t.Fatalf("%d calls, want %d", n(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// A post that hangs (a partition with no reset) must not hold the job past four lease TTLs.
func TestUploaderHangingHeartbeatHonoursGiveUp(t *testing.T) {
	f := &failingLog{hang: true}
	stale := make(chan struct{})
	u := &uploader{c: f, jobID: "j", buf: &logBuffer{}, interval: 10 * time.Millisecond, ttl: 300 * time.Millisecond,
		onStale: func() { close(stale) }}
	start := time.Now()
	go u.loop(context.Background(), nil)
	select {
	case <-stale:
		if d := time.Since(start); d < 1200*time.Millisecond {
			t.Fatalf("stopped after %s, before four TTLs", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a hanging heartbeat kept the job past four lease TTLs")
	}
}

// A machine whose token was revoked (machines.remove) or lost its scope stops at once, like a
// stale lease, and never reports.
func TestUploaderUnauthorizedIsRevoked(t *testing.T) {
	for _, code := range []string{api.CodeUnauthorized, api.CodeForbidden, api.CodeStaleLease} {
		f := &failingLog{err: &api.Error{Code: code, Status: api.StatusOf(code)}}
		stale := make(chan struct{})
		var once sync.Once
		u := &uploader{c: f, jobID: "j", buf: &logBuffer{}, interval: time.Hour, onStale: func() { once.Do(func() { close(stale) }) }}
		done := make(chan struct{})
		go func() { defer close(done); u.loop(context.Background(), nil) }()
		select {
		case <-stale:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: job not stopped", code)
		}
		<-done
		if n := f.n(); n != 1 {
			t.Errorf("%s: %d posts, want 1 (no retry)", code, n)
		}
		if err := u.flush(context.Background()); !errors.Is(err, errStaleLease) {
			t.Errorf("%s: flush = %v, want stale (no report)", code, err)
		}
	}
}

// Past a full TTL without a successful heartbeat the job runs on; when the machine gets through
// and the server answers that the lease is gone (it gave the job to another machine), the job
// stops at once and never reports, so its result cannot overwrite the other run's.
func TestUploaderStaleAfterTTLStopsWithoutReport(t *testing.T) {
	clk := &manualClock{t: time.Unix(1000, 0)}
	stale := make(chan struct{})
	var once sync.Once
	down := &failingLog{err: errors.New("context deadline exceeded")}
	u := &uploader{c: down, jobID: "j", buf: &logBuffer{}, interval: time.Millisecond, ttl: 30 * time.Second,
		now: clk.now, onStale: func() { once.Do(func() { close(stale) }) }}
	done := make(chan struct{})
	go func() { defer close(done); u.loop(context.Background(), t.Logf) }()
	waitCalls(t, down.n, 1)
	clk.advance(45 * time.Second) // past one TTL: still running
	waitCalls(t, down.n, down.n()+2)
	select {
	case <-stale:
		t.Fatal("stopped at one TTL")
	default:
	}
	gone := &failingLog{err: &api.Error{Code: api.CodeStaleLease, Status: api.StatusOf(api.CodeStaleLease)}}
	u.mu.Lock()
	u.c = gone
	u.mu.Unlock()
	select {
	case <-stale:
	case <-time.After(5 * time.Second):
		t.Fatal("a stale lease did not stop the job")
	}
	<-done
	if err := u.flush(context.Background()); !errors.Is(err, errStaleLease) {
		t.Errorf("flush = %v, want stale (no report)", err)
	}
}

func TestBackoff(t *testing.T) {
	b := newBackoff(time.Second, 30*time.Second)
	b.rnd = func() float64 { return 0.999999 }
	var got []time.Duration
	for i := 0; i < 8; i++ {
		got = append(got, b.Next().Round(time.Second))
	}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30}
	for i := range want {
		if got[i] != want[i]*time.Second {
			t.Fatalf("delays %v want %v (seconds)", got, want)
		}
	}
	b.rnd = func() float64 { return 0 }
	if d := b.Next(); d != 15*time.Second {
		t.Fatalf("jitter floor: %v want half of max", d)
	}
	b.Reset()
	if d := b.Next(); d != 500*time.Millisecond {
		t.Fatalf("after reset: %v", d)
	}
	b = newBackoff(time.Second, 30*time.Second)
	for i := 0; i < 100; i++ {
		if d := b.Next(); d < 500*time.Millisecond || d > 30*time.Second {
			t.Fatalf("delay %v out of bounds", d)
		}
	}
}

func TestCollectOutputs(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, n int) {
		if err := os.WriteFile(filepath.Join(dir, name), bytes.Repeat([]byte("x"), n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", 400)
	write("b.txt", 500)
	write("c.txt", 200) // 400+500+200 > 1000: skipped
	write("d.txt", 100) // still fits after c is skipped
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "nested.txt"), []byte("n"), 0o644)
	secret := filepath.Join(t.TempDir(), "host-secret")
	os.WriteFile(secret, []byte("host only"), 0o600)
	os.Symlink(secret, filepath.Join(dir, "link"))

	outs, notes, err := collectOutputs(dir, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 3 || len(outs["a.txt"]) != 400 || len(outs["b.txt"]) != 500 || len(outs["d.txt"]) != 100 {
		t.Fatalf("outputs: %v", keys(outs))
	}
	joined := strings.Join(notes, "\n")
	for _, want := range []string{"c.txt skipped: outputs_max", "link skipped", "sub skipped"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("notes %q lack %q", joined, want)
		}
	}
	if _, err := readNoFollow(filepath.Join(dir, "link"), 1000); err == nil {
		t.Fatal("readNoFollow followed a symlink")
	}
	// Default cap when the spec has none.
	if outs, _, _ := collectOutputs(dir, 0); len(outs) != 4 {
		t.Fatalf("default cap: %v", keys(outs))
	}
}

func keys[V any](m map[string]V) []string { return sortedKeys(m) }

func TestConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "agent.yaml")
	c := &Config{Server: "http://pitlane.example:7070/", Token: "secret", Name: "m1",
		Budget: api.Budget{CPUs: 6, Memory: "16GiB", Jobs: 2}, Labels: []string{"gpu"}}
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	raw, _ := os.ReadFile(path)
	for _, k := range []string{"server:", "token:", "budget:", "cpus: 6", "memory: 16GiB", "jobs: 2"} {
		if !strings.Contains(string(raw), k) {
			t.Fatalf("yaml lacks %q:\n%s", k, raw)
		}
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Server != "http://pitlane.example:7070" || got.Budget.CPUs != 6 || got.HelperImage != DefaultHelperImage() ||
		got.Budget.Jobs != 2 || !strings.HasSuffix(got.WorkDir, filepath.Join(".pitlane", "agent")) || got.Labels[0] != "gpu" {
		t.Fatalf("loaded %+v", got)
	}
	if err := os.WriteFile(path, []byte("budget: {cpus: 2, memory: 4GiB, jobs: 0.5}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "budget.jobs") {
		t.Fatalf("fractional jobs: %v", err)
	}
	// A partial config loads (doctor inspects it); Validate and New refuse it.
	os.WriteFile(path, []byte("server: x\nbudget: {cpus: 0, memory: lots, jobs: -1}\n"), 0o600)
	partial, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("partial config: %v", err)
	}
	if _, err := New(partial); err == nil {
		t.Fatal("New accepted an invalid config")
	}
	err = partial.Validate()
	if err == nil || !strings.Contains(err.Error(), "token is required") || !strings.Contains(err.Error(), "budget.memory") || !strings.Contains(err.Error(), "budget.jobs") {
		t.Fatalf("validation: %v", err)
	}
}

func TestMachineLabels(t *testing.T) {
	got := machineLabels([]string{"gpu", "linux"}, "arm64")
	if strings.Join(got, ",") != "gpu,linux,arm64" {
		t.Fatalf("labels %v", got)
	}
}

func TestMachineClientErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			json.NewEncoder(w).Encode(api.Error{Code: api.CodeUnauthorized, Message: "bad token"})
			return
		}
		switch {
		case r.URL.Path == "/v1/machine/lease":
			w.WriteHeader(204)
		case strings.HasSuffix(r.URL.Path, "/attempt/log"):
			off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			if off == 7 { // the server's shape: plain error body, accepted in a header
				w.Header().Set("X-Pitlane-Accepted", "3")
				w.WriteHeader(409)
				w.Write([]byte(`{"code":"conflict","message":"gap"}`))
				return
			}
			if off != 0 {
				w.WriteHeader(409)
				w.Write([]byte(`{"code":"conflict","message":"gap","accepted":0}`))
				return
			}
			w.WriteHeader(409)
			w.Write([]byte(`{"code":"stale_lease","message":"moved on"}`))
		case strings.HasSuffix(r.URL.Path, "/attempt/report"):
			w.WriteHeader(502)
			w.Write([]byte("bad gateway"))
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	c := newMachineClient(srv.URL, "tok", "")
	if l, err := c.Lease(ctx, api.LeaseRequest{WaitMs: 10}); l != nil || err != nil {
		t.Fatalf("204 lease: %v %v", l, err)
	}
	_, err := c.Log(ctx, "j", "l", 5, nil, 0, "")
	var lc *logConflict
	if !errors.As(err, &lc) || lc.accepted != 0 || !isCode(err, api.CodeConflict) {
		t.Fatalf("conflict: %#v", err)
	}
	_, err = c.Log(ctx, "j", "l", 7, nil, 0, "")
	if !errors.As(err, &lc) || lc.accepted != 3 {
		t.Fatalf("conflict with header: %#v", err)
	}
	if _, err := c.Log(ctx, "j", "l", 0, nil, 0, ""); !isCode(err, api.CodeStaleLease) || retryable(err) {
		t.Fatalf("stale: %v", err)
	}
	if err := c.Report(ctx, "j", "l", api.Report{}); !retryable(err) || !isCode(err, api.CodeInternal) {
		t.Fatalf("502: %v", err)
	}
	bad := newMachineClient(srv.URL, "nope", "")
	if _, err := bad.Lease(ctx, api.LeaseRequest{}); !isCode(err, api.CodeUnauthorized) {
		t.Fatalf("401: %v", err)
	}
}

func TestSanitize(t *testing.T) {
	if s := sanitize("job/42:a b"); s != "job-42-a-b" {
		t.Fatal(s)
	}
}

func lines(from, to int) string {
	var sb strings.Builder
	for i := from; i < to; i++ {
		fmt.Fprintf(&sb, "line %04d .................................................\n", i)
	}
	return sb.String()
}

var droppedRE = regexp.MustCompile(`\[pitlane\] dropped (\d+) bytes of log\n`)

// The unsent part is capped: the oldest unsent bytes go, one marker says how many, and the newest
// lines are kept whole.
func TestLogBufferCapsUnsent(t *testing.T) {
	b := &logBuffer{max: 1000}
	all := lines(0, 200)
	for i := 0; i < 200; i++ {
		b.Write([]byte(lines(i, i+1)))
	}
	if n := b.unsent(); n > 1000 {
		t.Fatalf("unsent %d > cap", n)
	}
	off, p := b.pending(1 << 20)
	m := droppedRE.FindAllSubmatchIndex(p, -1)
	if off != 0 || len(m) != 1 || m[0][0] != 0 {
		t.Fatalf("want one marker at the start, got %q", p)
	}
	n, _ := strconv.Atoi(string(p[m[0][2]:m[0][3]]))
	kept := p[m[0][1]:]
	if n+len(kept) != len(all) || !strings.HasSuffix(all, string(kept)) || !strings.HasPrefix(string(kept), "line ") {
		t.Fatalf("dropped %d + kept %d != %d, or kept is not the tail at a line start: %q", n, len(kept), len(all), kept)
	}
}

// Bytes in flight (handed to a post, not yet answered) are never dropped, so the server's ack
// covers exactly what was sent; drops happen after them, and once the marker is sent a new drop
// gets a new marker.
func TestLogBufferKeepsInFlight(t *testing.T) {
	b := &logBuffer{max: 600}
	b.Write([]byte(lines(0, 5)))
	off, sent := b.pending(1 << 20)
	b.Write([]byte(lines(5, 100))) // over the cap while the post is in flight
	server := append([]byte(nil), sent...)
	b.ack(off + int64(len(sent)))
	off, p := b.pending(1 << 20)
	if off != int64(len(sent)) || !bytes.HasPrefix(p, []byte("[pitlane] dropped ")) {
		t.Fatalf("after the in-flight chunk: off %d %q", off, p)
	}
	server = append(server, p...)
	b.ack(off + int64(len(p)))
	b.Write([]byte(lines(100, 200)))
	off, p = b.pending(1 << 20)
	server = append(server, p...)
	if !strings.HasPrefix(string(server), lines(0, 5)) || len(droppedRE.FindAll(server, -1)) != 2 ||
		!strings.HasSuffix(string(server), lines(199, 200)) {
		t.Fatalf("server log:\n%s", server)
	}
}

// blockingLog holds every post until released, so the test can write while one is in flight.
type blockingLog struct {
	fakeLog
	entered chan struct{}
	release chan struct{}
}

func (f *blockingLog) Log(ctx context.Context, j, l string, off int64, p []byte, mem int64, phase string) (api.LogReply, error) {
	if len(p) > 0 {
		select { // only the first post is announced; later ones pass once released
		case f.entered <- struct{}{}:
		default:
		}
		<-f.release
	}
	return f.fakeLog.Log(ctx, j, l, off, p, mem, phase)
}

func TestLogBufferWriteDuringPost(t *testing.T) {
	f := &blockingLog{entered: make(chan struct{}, 1), release: make(chan struct{})}
	b := &logBuffer{max: 800}
	u := &uploader{c: f, jobID: "j", buf: b}
	b.Write([]byte(lines(0, 3)))
	done := make(chan error, 1)
	go func() { done <- u.sync(context.Background()) }()
	select {
	case <-f.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the post never started")
	}
	b.Write([]byte(lines(3, 300))) // the job keeps logging while the post hangs
	close(f.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := u.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := string(f.log)
	if !strings.HasPrefix(got, lines(0, 3)+"[pitlane] dropped ") || !strings.HasSuffix(got, lines(299, 300)) ||
		len(droppedRE.FindAllString(got, -1)) != 1 {
		t.Fatalf("server log:\n%s", got)
	}
}

// Source guard (architecture §8): in the agent's code, containers are created only through
// createContainer (labels and hardening stamped), and Docker selectors are built only in owned
// (agent name + install id), so every list and remove is filtered by both labels.
func TestDockerCallSitesAreGuarded(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range pkgs {
		for fname, f := range pkg.Files {
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					switch sel.Sel.Name {
					case "ContainerCreate":
						if fn.Name.Name != "createContainer" {
							t.Errorf("%s: %s calls ContainerCreate directly; use createContainer", fname, fn.Name.Name)
						}
					case "Select":
						if x, ok := sel.X.(*ast.Ident); ok && x.Name == "docker" && fn.Name.Name != "owned" {
							t.Errorf("%s: %s builds a docker.Selector; use a.owned()", fname, fn.Name.Name)
						}
					}
					return true
				})
			}
		}
	}
}

func TestCreateContainerStampsHardening(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"Id":"c1"}`))
	}))
	defer srv.Close()
	a, err := New(&Config{Server: "http://x", Token: "t", Name: "m1", Budget: api.Budget{CPUs: 1, Memory: "1GiB"},
		DockerHost: "tcp://" + strings.TrimPrefix(srv.URL, "http://"), InstallID: "i1", CgroupParent: "pitlane.slice"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := dockerConfigWithLabel(LabelAgent, "spoofed")
	cfg.HostConfig.Memory = 96 << 20
	cfg.HostConfig.NanoCPUs = 6e9
	a.runtimeCPUs.Store(4)
	if _, err := a.createContainer(context.Background(), "", cfg); err != nil {
		t.Fatal(err)
	}
	hc := got["HostConfig"].(map[string]any)
	if hc["MemorySwap"] != float64(96<<20) {
		t.Fatalf("MemorySwap %v: a memory-limited container must not swap", hc["MemorySwap"])
	}
	if hc["NanoCpus"] != 4e9 {
		t.Fatalf("NanoCpus %v: a container must not ask for more CPUs than the runtime has", hc["NanoCpus"])
	}
	labels := got["Labels"].(map[string]any)
	if hc["PidsLimit"] != float64(DefaultPidsLimit) || fmt.Sprint(hc["CapDrop"]) != "[ALL]" ||
		fmt.Sprint(hc["CapAdd"]) != "[CHOWN DAC_OVERRIDE FOWNER SETUID SETGID KILL NET_BIND_SERVICE]" ||
		fmt.Sprint(hc["SecurityOpt"]) != "[no-new-privileges]" || hc["CgroupParent"] != "pitlane.slice" {
		t.Fatalf("host config %v", hc)
	}
	if labels[LabelAgent] != "m1" || labels[LabelInstall] != "i1" || labels["x"] != "y" {
		t.Fatalf("labels %v: the agent's own labels must win", labels)
	}
}

func dockerConfigWithLabel(k, v string) docker.ContainerConfig {
	return docker.ContainerConfig{Image: "x", Labels: map[string]string{k: v, "x": "y"}}
}

func TestStaleVolumes(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	vols := []docker.Volume{{Name: "old"}, {Name: "recent"}, {Name: "unknown"}}
	state := map[string]time.Time{"old": now.Add(-15 * day), "recent": now.Add(-2 * day), "gone": now.Add(-100 * day)}
	remove, next := staleVolumes(vols, state, now, 14*day)
	if fmt.Sprint(remove) != "[old]" {
		t.Fatalf("remove %v", remove)
	}
	if !next["recent"].Equal(now.Add(-2*day)) || !next["unknown"].Equal(now) || len(next) != 2 {
		t.Fatalf("next state %v: unknown volumes start now, deleted ones are forgotten", next)
	}
	if remove, _ := staleVolumes(vols, state, now, 0); len(remove) != 0 {
		t.Fatalf("retention 0 removes nothing: %v", remove)
	}
}

func TestReadyDurations(t *testing.T) {
	for _, tc := range []struct {
		r                 api.Ready
		timeout, interval time.Duration
	}{
		{api.Ready{}, 60 * time.Second, time.Second},
		{api.Ready{Timeout: "5s", Interval: "250ms"}, 5 * time.Second, 250 * time.Millisecond},
		{api.Ready{Timeout: "5s", Interval: "1ms"}, 5 * time.Second, api.MinReadyInterval},
		{api.Ready{Timeout: "-1s", Interval: "soon"}, 60 * time.Second, time.Second},
	} {
		if to, iv := readyDurations(tc.r); to != tc.timeout || iv != tc.interval {
			t.Errorf("%+v: %s %s, want %s %s", tc.r, to, iv, tc.timeout, tc.interval)
		}
	}
}

// When the runtime's wait fails, an early exit is still seen, by polling the container's state.
func TestWatchExitPollsWhenTheWaitFails(t *testing.T) {
	var mu sync.Mutex
	inspects := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/wait"):
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"message":"wait broke"}`))
		case strings.HasSuffix(r.URL.Path, "/json"):
			mu.Lock()
			inspects++
			running := inspects < 2
			mu.Unlock()
			fmt.Fprintf(w, `{"State":{"Running":%t,"ExitCode":3}}`, running)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	a, err := New(&Config{Server: "http://x", Token: "t", Name: "m1", Budget: api.Budget{CPUs: 1, Memory: "1GiB"},
		DockerHost: "tcp://" + strings.TrimPrefix(srv.URL, "http://"), InstallID: "i1"})
	if err != nil {
		t.Fatal(err)
	}
	j := &job{a: a, l: &api.Lease{JobID: "j1"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	select {
	case code := <-j.watchExit(ctx, "c1"):
		if code != 3 {
			t.Errorf("exit code %d, want 3", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the exit was never seen")
	}
}

// Volume names hash their parts: no choice of names makes two different caches share a volume.
func TestVolumeNamesAreUnambiguous(t *testing.T) {
	if volumeName("pitlane-cache-", "default", "a-b", "c") == volumeName("pitlane-cache-", "default", "a", "b-c") {
		t.Error("project a-b's cache c and project a's cache b-c share a volume")
	}
	if volumeName("pitlane-git-", "org1", "app") == volumeName("pitlane-git-", "org2", "app") {
		t.Error("two orgs' projects share a mirror")
	}
	if n := volumeName("pitlane-cache-", "default", "p", "c"); len(n) != len("pitlane-cache-")+16 {
		t.Errorf("volume name %q", n)
	}
	// The agent's mounts are what api.ReservedPaths keeps caches away from; the workspace is
	// api.ReservedMounts (a cache may sit inside the checkout, not replace it).
	for _, p := range []string{pathMirror, pathIn, pathOut} {
		reserved := false
		for _, r := range api.ReservedPaths {
			reserved = reserved || p == r || strings.HasPrefix(p, r+"/")
		}
		if !reserved {
			t.Errorf("%s is not in api.ReservedPaths", p)
		}
	}
	if !slices.Contains(api.ReservedMounts, pathWorkspace) {
		t.Errorf("%s is not in api.ReservedMounts", pathWorkspace)
	}
}

// On Linux a machine builds images only under cgroup_parent or with allow_unbounded_builds.
func TestBuildRefusal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the Linux rule")
	}
	for _, c := range []struct {
		cfg  Config
		want bool // refused
	}{
		{Config{}, true},
		{Config{CgroupParent: "pitlane.slice"}, false},
		{Config{AllowUnboundedBuilds: true}, false},
	} {
		a := &Agent{cfg: &c.cfg, logger: log.New(io.Discard, "", 0)}
		if got := a.buildRefusal() != ""; got != c.want {
			t.Errorf("%+v: refused %v, want %v", c.cfg, got, c.want)
		}
	}
}

// An error before the command starts is the machine's (an infrastructure error, which the
// server runs again elsewhere) unless the job causes it itself; one after it started, a cancel
// and one the job causes never are.
func TestFailMarksInfra(t *testing.T) {
	j := &job{log: &logBuffer{}}
	j.phase.Store(api.PhaseSetup)
	ctx := context.Background()
	for _, c := range []struct {
		err   error
		infra bool
	}{
		{fmt.Errorf("helper image pitlane-base:v1: %w", &docker.Error{Status: 503, Message: "Docker Desktop is unable to start"}), true},
		{errors.New("create job container: dial unix /var/run/docker.sock: connect: no such file or directory"), true},
		{jobFault{errors.New("image build failed: exit 3")}, false},
		{fmt.Errorf("service db: %w", errServices{&errNotReady{service: "db", timeout: "30s"}}), false},
		{jobFault{fmt.Errorf("pull image nope:1: %w", &docker.Error{Status: 404, Message: "manifest unknown"})}, false},
		// The image has no sh: Docker refuses the start the same way on every machine.
		{badRequest(fmt.Errorf("start job container: %w", &docker.Error{Status: 400, Message: `exec: "sh": executable file not found in $PATH`})), false},
		{badRequest(fmt.Errorf("start job container: %w", &docker.Error{Status: 500, Message: "no space left on device"})), true},
		// The runtime does not see the agent's own directory (stale file sharing after a sleep).
		{badRequest(fmt.Errorf("create job container: %w", &docker.Error{Status: 400, Message: `invalid mount config for type "bind": bind source path does not exist: /host_mnt/Users/bob/.pitlane/agent/jobs/j1/out`})), true},
		// More CPUs than this runtime has: another machine may have them.
		{badRequest(fmt.Errorf("create job container: %w", &docker.Error{Status: 400, Message: "Range of CPUs is from 0.01 to 4.00, as there are only 4 CPUs available"})), true},
	} {
		if r := j.fail(ctx, c.err); r.State != api.StateError || r.Infra != c.infra {
			t.Errorf("%v: %+v, want infra %v", c.err, r, c.infra)
		}
	}
	for _, c := range []struct {
		status  int
		refused bool
	}{{404, true}, {400, true}, {408, false}, {429, false}, {502, false}, {503, false}} {
		err := fmt.Errorf("fetch bundle: %w", &api.Error{Code: "x", Message: "x", Status: c.status})
		if got := bundleRefused(err); got != c.refused {
			t.Errorf("bundle %d: refused %v", c.status, got)
		}
	}
	if bundleRefused(errors.New("fetch bundle: connection refused")) {
		t.Error("a network error is no refusal")
	}
	// A machine that upgrades hands a job it cannot run on its release back: yielded, not infra.
	if r := j.fail(ctx, fmt.Errorf("service db: %w", errUpgrading{"image x is not built"})); r.State != api.StateYielded || r.Reason != api.YieldUpgrade || r.Infra {
		t.Errorf("upgrading: %+v", r)
	}
	// Its release may not build the job's image (base_mismatch): handed back, for the server to decide.
	if r := j.fail(ctx, fmt.Errorf("service db: %w", errRelease{"image x is not built"})); r.State != api.StateYielded || r.Reason != api.YieldRelease || r.Infra {
		t.Errorf("release: %+v", r)
	}
	// It may not build and no builder did: handed back, for the server to run it elsewhere.
	if r := j.fail(ctx, fmt.Errorf("service db: %w", errNoBuilder{"image x is not built"})); r.State != api.StateYielded || r.Reason != api.YieldNoBuilder || r.Infra {
		t.Errorf("no builder: %+v", r)
	}
	cctx, cancel := context.WithCancelCause(ctx)
	cancel(errCancelled)
	if r := j.fail(cctx, errors.New("x")); r.Infra || r.State != api.StateCancelled {
		t.Errorf("cancelled: %+v", r)
	}
	j.phase.Store(api.PhaseRunning)
	if r := j.fail(ctx, errors.New("wait for job container: EOF")); r.Infra {
		t.Errorf("after the command started: %+v", r)
	}
	for _, c := range []struct {
		err     error
		missing bool
	}{
		{&docker.Error{Status: 404, Message: "pull access denied for nope, repository does not exist"}, true},
		{errors.New("docker: 500: manifest unknown: manifest unknown"), true},
		{errors.New("Get https://registry-1.docker.io/v2/: dial tcp: i/o timeout"), false},
	} {
		if got := docker.IsMissingImage(c.err); got != c.missing {
			t.Errorf("IsMissingImage(%v) = %v", c.err, got)
		}
	}
}

// One failed ping stops lease polls but does not make the machine unhealthy for the server:
// runtimeSickAfter failures in a row, or failures for runtimeSickFor, do. A passed ping clears
// both. A ping that times out is tried once more before it counts.
func TestRuntimeHealthNeedsLastingFailures(t *testing.T) {
	a := &Agent{logger: log.New(io.Discard, "", 0)}
	t0 := time.Now()
	const why = "Docker not responding: timeout"
	for i := 1; i < runtimeSickAfter; i++ {
		if got, sick, changed := a.noteRuntime(why, false, t0.Add(time.Duration(i)*time.Second)); got != why || sick != "" || changed {
			t.Fatalf("failure %d: %q %q %v", i, got, sick, changed)
		}
	}
	if _, sick, changed := a.noteRuntime(why+" (3)", false, t0.Add(3*time.Second)); sick != why+" (3)" || !changed {
		t.Fatalf("failure %d: %q %v", runtimeSickAfter, sick, changed)
	}
	if _, sick, changed := a.noteRuntime(why+" (4)", false, t0.Add(4*time.Second)); sick != why+" (4)" || changed {
		t.Fatalf("still failing: %q %v", sick, changed)
	}
	if got, sick, changed := a.noteRuntime("", false, t0.Add(5*time.Second)); got != "" || sick != "" || !changed {
		t.Fatalf("passed: %q %q %v", got, sick, changed)
	}
	// Two failures far apart in time are enough.
	a.noteRuntime(why, false, t0)
	if _, sick, changed := a.noteRuntime(why, false, t0.Add(runtimeSickFor)); sick != why || !changed {
		t.Fatalf("failures for %s: %q %v", runtimeSickFor, sick, changed)
	}

	// A ping that hangs once (a slow VM) is retried: the check passes.
	var pings atomic.Int32
	rt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_ping") && pings.Add(1) == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * runtimeCheckTimeout):
			}
			return
		}
		w.Write([]byte("OK"))
	}))
	defer rt.Close()
	dk, err := docker.New("tcp://" + strings.TrimPrefix(rt.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	b := &Agent{dk: dk, logger: log.New(io.Discard, "", 0), statsWake: make(chan struct{}, 1)}
	if why := b.checkRuntime(context.Background(), true); why != "" || pings.Load() != 2 {
		t.Fatalf("a ping that timed out once: %q after %d pings", why, pings.Load())
	}
}

// Where the runtime shares files through a VM, the check probes file sharing: at the first
// check, every shareProbeEvery, after a sleep and after a job failed on a bind mount's source. A
// failed probe makes the machine unhealthy at once and is probed again at every check; the first
// one that passes clears it. Where there is no probe (Linux), nothing changes.
func TestFileSharingProbe(t *testing.T) {
	rt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("OK")) }))
	defer rt.Close()
	dk, err := docker.New("tcp://" + strings.TrimPrefix(rt.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	var probes int
	var probeErr error
	a := &Agent{cfg: &Config{WorkDir: "/Users/bob/.pitlane/agent"}, dk: dk, logger: log.New(io.Discard, "", 0),
		statsWake: make(chan struct{}, 1), clock: func() time.Time { return now }}
	if why := a.checkRuntime(context.Background(), true); why != "" {
		t.Fatalf("no probe: %q", why)
	}
	a.shareProbe = func(context.Context) error { probes++; return probeErr }
	check := func(after time.Duration) string {
		t.Helper()
		now = now.Add(after)
		return a.checkRuntime(context.Background(), true)
	}

	if why := check(time.Second); why != "" || probes != 1 {
		t.Fatalf("first check: %q after %d probes", why, probes)
	}
	probeErr = sharingLostError{errors.New("a container read \"\" from a file holding \"x\" (exit 1)")}
	for elapsed := 15 * time.Second; elapsed < shareProbeEvery; elapsed += 15 * time.Second {
		if why := check(15 * time.Second); why != "" || probes != 1 {
			t.Fatalf("at %s: %q after %d probes", elapsed, why, probes)
		}
	}
	why := check(15 * time.Second)
	if probes != 2 || !strings.HasPrefix(why, "Docker cannot see files in /Users/bob/.pitlane/agent (file sharing; restart Docker Desktop): a container read") {
		t.Fatalf("after %s: %q after %d probes", shareProbeEvery, why, probes)
	}
	if sick := a.runtimeSickness(); sick != why {
		t.Fatalf("one failed probe is unhealthy at once: host reports say %q", sick)
	}
	if why := check(healthRetryDefault); why == "" || probes != 3 {
		t.Fatalf("failing: probed again at the next check: %q after %d probes", why, probes)
	}
	probeErr = nil
	if why := check(healthRetryDefault); why != "" || probes != 4 || a.runtimeSickness() != "" {
		t.Fatalf("passed: %q after %d probes, host reports say %q", why, probes, a.runtimeSickness())
	}
	if check(15 * time.Second); probes != 4 {
		t.Fatalf("not due: %d probes", probes)
	}

	// The machine slept: the next check, long after the previous one, probes.
	if check(wakeGap + time.Second); probes != 5 {
		t.Fatalf("after a sleep: %d probes", probes)
	}
	// A job failed on a bind mount's source under the work dir (the incident's error): the next
	// check probes. Another job's mount error, outside the work dir, is no sign.
	const msg = `create job container: docker: 400: invalid mount config for type "bind": bind source path does not exist: /host_mnt/Users/bob/.pitlane/agent/jobs/j1/in`
	if !sharingLost(msg, a.cfg.WorkDir) || sharingLost(strings.ReplaceAll(msg, "/Users/bob/.pitlane/agent", "/srv/data"), a.cfg.WorkDir) ||
		sharingLost("create job container: no space left on device /Users/bob/.pitlane/agent", a.cfg.WorkDir) {
		t.Fatal("sharingLost")
	}
	j := &job{log: &logBuffer{}}
	j.phase.Store(api.PhaseSetup)
	rep := j.fail(context.Background(), badRequest(fmt.Errorf("create job container: %w",
		&docker.Error{Status: 400, Message: strings.TrimPrefix(msg, "create job container: docker: 400: ")})))
	if !rep.Infra {
		t.Fatalf("a bind mount's missing source is the machine's: %+v", rep)
	}
	a.noteInfra(rep)
	if check(time.Second); probes != 6 {
		t.Fatalf("after a job's bind mount error: %d probes", probes)
	}

	// A probe that fails for another reason (a slow daemon, the probe timed out) keeps jobs off
	// like a failed ping, but only lasting failures make the machine unhealthy.
	probeErr = context.DeadlineExceeded
	a.shareAgain.Store(true)
	if why := check(time.Second); why == "" || probes != 7 || a.runtimeSickness() != "" {
		t.Fatalf("slow probe: %q after %d probes, host reports say %q", why, probes, a.runtimeSickness())
	}
	probeErr = nil
	if why := check(healthRetryDefault); why != "" || probes != 8 {
		t.Fatalf("slow probe passed: %q after %d probes", why, probes)
	}

	// A check that comes while a probe runs (the host report's, during the poll loop's) does not
	// wait for it: it takes the last outcome.
	a.shareMu.Lock()
	a.shareAgain.Store(true)
	if why := check(time.Second); why != "" || probes != 8 {
		t.Fatalf("during a probe: %q after %d probes", why, probes)
	}
	a.shareMu.Unlock()
}

// An agent that starts (or restarts after an upgrade) while its runtime is down reports it
// unhealthy from its first report: there is no slow ping to ride out. The upgrade's own report
// says so too, so the server never takes the machine for healthy in between.
func TestStartWithRuntimeDownReportsAtOnce(t *testing.T) {
	var mu sync.Mutex
	var got []api.HostStats
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var h api.HostStats
		json.NewDecoder(r.Body).Decode(&h)
		mu.Lock()
		got = append(got, h)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	bd := &brokenDocker{arch: "amd64"}
	bd.down.Store(true)
	rt := httptest.NewServer(bd)
	defer rt.Close()
	dk, err := docker.New("tcp://" + strings.TrimPrefix(rt.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{cfg: &Config{WorkDir: t.TempDir()}, dk: dk, mc: newMachineClient(srv.URL, "tok", ""),
		logger: log.New(io.Discard, "", 0), healthEvery: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.awaitRuntime(ctx) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no report while waiting for the runtime")
		}
	}
	cancel()
	<-done
	mu.Lock()
	first := got[0]
	mu.Unlock()
	if !strings.Contains(first.RuntimeError, desktopDown) {
		t.Fatalf("first report: runtime error %q", first.RuntimeError)
	}
	a.reportUpgrade(context.Background())
	mu.Lock()
	last := got[len(got)-1]
	mu.Unlock()
	if !strings.Contains(last.RuntimeError, desktopDown) {
		t.Fatalf("the upgrade's report: runtime error %q", last.RuntimeError)
	}
}

// An upgrade that starts while Run waits for the runtime builds its base loader while Run
// learns the runtime's architecture (go test -race).
func TestBaseLoaderWhileRuntimeArrives(t *testing.T) {
	a := &Agent{cfg: &Config{WorkDir: t.TempDir()}, mc: newMachineClient("http://127.0.0.1:1", "tok", ""), logger: log.New(io.Discard, "", 0)}
	done := make(chan struct{})
	go func() { defer close(done); a.setRuntime(docker.Info{Architecture: "aarch64"}) }()
	a.baseLoader(a.logf)
	<-done
	if bl := a.baseLoader(a.logf); bl.Arch != "arm64" {
		t.Fatalf("arch %q", bl.Arch)
	}
}

func TestStaleBases(t *testing.T) {
	refs := []string{
		"pitlane-base:v0.9.8",           // newer: another agent mid-upgrade
		"pitlane-base:v0.9.7",           // this release
		"pitlane-base:latest",           // FROM pitlane-base
		"pitlane-base:v0.9.7+abc1234",   // a development build's
		"pitlane-base:v0.9.6",           // older
		"localhost/pitlane-base:v0.8.0", // older, as Podman spells it
		"pitlane-base:v0.9.7-rc.1",      // a pre-release of this one: older
		"pitlane-base:dev",              // not a release
	}
	got := staleBases(refs, "pitlane-base:v0.9.7", "v0.9.7")
	want := []string{"pitlane-base:v0.9.6", "localhost/pitlane-base:v0.8.0", "pitlane-base:v0.9.7-rc.1"}
	if !slices.Equal(got, want) {
		t.Errorf("staleBases = %v, want %v", got, want)
	}
	// A development build of v0.9.7 counts as v0.9.7; "dev" removes none.
	if got := staleBases(refs, "pitlane-base:v0.9.7+abc1234", "v0.9.7+abc1234"); !slices.Equal(got, want) {
		t.Errorf("dev build of v0.9.7: %v, want %v", got, want)
	}
	if got := staleBases(refs, "pitlane-base:dev", "dev"); len(got) != 0 {
		t.Errorf("dev: %v, want none", got)
	}
	// The configured helper image stays even when it is an older release.
	if got := staleBases([]string{"pitlane-base:v0.9.6"}, "pitlane-base:v0.9.6", "v0.9.7"); len(got) != 0 {
		t.Errorf("helper_image pinned to v0.9.6: %v, want none", got)
	}
}
