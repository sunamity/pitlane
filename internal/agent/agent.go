// Package agent is the machine agent (`pitlane agent`): it long-polls the server for jobs that fit
// this machine's free budget and runs each in a fresh container through the local Docker Engine API.
package agent

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/availability"
	"github.com/sunamity/pitlane/internal/docker"
)

// Version is reported to the server in every lease request (set with -ldflags at build time).
var Version = "dev"

// Labels on every container, network and volume the agent creates.
const (
	LabelAgent     = docker.LabelAgent
	LabelInstall   = docker.LabelInstall
	LabelJob       = api.LabelJob
	LabelProject   = "dev.pitlane.project"
	LabelMirror    = api.LabelMirror
	LabelCache     = "dev.pitlane.cache"      // a shared cache volume (kept, pruned when unused)
	LabelCacheName = "dev.pitlane.cache.name" // a cache volume's name in the project's spec
)

const leaseWait = 30 * time.Second

// Main runs the agent until SIGINT/SIGTERM or ctx ends. The first signal (or ctx) stops polling and
// lets running jobs finish for --grace; a second signal, or the end of the grace period, stops them.
// Jobs stopped that way are not reported: their leases expire and the server requeues them.
func Main(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	cfgPath := fs.String("config", DefaultConfigPath(), "agent config file")
	grace := fs.Duration("grace", 2*time.Minute, "on shutdown, how long running jobs may finish before they are stopped")
	once := fs.Bool("once", false, "take one job at a time and exit once the server has the result of one (a VM that builds a prepared disk)")
	screensSlots := fs.Int("screens-slots", -1, "take screens.capture runs with this many warm slots per project (0: off; default: the config's screens_slots)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if *screensSlots >= 0 {
		cfg.ScreensSlots = *screensSlots
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("%s: %w", *cfgPath, err)
	}
	if cfg.InstallID == "" {
		// Persist it before anything is created, so the next start finds this run's leftovers.
		if cfg.InstallID, err = EnsureInstallID(*cfgPath); err != nil {
			return fmt.Errorf("%s: saving install_id: %w", *cfgPath, err)
		}
	}
	a, err := New(cfg)
	if err != nil {
		return err
	}
	a.Grace, a.Once = *grace, *once
	a.availFile = cfg.AvailabilityFile
	if a.availFile == "" {
		a.availFile = filepath.Join(filepath.Dir(*cfgPath), "availability.yaml")
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	a.stopRun = stop
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	go func() {
		n := 0
		for {
			select {
			case s := <-sigs:
				n++
				if n == 1 {
					a.logf("%s: no new jobs; waiting up to %s for running jobs (signal again to stop them now)", s, a.Grace)
					stop()
				} else {
					a.StopJobs()
				}
			case <-a.done:
				return
			}
		}
	}()
	if err := a.Run(runCtx); err != nil {
		return err
	}
	if exe := a.Reexec(); exe != "" && ctx.Err() == nil {
		// Upgraded: the new binary takes over this process (same pid, args and environment),
		// so the service manager sees no exit.
		a.logf("starting %s", exe)
		return syscall.Exec(exe, append([]string{exe}, os.Args[1:]...), os.Environ())
	}
	return nil
}

// Agent is one machine's job runner.
type Agent struct {
	Grace time.Duration // how long running jobs may finish after Run's ctx ends
	Once  bool          // one job at a time; Run returns once the server has the result of one

	cfg              *Config
	dk               *docker.Client
	mc               *machineClient
	labels           []string
	budgetMem        int64
	logger           *log.Logger
	extra            map[string]string // extra labels on everything created (tests)
	heartbeat        time.Duration     // overrides the lease's heartbeat_ms when > 0 (tests)
	statsEvery       time.Duration     // container stats interval (0: statsEvery; tests shorten it)
	hostEvery        time.Duration     // host report interval (0: api.HostStatsInterval; tests shorten it)
	healthEvery      time.Duration     // runtime check interval while it does not answer (0: healthRetryDefault; tests)
	releaseKey       string            // verifies the base image download (default build.ReleaseSigningKey; tests)
	noBuilderWaitFor time.Duration     // overrides noBuilderWaitDefault when > 0 (tests)
	vmBuildWarning   sync.Once         // the warning that builds in a VM are bounded by the VM only
	arch             string            // the container runtime's architecture (Go name), set by Run
	platform         string            // linux/<arch>: the platform of the images this machine runs
	runtimeCPUs      atomic.Int64      // the container runtime's CPUs (0: unknown), set by Run, kept current by hostStats

	mu        sync.Mutex
	running   map[string]*runningJob
	wake      chan struct{}
	statsWake chan struct{} // reports the host now (the owner's availability changed)
	projLock  map[string]*sync.Mutex
	imgLock   map[string]*sync.Mutex
	snapUse   map[string]int // snapshot copy volume -> running jobs that mount it
	killJobs  context.CancelCauseFunc
	done      chan struct{}

	lastPrune time.Time // last volume prune (guarded by mu)
	// The container runtime's health (guarded by mu; health.go): runtimeErr is why it did not
	// answer its last check ("" when it did), runtimeFails the checks in a row it failed since
	// runtimeSince, and runtimeSick what the host reports say (set once failures last).
	runtimeErr   string
	runtimeFails int
	runtimeSince time.Time
	runtimeSick  string
	lastCheck    time.Time // the last runtime check, wall clock (noteCheck)
	// File sharing (health.go): shareProbe checks that the runtime sees files under the work dir;
	// nil where bind mounts are local paths. shareMu is held while a probe runs, so two checks do
	// not probe at once; shareState guards the last probe's outcome: shareErr (why it failed),
	// shareDefinite (file sharing is broken) and shareAt (when it ran). shareAgain asks the next
	// check to probe. clock is the wall clock (nil: now; tests).
	shareProbe    func(context.Context) error
	shareMu       sync.Mutex
	shareState    sync.Mutex
	shareErr      string
	shareDefinite bool
	shareAt       time.Time
	shareAgain    atomic.Bool
	clock         func() time.Time
	// diskLow: the disk jobs fill has less free than min_free_disk, by the last sample the server
	// took (guarded by mu); the volume prune then runs more often. remeasure asks the next host
	// sample to measure the runtime's disk again (after such a prune).
	diskLow   bool
	remeasure atomic.Bool
	// srvBudget is the budget set on the server for this machine (machine.stats), which
	// hasCapacity counts by instead of the config's; zero when none (guarded by mu). Lease polls
	// still report the config's budget, the machine's own, for a reset to go back to.
	srvBudget api.Budget
	srvMem    int64
	volMu     sync.Mutex // serialises the volume state file

	helperChecked sync.Once // checkHelperImage ran

	// Rolling upgrades (upgrade.go), guarded by mu: the upgrade under way or the last one that
	// failed, versions that failed, and the binary to start once Run returns. exe is this
	// agent's binary (Run resolves it; tests set it); stopRun ends Run (Main sets it).
	upgrade *api.UpgradeStatus

	availFile string              // availability.yaml: the owner's pause and schedule
	availErr  string              // the last error reading it (logged once); watchAvailability's
	unavail   *availability.State // set while the owner keeps the machine from taking jobs
	availLast *availability.File  // availability.yaml as it last read
	upCancel  context.CancelFunc  // cancels the upgrade under way
	upDone    sync.WaitGroup      // the upgrade goroutine
	leasing   bool                // a lease poll is open (beginLease)
	failedUp  map[string]time.Time
	reexec    string
	exe       string
	stopRun   func()
}

// runningJob is one attempt this agent holds.
type runningJob struct {
	usage  *sampler // set while its command runs
	lease  *api.Lease
	cancel context.CancelCauseFunc
	done   chan struct{} // closed once the attempt is cleaned up
}

// New prepares an agent from a validated config (no network or Docker calls yet).
func New(cfg *Config) (*Agent, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.HelperImage == "" || cfg.WorkDir == "" || cfg.PidsLimit == 0 || cfg.VolumeRetention == "" {
		cfg.applyDefaults()
	}
	if cfg.InstallID == "" {
		// Main persists one first; an id that only lives in memory still keeps this run apart.
		cfg.InstallID = NewInstallID()
	}
	mem, _ := api.ParseSize(cfg.Budget.Memory)
	dk, err := docker.New(cfg.DockerHost)
	if err != nil {
		return nil, err
	}
	a := &Agent{
		Grace:     2 * time.Minute,
		cfg:       cfg,
		dk:        dk,
		mc:        newMachineClient(cfg.Server, cfg.Token, cfg.ServerPin),
		budgetMem: mem,
		logger:    log.New(os.Stderr, "pitlane agent: ", log.LstdFlags),
		running:   map[string]*runningJob{},
		wake:      make(chan struct{}, 1),
		statsWake: make(chan struct{}, 1),
		projLock:  map[string]*sync.Mutex{},
		imgLock:   map[string]*sync.Mutex{},
		done:      make(chan struct{}),
	}
	if runtime.GOOS != "linux" {
		// Docker Desktop shares host paths with its VM (macOS, Windows); on Linux they are local.
		a.shareProbe = a.probeFileSharing
	}
	return a, nil
}

func (a *Agent) logf(format string, args ...any) { a.logger.Printf(format, args...) }

// baseLoader loads or builds the base (helper) image, logging to logf.
func (a *Agent) baseLoader(logf func(string, ...any)) BaseLoader {
	a.mu.Lock()
	arch := a.arch // set by Run once the runtime answers; an upgrade may come before
	a.mu.Unlock()
	return BaseLoader{Docker: a.dk, Server: a.cfg.Server, Arch: arch, ReleaseKey: a.releaseKey, TmpDir: a.cfg.WorkDir,
		HTTP: a.mc.hc, Labels: a.baseLabels(), Logf: logf}
}

// setRuntime records the runtime's architecture, and the platform and labels it gives. An
// upgrade started while Run waited for the runtime reads arch meanwhile (baseLoader).
func (a *Agent) setRuntime(info docker.Info) {
	a.mu.Lock()
	a.arch = docker.GoArch(info.Architecture)
	a.mu.Unlock()
	a.platform = "linux/" + a.arch
	a.labels = machineLabels(a.cfg.Labels, a.arch)
	a.runtimeCPUs.Store(int64(info.NCPU))
}

// cpuLimit is a container's CPU limit on this machine, in billionths of a CPU: its declared
// CPUs, but never more than the runtime has. A job scheduled at its learned cost may land on a machine smaller than its
// declared cost, and the runtime refuses a larger limit.
func (a *Agent) cpuLimit(declared int64) int64 {
	cpus := a.runtimeCPUs.Load()
	if cpus <= 0 {
		return declared
	}
	return min(declared, cpus*1e9)
}

// StopJobs stops every running job now (without reporting them).
func (a *Agent) StopJobs() {
	a.mu.Lock()
	k := a.killJobs
	a.mu.Unlock()
	if k != nil {
		k(errShutdown)
	}
}

// Run checks Docker, removes leftovers, then polls for and runs jobs until ctx ends. It returns
// after running jobs finished (or were stopped after Grace).
func (a *Agent) Run(ctx context.Context) error {
	defer close(a.done)
	if a.exe == "" {
		a.exe = executable() // an upgrade may come while it waits for the runtime
	}
	info, err := a.awaitRuntime(ctx)
	if err != nil {
		return nil // stopped before the runtime answered
	}
	a.setRuntime(info)
	if err := os.MkdirAll(filepath.Join(a.cfg.WorkDir, "jobs"), 0o700); err != nil {
		return err
	}
	a.sweep(ctx)
	a.pruneVolumes(ctx, time.Now()) // no job runs yet
	if ok, _ := a.dk.ImageExists(ctx, a.cfg.HelperImage); ok {
		a.checkHelperImage(ctx) // otherwise after the first job pulls it
	}
	if a.cfg.AllowUnboundedBuilds && a.cfg.CgroupParent == "" && runtime.GOOS == "linux" {
		a.logf("WARNING: allow_unbounded_builds is set: image builds on this machine run without a pids limit, " +
			"capability drop or no-new-privileges, and nothing caps them as a whole; set cgroup_parent to a slice with TasksMax= and MemoryMax= instead")
	}
	a.logf("%s ready: budget %g cpus / %s, job limit %s, labels %v, runtime %s (%s %s)", a.cfg.Name,
		a.cfg.Budget.CPUs, a.cfg.Budget.Memory, jobLimitText(a.cfg.Budget.Jobs), a.labels, a.dk.Host(), info.OSType, info.Architecture)
	a.checkAvailability() // before the first host report and lease poll
	go a.reportHost(ctx, cmp.Or(a.hostEvery, api.HostStatsInterval))
	go a.watchAvailability(ctx)
	if a.cfg.ScreensSlots > 0 {
		stopScreens, err := a.startScreens(ctx)
		if err != nil {
			a.logf("screens: not taking screens runs: %v", err)
		} else {
			defer stopScreens()
		}
	}
	return a.serve(ctx, a.runJob)
}

// serve polls for leases and runs each attempt with run (runJob), which says whether the server
// took its result. It stops polling when ctx ends, when the server rejects the machine token, or,
// with Once, when the server has taken a result; then it waits for the jobs still running, up to
// Grace.
func (a *Agent) serve(ctx context.Context, run func(context.Context, *api.Lease) bool) error {
	// Jobs outlive ctx (graceful shutdown); they end on their own or through killJobs.
	jobsCtx, killJobs := context.WithCancelCause(context.WithoutCancel(ctx))
	defer killJobs(errShutdown)
	a.mu.Lock()
	a.killJobs = killJobs
	a.mu.Unlock()

	var wg sync.WaitGroup
	pollCtx, stopPoll := context.WithCancel(ctx)
	defer stopPoll()
	fatal := a.poll(pollCtx, func(l *api.Lease) {
		jctx, jcancel := context.WithCancelCause(jobsCtx)
		rj := &runningJob{lease: l, cancel: jcancel, done: make(chan struct{})}
		prev := a.track(rj)
		if prev != nil {
			// The server requeued the job (e.g. heartbeats were lost) and handed it back: the attempt
			// still running here is stale. Stop it, then run the new attempt.
			a.logf("job %s: new lease replaces the attempt still running here; stopping that one", l.JobID)
			prev.cancel(errStale)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(rj.done)
			defer jcancel(nil)
			if prev != nil {
				<-prev.done // same container and volume names: wait for its cleanup
			}
			if run(jctx, l) && a.Once {
				stopPoll() // a stale or unreported attempt is not the one: the server runs it again here
			}
			a.mu.Lock()
			if a.running[l.JobID] == rj {
				delete(a.running, l.JobID)
			}
			a.mu.Unlock()
			a.signal()
		}()
	})

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	if n := a.runningCount(); n > 0 {
		a.logf("waiting up to %s for %d running job(s)", a.Grace, n)
	}
	select {
	case <-done:
	case <-jobsCtx.Done():
		<-done
	case <-time.After(a.Grace):
		a.logf("grace period over; stopping running jobs (the server will requeue them)")
		killJobs(errShutdown)
		<-done
	}
	return fatal
}

// poll long-polls machine.lease while there is free budget, handing each lease to start.
// It returns when ctx ends (nil) or the server rejects the machine token.
func (a *Agent) poll(ctx context.Context, start func(*api.Lease)) error {
	bo := newBackoff(time.Second, 30*time.Second)
	for ctx.Err() == nil {
		// Volumes are pruned only while nothing runs: this loop is what starts jobs, so none
		// can start meanwhile.
		if now := time.Now(); a.runningCount() == 0 {
			if due, low := a.pruneDue(now); due {
				a.pruneVolumes(ctx, now)
				if low {
					a.diskPruned()
				}
			}
		}
		if !a.hasCapacity() {
			select {
			case <-a.wake:
			case <-ctx.Done():
			}
			continue
		}
		if a.checkRuntime(ctx, true) != "" {
			// A runtime that does not answer would fail every job at once: take none.
			select {
			case <-time.After(a.healthRetry()):
			case <-ctx.Done():
			}
			continue
		}
		req := api.LeaseRequest{
			Budget:  a.cfg.Budget.Report(),
			Labels:  a.labels,
			Running: a.runningIDs(),
			WaitMs:  leaseWait.Milliseconds(),
			Version: Version,
			// It polls by a budget set on the server (learnBudget, hasCapacity).
			ServerBudget: true,
		}
		if !a.beginLease() {
			continue // draining for an upgrade: hasCapacity now waits
		}
		l, err := a.mc.Lease(ctx, req)
		if err == nil && l != nil {
			a.logf("job %s (%s/%s @ %.12s, attempt %d) leased", l.JobID, l.Project, l.Scope, l.Commit, l.Attempt)
			start(l)
		}
		a.endLease()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if isCode(err, api.CodeUnauthorized) {
				return fmt.Errorf("the server rejected this machine's token (%v); join again with `pitlane machine join`", err)
			}
			d := bo.Next()
			a.logf("lease: %v (retrying in %s)", err, d.Round(100*time.Millisecond))
			select {
			case <-time.After(d):
			case <-ctx.Done():
			}
			continue
		}
		bo.Reset()
	}
	return nil
}

