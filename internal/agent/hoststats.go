package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/diskspace"
	"github.com/sunamity/pitlane/internal/docker"
)

// The host's own numbers, all of its work and not only Pitlane's (machine.stats): on Linux from
// /proc, on macOS from its stock tools (no cgo). A number that cannot be read is left out.

// hostSampler takes samples of the host. Its fields are seams for tests: the OS, the proc root,
// how a macOS tool runs and how a volume is measured.
type hostSampler struct {
	goos string
	proc string // Linux: where /proc is
	run  func(ctx context.Context, name string, args ...string) ([]byte, error)
	disk func(dir string) (total, free int64, err error)
	prev *cpuTimes // Linux: the previous /proc/stat reading, for CPU use between samples

	cpus     int         // macOS: hw.ncpu and hw.memsize, read once
	memTotal int64       // ...
	info     docker.Info // the container runtime, read at most every infoEvery (its /info is not cheap)
	infoAt   time.Time
}

// infoEvery is how often the runtime's size and data root are read again.
const infoEvery = 5 * time.Minute

func newHostSampler() *hostSampler {
	return &hostSampler{goos: runtime.GOOS, proc: "/proc", run: runTool, disk: diskspace.Of}
}

// runTool runs a system tool by absolute path (launchd's PATH may lack it) with C-locale output.
func runTool(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.Output()
}

// sample reads the host's CPU, load and memory.
func (h *hostSampler) sample(ctx context.Context) api.HostStats {
	var s api.HostStats
	switch h.goos {
	case "linux":
		h.linux(&s)
	case "darwin":
		h.darwin(ctx, &s)
	}
	return s
}

// withDisk adds the size of the first of dirs whose volume can be measured.
func (h *hostSampler) withDisk(s *api.HostStats, dirs ...string) {
	for _, d := range dirs {
		if total, free, err := h.disk(d); d != "" && err == nil && total > 0 {
			s.DiskTotal, s.DiskFree = total, &free
			return
		}
	}
}

// ---- Linux ----

func (h *hostSampler) linux(s *api.HostStats) {
	if b, err := os.ReadFile(filepath.Join(h.proc, "stat")); err == nil {
		if t, n, ok := parseProcStat(b); ok {
			s.CPUs = n
			if h.prev != nil {
				if p, ok := t.percentSince(*h.prev); ok {
					s.CPUPercent = &p
				}
			}
			h.prev = &t
		}
	}
	if b, err := os.ReadFile(filepath.Join(h.proc, "loadavg")); err == nil {
		s.Load1, s.Load5, s.Load15 = parseLoads(string(b))
	}
	if b, err := os.ReadFile(filepath.Join(h.proc, "meminfo")); err == nil {
		s.MemTotal, s.MemUsed = parseMeminfo(b)
	}
}

// cpuTimes is the first line of /proc/stat: time spent by all CPUs, and idle (iowait included).
type cpuTimes struct{ total, idle uint64 }

// percentSince is the CPU use between two readings, 0-100.
func (t cpuTimes) percentSince(prev cpuTimes) (float64, bool) {
	if t.total <= prev.total || t.idle < prev.idle {
		return 0, false
	}
	dt, di := t.total-prev.total, t.idle-prev.idle
	return 100 * float64(dt-min(di, dt)) / float64(dt), true
}

// parseProcStat reads the aggregate CPU times of /proc/stat and counts the per-CPU lines (the
// online logical CPUs). Guest time is already in user and nice, so it is not added again.
func parseProcStat(b []byte) (cpuTimes, int, bool) {
	var t cpuTimes
	found, n := false, 0
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		if f[0] != "cpu" {
			n++
			continue
		}
		if len(f) < 5 {
			return t, 0, false
		}
		for i, v := range f[1:min(len(f), 9)] { // user nice system idle iowait irq softirq steal
			x, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return t, 0, false
			}
			t.total += x
			if i == 3 || i == 4 {
				t.idle += x
			}
		}
		found = true
	}
	return t, n, found
}

// parseLoads reads three load averages: /proc/loadavg ("6.12 7.80 8.95 3/1234 56789") or
// macOS's vm.loadavg ("{ 6.12 7.80 8.95 }").
func parseLoads(s string) (l1, l5, l15 *float64) {
	f := strings.Fields(strings.Trim(strings.TrimSpace(s), "{}"))
	if len(f) < 3 {
		return nil, nil, nil
	}
	var v [3]float64
	for i := range v {
		var err error
		if v[i], err = strconv.ParseFloat(f[i], 64); err != nil || v[i] < 0 {
			return nil, nil, nil
		}
	}
	return &v[0], &v[1], &v[2]
}

// parseMeminfo reads MemTotal and MemAvailable (kB) from /proc/meminfo: used is total less
// available, so the page cache the kernel can reclaim counts as free. Without MemAvailable
// (kernels before 3.14) used is unknown.
func parseMeminfo(b []byte) (total int64, used *int64) {
	var avail int64 = -1
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok || (k != "MemTotal" && k != "MemAvailable") {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil || n < 0 {
			continue
		}
		if len(f) > 1 && f[1] == "kB" {
			n <<= 10
		}
		if k == "MemTotal" {
			total = n
		} else {
			avail = n
		}
	}
	if total > 0 && avail >= 0 {
		u := max(total-avail, 0)
		used = &u
	}
	return total, used
}

// ---- macOS ----

