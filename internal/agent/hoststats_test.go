package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

const testGiB = 1 << 30

func near(a, b float64) bool { return math.Abs(a-b) < 0.01 }

// Linux: /proc read from a fixture root; CPU use is the change between two readings.
func TestHostSampleLinux(t *testing.T) {
	h := &hostSampler{goos: "linux", proc: "testdata/host/proc1"}
	s := h.sample(context.Background())
	if s.CPUPercent != nil {
		t.Fatalf("first sample has a CPU use: %v", *s.CPUPercent)
	}
	if s.CPUs != 4 || *s.Load1 != 6.12 || *s.Load5 != 7.80 || *s.Load15 != 8.95 {
		t.Fatalf("cpus %d loads %v %v %v", s.CPUs, *s.Load1, *s.Load5, *s.Load15)
	}
	if s.MemTotal != 59768832<<10 || *s.MemUsed != (59768832-45000000)<<10 {
		t.Fatalf("memory %d used %d", s.MemTotal, *s.MemUsed)
	}
	h.proc = "testdata/host/proc2"
	s = h.sample(context.Background())
	// 1300 jiffies passed, 400 of them idle or waiting for I/O.
	if s.CPUPercent == nil || !near(*s.CPUPercent, 900.0/1300*100) {
		t.Fatalf("cpu %v", s.CPUPercent)
	}

	// What cannot be read is left out.
	h = &hostSampler{goos: "linux", proc: t.TempDir()}
	if s := h.sample(context.Background()); s.CPUs != 0 || s.MemTotal != 0 || s.MemUsed != nil || s.Load1 != nil {
		t.Fatalf("empty proc: %+v", s)
	}
}

func TestParseProcFiles(t *testing.T) {
	if _, _, ok := parseProcStat([]byte("cpu  1 2 x 4\n")); ok {
		t.Fatal("bad /proc/stat accepted")
	}
	// No MemAvailable (very old kernels): used is unknown, not guessed from MemFree.
	if total, used := parseMeminfo([]byte("MemTotal: 1024 kB\nMemFree: 512 kB\n")); total != 1<<20 || used != nil {
		t.Fatalf("total %d used %v", total, used)
	}
	for _, bad := range []string{"", "1.0 2.0", "a b c", "-1 0 0"} {
		if l, _, _ := parseLoads(bad); l != nil {
			t.Fatalf("loads from %q", bad)
		}
	}
	// A counter that went back (a CPU taken offline) gives no CPU use.
	if _, ok := (cpuTimes{total: 10, idle: 5}).percentSince(cpuTimes{total: 20, idle: 5}); ok {
		t.Fatal("percent from a counter that went back")
	}
}

// macOS: sysctl, vm_stat and top, from fixture output.
func TestHostSampleDarwin(t *testing.T) {
	read := func(name string) []byte {
		b, err := os.ReadFile("testdata/host/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	out := map[string][]byte{
		"/usr/sbin/sysctl -n hw.ncpu":    []byte("10\n"),
		"/usr/sbin/sysctl -n hw.memsize": []byte("34359738368\n"),
		"/usr/sbin/sysctl -n vm.loadavg": []byte("{ 2.10 2.30 2.40 }\n"),
		"/usr/bin/vm_stat":               read("vm_stat.txt"),
		"/usr/bin/top -l 2 -n 0 -s 1":    read("top.txt"),
	}
	h := &hostSampler{goos: "darwin", run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		if b, ok := out[strings.Join(append([]string{name}, args...), " ")]; ok {
			return b, nil
		}
		return nil, errors.New("not found")
	}}
	s := h.sample(context.Background())
	if s.CPUs != 10 || s.MemTotal != 32*testGiB || *s.Load1 != 2.10 || *s.Load15 != 2.40 {
		t.Fatalf("cpus %d memory %d loads %v %v", s.CPUs, s.MemTotal, *s.Load1, *s.Load15)
	}
	// App memory (anonymous less purgeable) + wired + compressed, in 16 KiB pages.
	if want := int64(540903-21877+164530+298112) * 16384; s.MemUsed == nil || *s.MemUsed != want {
		t.Fatalf("used %v, want %d", s.MemUsed, want)
	}
	if s.CPUPercent == nil || !near(*s.CPUPercent, 30.85) {
		t.Fatalf("cpu %v (want the second sample: 100 - 69.15)", s.CPUPercent)
	}

	// The CPU count and memory size are read once.
	h.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("no") }
	if s := h.sample(context.Background()); s.CPUs != 10 || s.MemTotal != 32*testGiB || s.MemUsed != nil {
		t.Fatalf("cached: %+v", s)
	}
	// Tools missing or failing: nothing is guessed.
	h = &hostSampler{goos: "darwin", run: h.run}
	if s := h.sample(context.Background()); s.CPUs != 0 || s.MemTotal != 0 || s.MemUsed != nil || s.CPUPercent != nil || s.Load1 != nil {
		t.Fatalf("without tools: %+v", s)
	}
}