// track records rj as running and returns the attempt of the same job it replaces, if any. A
// lease that arrives while the owner keeps the machine from working (the pause came while the
// poll was open) is handed back at once: rj starts cancelled for its owner, and reports yielded.
func (a *Agent) track(rj *runningJob) (prev *runningJob) {
	a.mu.Lock()
	prev = a.running[rj.lease.JobID]
	a.running[rj.lease.JobID] = rj
	away := a.unavail != nil
	a.mu.Unlock()
	if away {
		rj.cancel(errOwner)
	}
	return prev
}

func (a *Agent) signal() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func jobLimitText(n int) string {
	if n == 0 {
		return "unlimited"
	}
	return fmt.Sprint(n)
}

// hasCapacity reports whether running jobs leave a slot, CPU and memory free, counted as the
// server schedules them: the scheduling cost each lease carries (learned from measured runs,
// often less than declared) against the budget, CPU times the server's overcommit. A lease from
// an older server carries neither: the declared cost with its services, no overcommit.
func (a *Agent) hasCapacity() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.draining() {
		return false // for an upgrade
	}
	if a.unavail != nil {
		return false // its owner's pause or schedule
	}
	if a.Once && len(a.running) > 0 {
		return false // one job at a time, and the first reported one ends the run
	}
	var cpus float64
	var mem int64
	over := 1.0
	for _, rj := range a.running {
		if sc := rj.lease.SchedCost; sc != nil {
			cpus += sc.CPUs
			mem += sc.Memory
		} else {
			c, m := rj.lease.Spec.Total()
			cpus += c
			mem += m
		}
		over = max(over, rj.lease.CPUOvercommit)
	}
	budget := a.cfg.Budget.WithOverride(a.srvBudget)
	budgetMem := a.budgetMem
	if a.srvMem > 0 {
		budgetMem = a.srvMem
	}
	return (budget.Jobs == 0 || len(a.running) < budget.Jobs) && cpus < budget.CPUs*over && mem < budgetMem
}