func (h *hostSampler) darwin(ctx context.Context, s *api.HostStats) {
	sysctl := func(key string) string {
		b, err := h.run(ctx, "/usr/sbin/sysctl", "-n", key)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	if h.cpus == 0 {
		h.cpus, _ = strconv.Atoi(sysctl("hw.ncpu"))
	}
	if h.memTotal == 0 {
		h.memTotal, _ = strconv.ParseInt(sysctl("hw.memsize"), 10, 64)
	}
	s.CPUs, s.MemTotal = max(h.cpus, 0), max(h.memTotal, 0)
	s.Load1, s.Load5, s.Load15 = parseLoads(sysctl("vm.loadavg"))
	if b, err := h.run(ctx, "/usr/bin/vm_stat"); err == nil && s.MemTotal > 0 {
		if used, ok := parseVMStat(b); ok {
			s.MemUsed = &used
		}
	}
	// Two samples a second apart: the first is the average since boot.
	if b, err := h.run(ctx, "/usr/bin/top", "-l", "2", "-n", "0", "-s", "1"); err == nil {
		if p, ok := parseTopCPU(b); ok {
			s.CPUPercent = &p
		}
	}
}

// parseVMStat reads vm_stat's output into the memory in use as Activity Monitor counts it: app
// memory (anonymous pages less purgeable ones), wired memory and what the compressor occupies.
// Without the anonymous count (older macOS), active pages stand in for app memory.
func parseVMStat(b []byte) (int64, bool) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	var page int64
	pages := map[string]int64{}
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, "page size of "); i >= 0 {
			f := strings.Fields(line[i+len("page size of "):])
			if len(f) > 0 {
				page, _ = strconv.ParseInt(f[0], 10, 64)
			}
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(v), "."), 10, 64)
		if err == nil && n >= 0 {
			pages[strings.Trim(strings.TrimSpace(k), `"`)] = n
		}
	}
	wired, okW := pages["Pages wired down"]
	compressed, okC := pages["Pages occupied by compressor"]
	if page <= 0 || !okW || !okC {
		return 0, false
	}
	app, ok := pages["Anonymous pages"]
	if ok {
		app = max(app-pages["Pages purgeable"], 0)
	} else if app, ok = pages["Pages active"]; !ok {
		return 0, false
	}
	return (app + wired + compressed) * page, true
}

// parseTopCPU reads the last "CPU usage: 12.5% user, 8.1% sys, 79.4% idle" line of top's
// output: the whole machine's CPU use is what is not idle.
func parseTopCPU(b []byte) (float64, bool) {
	var last string
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if l := sc.Text(); strings.HasPrefix(l, "CPU usage:") {
			last = l
		}
	}
	for _, part := range strings.Split(strings.TrimPrefix(last, "CPU usage:"), ",") {
		v, ok := strings.CutSuffix(strings.TrimSpace(part), "% idle")
		if !ok {
			continue
		}
		idle, err := strconv.ParseFloat(v, 64)
		if err != nil || idle < 0 || idle > 100 {
			return 0, false
		}
		return 100 - idle, true
	}
	return 0, false
}

// ---- the container runtime ----

// withRuntime adds the container runtime's size when it is not this host: always on macOS (a
// VM), elsewhere when its memory differs from the host's by more than 2% (a VM or a remote
// engine). It reports whether the runtime is this host.
func withRuntime(s *api.HostStats, goos string, info docker.Info) (local bool) {
	if info.MemTotal <= 0 {
		return goos == "linux"
	}
	if goos == "linux" && s.MemTotal > 0 {
		diff := float64(info.MemTotal - s.MemTotal)
		if diff < 0 {
			diff = -diff
		}
		if diff <= 0.02*float64(s.MemTotal) {
			return true
		}
	}
	s.RuntimeCPUs, s.RuntimeMemTotal = info.NCPU, info.MemTotal
	return false
}

// hostStats is one sample with the runtime's size, its disk the runtime's data root when the
// runtime is a local engine on this host, else the work_dir's volume.
func (a *Agent) hostStats(ctx context.Context, hs *hostSampler) api.HostStats {
	s := hs.sample(ctx)
	if time.Since(hs.infoAt) >= infoEvery {
		if info, err := a.dk.Info(ctx); err == nil {
			hs.info, hs.infoAt = info, time.Now()
		}
	}
	if !hs.infoAt.IsZero() && withRuntime(&s, hs.goos, hs.info) && strings.HasPrefix(a.dk.Host(), "unix://") {
		hs.withDisk(&s, hs.info.DockerRootDir, a.cfg.WorkDir)
	} else {
		hs.withDisk(&s, a.cfg.WorkDir)
	}
	return s
}

// statsRetryOld is how long the agent waits before trying machine.stats again on a server that
// does not know it (an older version).
const statsRetryOld = 10 * time.Minute

// reportHost sends the host's numbers every api.HostStatsInterval until ctx ends, whether or
// not the agent polls for jobs (a full machine does not).
func (a *Agent) reportHost(ctx context.Context, every time.Duration) {
	hs := newHostSampler()
	var lastErr string
	for {
		wait := every
		h := a.hostStats(ctx, hs)
		h.AgentVersion, h.Upgrade, h.Availability = Version, a.upgradeStatus(), a.availabilityStatus()
		reply, err := a.mc.Stats(ctx, h)
		var ae *api.Error
		switch {
		case ctx.Err() != nil:
			return
		case errors.As(err, &ae) && (ae.Status == 404 || ae.Status == 405):
			if lastErr == "" {
				a.logf("host stats: the server does not take them (an older version); trying again every %s", statsRetryOld)
			}
			lastErr, wait = "old server", statsRetryOld
		case err != nil:
			if err.Error() != lastErr {
				a.logf("host stats: %v", err)
			}
			lastErr = err.Error()
		default:
			lastErr = ""
			a.learnBudget(reply.Budget)
			a.learnUpgrade(ctx, reply.Upgrade)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-a.statsWake:
		}
	}
}