func TestParseDarwinOutput(t *testing.T) {
	// Older macOS without the anonymous count: active pages stand in for app memory.
	old := "Mach Virtual Memory Statistics: (page size of 4096 bytes)\nPages active: 100.\nPages wired down: 20.\nPages occupied by compressor: 3.\n"
	if used, ok := parseVMStat([]byte(old)); !ok || used != 123*4096 {
		t.Fatalf("old vm_stat: %d %v", used, ok)
	}
	if _, ok := parseVMStat([]byte("Pages active: 100.\n")); ok {
		t.Fatal("vm_stat without a page size accepted")
	}
	if _, ok := parseTopCPU([]byte("Processes: 1 total\n")); ok {
		t.Fatal("top without a CPU line accepted")
	}
	if p, ok := parseTopCPU([]byte("CPU usage: 50.0% user, 25.0% sys, 25.0% idle\n")); !ok || p != 75 {
		t.Fatalf("top: %v %v", p, ok)
	}
}

func TestWithRuntime(t *testing.T) {
	vm := docker.Info{NCPU: 6, MemTotal: 8 * testGiB}
	s := api.HostStats{MemTotal: 32 * testGiB}
	if withRuntime(&s, "darwin", vm) || s.RuntimeCPUs != 6 || s.RuntimeMemTotal != 8*testGiB {
		t.Fatalf("macOS: %+v", s)
	}
	if _, ok := s.MemAvailable(); ok {
		t.Fatal("a VM's free memory is not the host's")
	}
	s = api.HostStats{MemTotal: 32 * testGiB}
	if !withRuntime(&s, "linux", docker.Info{NCPU: 10, MemTotal: 32 * testGiB}) || s.RuntimeMemTotal != 0 {
		t.Fatalf("local engine: %+v", s)
	}
	if withRuntime(&s, "linux", vm) || s.RuntimeMemTotal != 8*testGiB {
		t.Fatalf("Linux with a VM: %+v", s)
	}
}

func TestWithDisk(t *testing.T) {
	h := &hostSampler{disk: func(dir string) (int64, int64, error) {
		if dir == "/var/lib/docker" {
			return 0, 0, os.ErrPermission
		}
		return 100 * testGiB, 40 * testGiB, nil
	}}
	var s api.HostStats
	h.withDisk(&s, "", "/var/lib/docker", "/work")
	if s.DiskTotal != 100*testGiB || *s.DiskFree != 40*testGiB {
		t.Fatalf("disk: %+v", s)
	}
}