// learnBudget takes the budget set on the server from a machine.stats answer (nil: none, the
// config's applies), logs a change and wakes the poll loop, which may wait for room a raised
// budget now gives.
func (a *Agent) learnBudget(b *api.Budget) {
	var nb api.Budget
	var mem int64
	if b != nil {
		if m, err := api.ParseSize(b.Memory); err == nil && m > 0 && b.CPUs > 0 {
			nb.CPUs, nb.Memory, mem = b.CPUs, b.Memory, m
		}
		nb.Jobs = max(0, b.Jobs)
	}
	a.mu.Lock()
	changed := nb != a.srvBudget
	a.srvBudget, a.srvMem = nb, mem
	a.mu.Unlock()
	if !changed {
		return
	}
	own := a.cfg.Budget
	if nb == (api.Budget{}) {
		a.logf("budget: this machine's own again, %g cpus / %s, job limit %s", own.CPUs, own.Memory, jobLimitText(own.Jobs))
	} else {
		b := own.WithOverride(nb)
		a.logf("budget set on the server: %g cpus / %s (own: %g cpus / %s), job limit %s", b.CPUs, b.Memory, own.CPUs, own.Memory, jobLimitText(b.Jobs))
	}
	a.signal()
}

// memInUse is the memory a running job's containers use, from its latest stats sample (0: not
// sampled yet). Its heartbeat carries it.
func (a *Agent) memInUse(jobID string) int64 {
	a.mu.Lock()
	rj := a.running[jobID]
	var s *sampler
	if rj != nil {
		s = rj.usage
	}
	a.mu.Unlock()
	if s == nil {
		return 0
	}
	return s.inUse()
}

// setSampler attaches a job's usage sampler (nil detaches it).
func (a *Agent) setSampler(jobID string, s *sampler) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if rj := a.running[jobID]; rj != nil && rj.lease != nil {
		rj.usage = s
	}
}

func (a *Agent) runningIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := make([]string, 0, len(a.running))
	for id := range a.running {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (a *Agent) runningCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.running)
}

// machineLabels is the configured labels plus linux and the container architecture.
func machineLabels(cfg []string, arch string) []string {
	ls := append([]string{}, cfg...)
	for _, l := range []string{"linux", arch} {
		if l != "" && !slices.Contains(ls, l) {
			ls = append(ls, l)
		}
	}
	return ls
}

func (a *Agent) lockFor(m map[string]*sync.Mutex, key string) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	l, ok := m[key]
	if !ok {
		l = &sync.Mutex{}
		m[key] = l
	}
	return l
}

// baseLabels are the labels on everything this agent creates.
func (a *Agent) baseLabels() map[string]string {
	m := map[string]string{LabelAgent: a.cfg.Name, LabelInstall: a.cfg.InstallID}
	for k, v := range a.extra {
		m[k] = v
	}
	return m
}

// owned selects what this install of this agent created: its name and its install id. It is the
// only place the agent builds a docker.Selector (a test checks), so every list and remove the
// agent performs is filtered by both labels.
func (a *Agent) owned() docker.Selector {
	sel, err := docker.Select(map[string]string{LabelAgent: a.cfg.Name, LabelInstall: a.cfg.InstallID})
	if err != nil {
		panic(err) // New guarantees a name and an install id
	}
	return sel
}