// The agent reports its host periodically; a server that does not know machine.stats (an older
// version) is told once and asked again much later.
func TestReportHost(t *testing.T) {
	var mu sync.Mutex
	var got []api.HostStats
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/machine/stats" || r.Header.Get("Authorization") != "Bearer tok" {
			http.NotFound(w, r)
			return
		}
		var h api.HostStats
		json.NewDecoder(r.Body).Decode(&h)
		mu.Lock()
		got = append(got, h)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	dk, err := docker.New("unix://" + t.TempDir() + "/none.sock") // no engine: no runtime size
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{cfg: &Config{WorkDir: t.TempDir()}, dk: dk, mc: newMachineClient(srv.URL, "tok"), logger: log.New(io.Discard, "", 0)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.reportHost(ctx, 20*time.Millisecond) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no two samples")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	mu.Lock()
	second := got[1]
	mu.Unlock()
	if second.DiskTotal <= 0 || second.DiskFree == nil {
		t.Fatalf("no work_dir disk: %+v", second)
	}
	if runtime.GOOS == "linux" && (second.MemTotal <= 0 || second.MemUsed == nil || second.CPUPercent == nil || second.CPUs <= 0) {
		t.Fatalf("linux host: %+v", second)
	}

	// An older server: one log line, then a long wait.
	var logged strings.Builder
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	a.mc, a.logger = newMachineClient(old.URL, "tok"), log.New(&logged, "", 0)
	ctx, cancel = context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() { defer close(done); a.reportHost(ctx, 10*time.Millisecond) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	if n := strings.Count(logged.String(), "older version"); n != 1 {
		t.Fatalf("logged %q", logged.String())
	}
}

// syncBuf is a log sink the test reads while the agent writes.
type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A budget set on the server (the machine.stats answer) raises what the agent asks work for,
// wakes a poll loop that was waiting for room, and goes when the server stops sending it; lease
// polls keep reporting the machine's own budget throughout.
func TestServerBudget(t *testing.T) {
	var mu sync.Mutex
	var srvBudget *api.Budget
	var leases []api.LeaseRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/machine/stats":
			mu.Lock()
			b := srvBudget
			mu.Unlock()
			if b == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			json.NewEncoder(w).Encode(api.StatsReply{Budget: b})
		case "/v1/machine/lease":
			var req api.LeaseRequest
			json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			leases = append(leases, req)
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dk, err := docker.New("unix://" + t.TempDir() + "/none.sock")
	if err != nil {
		t.Fatal(err)
	}
	own := api.Budget{CPUs: 1, Memory: "2GiB"}
	var logged syncBuf
	a := &Agent{cfg: &Config{WorkDir: t.TempDir(), Budget: own}, dk: dk, mc: newMachineClient(srv.URL, "tok"), budgetMem: 2 << 30,
		logger: log.New(&logged, "", 0), wake: make(chan struct{}, 1),
		running: map[string]*runningJob{"j1": {lease: &api.Lease{JobID: "j1", SchedCost: &api.Resources{CPUs: 1, Memory: 1 << 30}}}}}
	if a.hasCapacity() {
		t.Fatal("one 1-CPU job fills the machine's own 1 CPU")
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}
	nLeases := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(leases)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); a.poll(ctx, func(*api.Lease) {}) }() // full: waits for a wake
	mu.Lock()
	srvBudget = &api.Budget{CPUs: 4, Memory: "8GiB"}
	mu.Unlock()
	go func() { defer wg.Done(); a.reportHost(ctx, 10*time.Millisecond) }()
	waitFor("the raised budget does not wake the poll loop", func() bool { return nLeases() > 0 })
	if !a.hasCapacity() {
		t.Fatal("room under the budget set on the server")
	}
	mu.Lock()
	if leases[0].Budget.Apply(api.Budget{Jobs: 1}) != own || !leases[0].ServerBudget {
		t.Errorf("lease polls report the machine's own budget and that the agent applies the server's: %+v", leases[0])
	}
	srvBudget = nil // reset on the server
	mu.Unlock()
	waitFor("a reset does not bring back the machine's own budget", func() bool { return !a.hasCapacity() })
	cancel()
	wg.Wait()
	log := logged.String()
	if strings.Count(log, "budget set on the server: 4 cpus / 8GiB (own: 1 cpus / 2GiB)") != 1 || !strings.Contains(log, "own again") {
		t.Fatalf("log: %s", log)
	}
	if a.cfg.Budget != own {
		t.Fatalf("the config's budget changed: %+v", a.cfg.Budget)
	}
}

func TestAgentJobSlots(t *testing.T) {
	a := &Agent{cfg: &Config{Budget: api.Budget{CPUs: 4, Memory: "8GiB", Jobs: 1}}, budgetMem: 8 << 30,
		logger: log.New(io.Discard, "", 0), wake: make(chan struct{}, 1),
		running: map[string]*runningJob{"j1": {lease: &api.Lease{SchedCost: &api.Resources{CPUs: 1, Memory: 1 << 30}}}}}
	if a.hasCapacity() {
		t.Fatal("the config allows only one job")
	}
	a.learnBudget(&api.Budget{Jobs: 2})
	if !a.hasCapacity() || len(a.wake) == 0 {
		t.Fatal("raising just the job limit must wake the poller")
	}
	a.learnBudget(&api.Budget{CPUs: 8, Memory: "16GiB"})
	if a.hasCapacity() {
		t.Fatal("a CPU/memory override must preserve the configured limit")
	}
	a.learnBudget(nil)
	if a.hasCapacity() {
		t.Fatal("reset must respect the configured limit")
	}
}