// Container hardening for every container the agent creates (job, service, helper). Docker's
// default set is cut down to what common test workloads need:
//   - CHOWN, DAC_OVERRIDE, FOWNER: a root process may own, read and write files it did not
//     create (package installs, fixture setup, the helper's chown of the workspace);
//   - SETUID, SETGID: images that drop to another user (gosu, su-exec, postgres and redis
//     entrypoints);
//   - KILL: signal processes of another user in the container (test runners, service
//     entrypoints);
//   - NET_BIND_SERVICE: services listening on ports below 1024.
//
// Dropped from Docker's default: MKNOD, NET_RAW (raw sockets; ping keeps working through the
// unprivileged ICMP sockets Docker enables), SETPCAP, SETFCAP, FSETID, SYS_CHROOT and AUDIT_WRITE. no-new-privileges stops setuid binaries (sudo) from gaining
// privileges.
var containerCaps = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETUID", "SETGID", "KILL", "NET_BIND_SERVICE"}

// createContainer creates every container of the agent: it stamps the agent's labels and the
// hardening (pids limit, capabilities, no-new-privileges) so no call site can skip them.
func (a *Agent) createContainer(ctx context.Context, name string, cfg docker.ContainerConfig) (string, error) {
	labels := a.baseLabels()
	for k, v := range cfg.Labels {
		if _, base := labels[k]; !base {
			labels[k] = v
		}
	}
	cfg.Labels = labels
	pids := a.cfg.PidsLimit
	cfg.HostConfig.PidsLimit = &pids
	cfg.HostConfig.CapDrop = []string{"ALL"}
	cfg.HostConfig.CapAdd = append([]string(nil), containerCaps...)
	cfg.HostConfig.SecurityOpt = []string{"no-new-privileges"}
	cfg.HostConfig.CgroupParent = a.cfg.CgroupParent
	cfg.HostConfig.NanoCPUs = a.cpuLimit(cfg.HostConfig.NanoCPUs)
	// No swap: a job over its memory limit is OOM-killed (and retried at its declared cost)
	// instead of slowing down on a host with swap, and the measured memory stays the real use.
	if cfg.HostConfig.Memory > 0 {
		cfg.HostConfig.MemorySwap = cfg.HostConfig.Memory
	}
	// Not cancelled with the job: a create abandoned halfway may still finish in the daemon after
	// the job's cleanup listed its containers, leaving one that holds the workspace volume. Its
	// id is always returned, so the caller removes it (the next step sees the cancellation).
	return a.dk.ContainerCreate(context.WithoutCancel(ctx), name, cfg)
}

// sweep removes containers, networks and volumes this agent left behind (at startup it holds no
// jobs, so that is all of them), keeping the mirror and cache volumes, and the old job directories.
// It only sees objects with this agent's name and install id.
func (a *Agent) sweep(ctx context.Context) {
	n := a.removeLabelled(ctx, a.owned(), func(l map[string]string) bool {
		return l[LabelMirror] != "1" && l[LabelCache] != "1"
	})
	if n > 0 {
		a.logf("removed %d leftover container(s), network(s) and volume(s)", n)
	}
	dirs, _ := os.ReadDir(filepath.Join(a.cfg.WorkDir, "jobs"))
	for _, d := range dirs {
		a.removeDir(ctx, filepath.Join(a.cfg.WorkDir, "jobs", d.Name()))
	}
}

// removeLabelled removes the containers, then networks, then volumes that sel selects and for
// which del returns true. It returns how many it removed.
func (a *Agent) removeLabelled(ctx context.Context, sel docker.Selector, del func(map[string]string) bool) int {
	n := 0
	if cs, err := a.dk.ContainerList(ctx, sel); err != nil {
		a.logf("cleanup: list containers: %v", err)
	} else {
		for _, c := range cs {
			if !del(c.Labels) {
				continue
			}
			if err := a.dk.ContainerRemove(ctx, sel, c.ID); err != nil {
				a.logf("cleanup: remove container %.12s: %v", c.ID, err)
			} else {
				n++
			}
		}
	}
	if ns, err := a.dk.NetworkList(ctx, sel); err != nil {
		a.logf("cleanup: list networks: %v", err)
	} else {
		for _, nw := range ns {
			if !del(nw.Labels) {
				continue
			}
			if err := a.dk.NetworkRemove(ctx, sel, nw.ID); err != nil {
				a.logf("cleanup: remove network %s: %v", nw.Name, err)
			} else {
				n++
			}
		}
	}
	if vs, err := a.dk.VolumeList(ctx, sel); err != nil {
		a.logf("cleanup: list volumes: %v", err)
	} else {
		for _, v := range vs {
			if !del(v.Labels) {
				continue
			}
			if err := removeVolume(ctx, a.dk, sel, v.Name); err != nil {
				a.logf("cleanup: remove volume %s: %v", v.Name, err)
			} else {
				n++
			}
		}
	}
	return n
}

// removeVolume retries briefly: a just-removed container can hold a volume for a moment.
func removeVolume(ctx context.Context, dk *docker.Client, sel docker.Selector, name string) error {
	var err error
	for i := 0; i < 10; i++ {
		if err = dk.VolumeRemove(ctx, sel, name); err == nil || !docker.IsConflict(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(300 * time.Millisecond):
		}
	}
	return err
}

// removeDir deletes a job directory. Files a root container wrote into the out dir may not be
// deletable by an unprivileged agent; then a helper container removes them.
func (a *Agent) removeDir(ctx context.Context, dir string) {
	if err := os.RemoveAll(dir); err == nil {
		return
	}
	parent, base := filepath.Split(filepath.Clean(dir))
	_, _, err := a.runCapture(ctx, docker.ContainerConfig{
		Image:      a.cfg.HelperImage,
		Entrypoint: []string{},
		Cmd:        []string{"rm", "-rf", "/d/" + base},
		User:       "0",
		HostConfig: docker.HostConfig{Mounts: []docker.Mount{{Type: "bind", Source: parent, Target: "/d"}}},
	})
	if err == nil {
		err = os.RemoveAll(dir)
	}
	if err != nil {
		a.logf("cleanup: remove %s: %v", dir, err)
	}
}

var errShutdown = errors.New("agent shut down")
