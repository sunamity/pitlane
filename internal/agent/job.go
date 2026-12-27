package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

var (
	errCancelled = errors.New("cancelled")
	errPreempted = errors.New("preempted for a higher-priority job")
	errStale     = errors.New("lease taken away (stale_lease)")
)

// In-container paths.
const (
	pathWorkspace = "/workspace"
	pathMirror    = "/git"
	pathIn        = "/in"
	pathOut       = "/pitlane/out"
	pathState     = "/pitlane/state" // the job script's markers for the agent (see jobScript)
	stopGrace     = 10 * time.Second
	timeoutExit   = 124
	oomExit       = 137 // 128 + SIGKILL, as a shell reports a process the kernel killed for memory
)

// jobScript runs the setup lines (one shell, so exports carry over; a failing line stops it)
// and then the command as a child, forwarding TERM/INT/HUP to it. After a failure it compares the
// cgroup's OOM-kill count with the count before the command and leaves a marker in
// pathState when the kernel killed a process for memory: the runtime's own OOM flag can be lost
// when the container exits right after the kill. Only shell builtins are used.
//
// The counter is the container's (cgroup v2 memory.events), so a kill anywhere in the command's
// process tree counts, including one forced by a parent slice's cap. If the kernel picks this
// script itself, no marker is written and Docker's OOMKilled flag is the only source. Signals
// reach the direct child only, as with the earlier exec: putting the command in its own process
// group would need `set -m`, which dash refuses without a terminal. The command's stdin is
// /dev/null (an asynchronous list without job control), which it was in practice before too.
const jobScript = `set -e
eval "$PITLANE_SETUP"
set +e
oomkills() {
  for f in /sys/fs/cgroup/memory.events /sys/fs/cgroup/memory/memory.oom_control; do
    if [ -r "$f" ]; then
      while read -r k v; do [ "$k" = oom_kill ] && { echo "$v"; return; }; done <"$f"
    fi
  done
  echo 0
}
before=$(oomkills)
sh -c "$PITLANE_COMMAND" &
child=$!
trap 'kill -TERM "$child" 2>/dev/null' TERM INT HUP
while :; do
  wait "$child"; rc=$?
  kill -0 "$child" 2>/dev/null || break
done
if [ "$rc" -ne 0 ] && [ "$(oomkills)" != "$before" ]; then : >` + pathState + `/oom; fi
exit "$rc"`

type job struct {
	a      *Agent
	l      *api.Lease
	log    *logBuffer
	dir    string // host directory for this attempt (bundle in, outputs out)
	labels map[string]string
	start  time.Time
	cancel context.CancelCauseFunc

	phase      atomic.Value      // string: what the attempt is doing now (api.Phase*), sent with each heartbeat
	persistent []string          // mirror and cache volumes this job uses
	services   map[string]string // service name -> container id
	limits     []memLimit        // each container's memory limits, the job container first
	image      *api.JobImage     // where the job's built image came from (builds only)
	sync       *cacheSync        // synced caches: pulled before the job, pushed after a pass
	synced     []syncedCache
	snaps      *jobSnapshots // the snapshot cache: pulled before the job, a producer's entries pushed after a pass
	// releaseSnaps ends the job's use of the machine's snapshot copy; extraEnv is set over the
	// spec's env (snapshot paths, image digest) and dropEnv removed from it first.
	releaseSnaps func()
	extraEnv     map[string]string
	dropEnv      []string
}

// memLimit is a container's hard memory limit and the declared one it may be below.
type memLimit struct {
	who      string // "" for the job container, else "service <name>"
	id       string
	hard     int64
	declared int64
}

// logf writes an agent line into the job's log.
func (j *job) logf(format string, args ...any) {
	fmt.Fprintf(j.log, "[pitlane] "+format+"\n", args...)
}

// runJob runs one leased attempt end to end: it heartbeats from the first moment, executes,
// cleans up, flushes the log and reports (unless the lease went stale or the agent shut down).
// It returns whether the server accepted the result.
func (a *Agent) runJob(parent context.Context, l *api.Lease) (reported bool) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	j := &job{
		a:      a,
		l:      l,
		log:    &logBuffer{},
		dir:    filepath.Join(a.cfg.WorkDir, "jobs", sanitize(l.JobID)),
		labels: a.baseLabels(),
		start:  time.Now(),
		cancel: cancel,
	}
	j.labels[LabelJob] = l.JobID
	j.labels[LabelProject] = l.Project
	j.phase.Store(api.PhaseSetup)

	interval := time.Duration(l.HeartbeatMs) * time.Millisecond
	if a.heartbeat > 0 {
		interval = a.heartbeat
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	up := &uploader{
		c: a.mc, jobID: l.JobID, lease: l.LeaseID, buf: j.log, interval: interval,
		ttl:       time.Duration(l.LeaseTTLMs) * time.Millisecond,
		onCancel:  func() { cancel(errCancelled) },
		onPreempt: func() { cancel(errPreempted) },
		onStale:   func() { cancel(errStale) },
		mem:       func() int64 { return a.memInUse(l.JobID) },
		phase:     func() string { return j.phase.Load().(string) },
	}
	up.start() // the lease was granted just now: its TTL runs from here
	upCtx, stopUp := context.WithCancel(context.Background())
	upDone := make(chan struct{})
	go func() { defer close(upDone); up.loop(upCtx, a.logf) }()

	rep := j.execute(ctx)
	rep.Image = j.image
	a.noteInfra(rep)
	j.pushCaches(ctx, rep)
	j.publishSnapshots(ctx, rep)
	// Why the job ended is decided now: a shutdown that starts during cleanup must not drop a
	// result that is already complete.
	cause := context.Cause(ctx)

	// Cleanup comes before the report so the server never hands out capacity whose containers are
	// still here. It never uses the job's context: it must run after cancellation too. The
	// uploader keeps heartbeating meanwhile.
	cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Minute)
	j.cleanup(cctx)
	ccancel()
	stopUp()
	<-upDone

	switch {
	case errors.Is(cause, errStale):
		a.logf("job %s: lease is stale or lost; stopped without report", l.JobID)
		return false
	case errors.Is(cause, errShutdown):
		a.logf("job %s: stopped by shutdown; the server will requeue it", l.JobID)
		return false
	}
	fctx, fcancel := context.WithTimeout(context.Background(), time.Minute)
	defer fcancel()
	if err := up.flush(fctx); err != nil {
		if errors.Is(err, errStaleLease) {
			a.logf("job %s: lease is stale; not reporting", l.JobID)
			return false
		}
		a.logf("job %s: %v", l.JobID, err)
	}
	rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer rcancel()
	if err := a.report(rctx, l, *rep); err != nil {
		a.logf("job %s: report: %v", l.JobID, err)
		return false
	}
	a.logf("job %s: %s%s", l.JobID, rep.State, exitSuffix(rep.ExitCode))
	return true
}

func exitSuffix(code *int) string {
	if code == nil {
		return ""
	}
	return fmt.Sprintf(" (exit %d)", *code)
}

// report posts the result, retrying transient failures for a while.
func (a *Agent) report(ctx context.Context, l *api.Lease, rep api.Report) error {
	bo := newBackoff(500*time.Millisecond, 10*time.Second)
	for {
		err := a.mc.Report(ctx, l.JobID, l.LeaseID, rep)
		if err == nil || !retryable(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(bo.Next()):
		}
	}
}

// fail turns an error before or around the command into a report, honouring why ctx ended.
func (j *job) fail(ctx context.Context, err error) *api.Report {
	if errors.Is(context.Cause(ctx), errCancelled) {
		j.logf("cancelled")
		return &api.Report{State: api.StateCancelled, Reason: "cancelled"}
	}
	if errors.Is(context.Cause(ctx), errPreempted) {
		j.logf("preempted before the command ran")
		return &api.Report{State: api.StatePreempted, Reason: "preempted"}
	}
	if errors.Is(context.Cause(ctx), errOwner) {
		j.logf("stopped before the command ran: this machine's owner paused it or its schedule ended; the server requeues it")
		return &api.Report{State: api.StateYielded, Reason: "owner"}
	}
	if ctx.Err() != nil { // stale lease or shutdown: no report is sent
		return &api.Report{State: api.StateError, Reason: context.Cause(ctx).Error()}
	}
	var up errUpgrading
	if errors.As(err, &up) && j.phase.Load() != api.PhaseRunning {
		j.logf("%v", err)
		return &api.Report{State: api.StateYielded, Reason: api.YieldUpgrade}
	}
	var nb errNoBuilder
	if errors.As(err, &nb) && j.phase.Load() != api.PhaseRunning {
		j.logf("%v", err)
		return &api.Report{State: api.StateYielded, Reason: api.YieldNoBuilder}
	}
	var rel errRelease
	if errors.As(err, &rel) && j.phase.Load() != api.PhaseRunning {
		j.logf("%v", err)
		return &api.Report{State: api.StateYielded, Reason: api.YieldRelease}
	}
	j.logf("error: %v", err)
	rep := &api.Report{State: api.StateError, Reason: err.Error()}
	if j.phase.Load() != api.PhaseRunning && !isJobFault(err) {
		// Before the command started, and not the job's own doing: this machine's.
		rep.Infra = true
		j.logf("the job's command did not start: an infrastructure error, so the server may run the job on another machine")
	}
	return rep
}

// jobFault marks an error before the command as the job's own (an image that does not exist, a
// failing build, a service that never gets ready), not its machine's: the job would fail the
// same way anywhere, so it is no infrastructure error (Report.Infra).
type jobFault struct{ error }

func (e jobFault) Unwrap() error { return e.error }

func isJobFault(err error) bool {
	var f jobFault
	var nr errServices // services that exited or never got ready
	return errors.As(err, &f) || errors.As(err, &nr)
}

// bundleRefused is whether the server refused the job's bundle (a 4xx): no other machine gets
// it either. A 5xx (a proxy while the server restarts), a timeout (408) or too many requests
// (429) that outlasted the client's retries is no answer about the job.
func bundleRefused(err error) bool {
	var ae *api.Error
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return ae.Status >= 400 && ae.Status < 500
}

// badRequest marks a 400 from the daemon on creating or starting a container as the job's own:
// Docker answers it for what the job's spec decides (a command the image does not have, such as
// sh, or a limit it refuses), the same on every machine. Except a bind mount's missing source,
// and more CPUs than this runtime has ("Range of CPUs is from 0.01 to 4.00"): another machine can
// run the job, so these stay infrastructure errors; the second says so.
func badRequest(err error) error {
	var de *docker.Error
	if !errors.As(err, &de) || de.Status != http.StatusBadRequest {
		return err
	}
	if strings.Contains(de.Message, "bind source path does not exist") {
		// Every bind mount's source is a directory the agent just made: the runtime does not see
		// it (stale file sharing), which is this machine's fault.
		return err
	}
	if strings.Contains(de.Message, "Range of CPUs") {
		return fmt.Errorf("%w (the job's CPUs exceed this machine's container runtime; another machine may have more)", err)
	}
	return jobFault{err}
}

func (j *job) execute(ctx context.Context) *api.Report {
	l, spec, a := j.l, j.l.Spec, j.a
	j.logf("job %s attempt %d on %s: %s/%s @ %s", l.JobID, l.Attempt, a.cfg.Name, l.Project, l.Scope, l.Commit)
	if err := os.MkdirAll(filepath.Join(j.dir, "in"), 0o700); err != nil {
		return j.fail(ctx, err)
	}
	outDir := filepath.Join(j.dir, "out")
	if err := os.MkdirAll(outDir, 0o777); err != nil {
		return j.fail(ctx, err)
	}
	os.Chmod(outDir, 0o777) // non-root job images must be able to write here; umask may have masked it
	stateDir := filepath.Join(j.dir, "state")
	if err := os.MkdirAll(stateDir, 0o777); err != nil {
		return j.fail(ctx, err)
	}
	os.Chmod(stateDir, 0o777)

	// The helper image first, then the job's image when it is at hand (pulled, or built and
	// already here): its user owns the workspace from the checkout on. An image still to be
	// built needs the checkout (it is built from the workspace); its user gets the workspace
	// after the build.
	if err := j.ensureHelper(ctx); err != nil {
		return j.fail(ctx, err)
	}
	image, uid, owned, ownedID := spec.Image, "", false, ""
	if b := spec.ImageBuild; b != nil {
		image = b.Tag(a.platform)
		if ii, err := a.dk.ImageInspect(ctx, image); err == nil {
			owned, ownedID = true, ii.ID
		}
	} else {
		if err := j.ensureImage(ctx, image); err != nil {
			return j.fail(ctx, err)
		}
		owned = true
	}
	a.checkHelperImage(ctx) // the helper image runs services' readiness probes too
	if owned {
		uid = j.workspaceOwner(ctx, image)
	}

	mirrorVol := volumeName("pitlane-git-", j.org(), l.Project)
	wsVol := "pitlane-ws-" + sanitize(l.JobID)
	// A shared cache is kept (and pruned when unused); a per-job one carries the job's label, so
	// cleanup removes it with the workspace.
	type cacheVol struct {
		name, vol string
		perJob    bool
	}
	var cacheVols []cacheVol
	j.persistent = []string{mirrorVol}
	for name, c := range jobCacheSet(spec) {
		cv := cacheVol{name, j.cacheVolume(name, c.PerJob), c.PerJob}
		cacheVols = append(cacheVols, cv)
		if !c.PerJob {
			j.persistent = append(j.persistent, cv.vol)
		}
	}
	a.touchVolumes(j.persistent...) // used now (and again when the job ends)
	if err := j.volume(ctx, mirrorVol, map[string]string{LabelMirror: "1"}, false); err != nil {
		return j.fail(ctx, err)
	}
	for _, cv := range cacheVols {
		labels := map[string]string{LabelCacheName: cv.name}
		if !cv.perJob {
			labels[LabelCache] = "1"
		}
		if err := j.volume(ctx, cv.vol, labels, cv.perJob); err != nil {
			return j.fail(ctx, err)
		}
	}
	if err := j.volume(ctx, wsVol, nil, true); err != nil {
		return j.fail(ctx, err)
	}
	if j.synced = syncedCaches(spec, func(n string) string { return j.cacheVolume(n, false) }); len(j.synced) > 0 {
		j.sync = &cacheSync{srv: a.mc, vol: helperCaches{j: j, uid: uid}, jobID: l.JobID, lease: l.LeaseID,
			stage: filepath.Join(j.dir, "cache"), logf: j.logf,
			pullTimeout: cachePullTimeout, pullMax: cachePullMax, pushTimeout: cachePushTimeout, pushMax: cachePushMax}
		j.sync.Pull(ctx, j.synced)
	}
	mounts := []docker.Mount{
		{Type: "volume", Source: wsVol, Target: pathWorkspace},
		{Type: "volume", Source: mirrorVol, Target: pathMirror, ReadOnly: true},
		{Type: "bind", Source: outDir, Target: pathOut},
		{Type: "bind", Source: stateDir, Target: pathState},
	}
	mounts = append(mounts, j.cacheMounts(spec.Caches)...)

	if err := j.checkout(ctx, mirrorVol, wsVol, uid); err != nil {
		return j.fail(ctx, err)
	}
	if spec.ImageBuild != nil {
		im, err := j.ensureBuilt(ctx, spec.ImageBuild, wsVol)
		if err != nil {
			return j.fail(ctx, err)
		}
		j.image = im
		// The copy that set the owner may have been replaced (the server has another image).
		if ii, err := a.dk.ImageInspect(ctx, image); err != nil || ii.ID != ownedID {
			owned = false
		}
		if !owned {
			if uid := j.workspaceOwner(ctx, image); uid != "" {
				if _, err := j.helper(ctx, []docker.Mount{{Type: "volume", Source: wsVol, Target: pathWorkspace}},
					"chown", "--workspace", pathWorkspace, "--uid", uid); err != nil {
					return j.fail(ctx, err)
				}
			}
		}
	}

	network := ""
	if len(spec.Services) > 0 {
		j.phase.Store(api.PhaseServices)
		network = "pitlane-" + sanitize(l.JobID)
		if err := j.startServices(ctx, network, wsVol); err != nil {
			if rep := j.serviceOOM(ctx, err); rep != nil {
				return rep
			}
			return j.fail(ctx, err)
		}
	}

	j.extraEnv = map[string]string{}
	if ii, err := a.dk.ImageInspect(ctx, image); err == nil {
		if id := imageIdentity(spec.ImageBuild, a.platform, ii); id != "" {
			j.extraEnv[api.EnvImageDigest] = id
		}
	}
	_, j.dropEnv = api.SnapshotEnvNames("")
	if sn := spec.Snapshots; sn != nil {
		_, j.dropEnv = api.SnapshotEnvNames(sn.Name)
		snapMounts, snapEnv := j.prepareSnapshots(ctx, func() string { return j.workspaceOwner(ctx, image) })
		mounts = append(mounts, snapMounts...)
		maps.Copy(j.extraEnv, snapEnv)
	}

	memory, err := api.ParseSize(spec.Cost.Memory)
	if err != nil {
		return j.fail(ctx, jobFault{fmt.Errorf("cost.memory: %w", err)})
	}
	init := true
	hard := j.hardMem(memory)
	cfg := docker.ContainerConfig{
		Image:      image,
		Entrypoint: []string{}, // the image needs only a POSIX shell; its entrypoint is not used
		Cmd:        []string{"sh", "-c", jobScript},
		Env:        j.env(hard),
		WorkingDir: pathWorkspace,
		Labels:     j.labels,
		HostConfig: docker.HostConfig{
			Mounts:            mounts,
			NanoCPUs:          int64(spec.Cost.CPUs * 1e9),
			Memory:            hard,
			MemoryReservation: j.softMem(memory),
			NetworkMode:       network,
			Init:              &init,
		},
	}
	id, err := a.createContainer(ctx, "pitlane-"+sanitize(l.JobID), cfg)
	if err != nil {
		return j.fail(ctx, badRequest(fmt.Errorf("create job container: %w", err)))
	}
	j.limits = append([]memLimit{{id: id, hard: hard, declared: memory}}, j.limits...)
	return j.runCommand(ctx, id, outDir)
}

// pushCaches uploads the synced caches' new entries after a passed job: failed, cancelled and
// stopped jobs push nothing, since what they left in the cache is not known to be good.
func (j *job) pushCaches(ctx context.Context, rep *api.Report) {
	if j.sync == nil || rep.State != api.StatePassed || context.Cause(ctx) != nil {
		return
	}
	j.sync.Push(ctx, j.synced)
}

// runCommand starts the job container, streams its log, and waits for the exit, a timeout, a
// cancel, a stale lease or shutdown.
func (j *job) runCommand(ctx context.Context, id, outDir string) *api.Report {
	a, spec := j.a, j.l.Spec
	bg := context.WithoutCancel(ctx)
	if err := a.dk.ContainerStart(ctx, id); err != nil {
		return j.fail(ctx, badRequest(fmt.Errorf("start job container: %w", err)))
	}
	j.phase.Store(api.PhaseRunning)
	started := time.Now()
	j.logf("running: %s", oneLine(spec.Command))

	// Measure what the job uses while it runs (job container and services).
	containers := map[string]string{"": id}
	for name, sid := range j.services {
		containers[name] = sid
	}
	smp := newSampler(a.dk, containers)
	a.setSampler(j.l.JobID, smp)
	defer a.setSampler(j.l.JobID, nil)
	every := a.statsEvery
	if every <= 0 {
		every = statsEvery
	}
	statsCtx, stopStats := context.WithCancel(bg)
	statsDone := make(chan struct{})
	go func() { defer close(statsDone); smp.run(statsCtx, every) }()
	endStats := sync.OnceFunc(func() { stopStats(); <-statsDone })
	defer endStats()

	logsCtx, stopLogs := context.WithCancel(bg)
	defer stopLogs()
	logsDone := make(chan struct{})
	go func() {
		defer close(logsDone)
		rc, err := a.dk.ContainerLogs(logsCtx, id, true)
		if err != nil {
			j.logf("cannot stream the container log: %v", err)
			return
		}
		defer rc.Close()
		if err := docker.Demux(rc, j.log, j.log); err != nil && logsCtx.Err() == nil {
			j.logf("container log stream: %v", err)
		}
	}()

	type exit struct {
		code int
		err  error
	}
	waitCh := make(chan exit, 1)
	go func() {
		c, err := a.dk.ContainerWait(bg, id)
		waitCh <- exit{c, err}
	}()
	var timeout <-chan time.Time
	if spec.TimeoutSec > 0 {
		t := time.NewTimer(time.Duration(spec.TimeoutSec) * time.Second)
		defer t.Stop()
		timeout = t.C
	}

	var res exit
	timedOut := false
	select {
	case res = <-waitCh:
	case <-timeout:
		timedOut = true
		a.dk.ContainerStop(bg, id, stopGrace)
		res = <-waitCh
	case <-ctx.Done():
		if errors.Is(context.Cause(ctx), errStale) {
			a.dk.ContainerKill(bg, id, "KILL")
		} else {
			a.dk.ContainerStop(bg, id, stopGrace)
		}
		res = <-waitCh
	}
	// The log stream ends when the container exits; don't hang on a stuck stream.
	select {
	case <-logsDone:
	case <-time.After(10 * time.Second):
		stopLogs()
		<-logsDone
	}
	if res.err != nil && !timedOut && ctx.Err() == nil {
		return j.fail(ctx, fmt.Errorf("wait for job container: %w", res.err))
	}
	endStats() // the last sample is in: read the results
	code := res.code
	elapsed := time.Since(started)
	dur := elapsed.Round(100 * time.Millisecond)

	rep := &api.Report{}
	switch {
	case ctx.Err() != nil && !errors.Is(context.Cause(ctx), errCancelled) && !errors.Is(context.Cause(ctx), errPreempted) && !errors.Is(context.Cause(ctx), errOwner):
		return j.fail(ctx, context.Cause(ctx)) // stale or shutdown: not reported
	case errors.Is(context.Cause(ctx), errCancelled):
		j.logf("cancelled after %s (exit code %d)", dur, code)
		rep.State, rep.Reason = api.StateCancelled, "cancelled"
	case errors.Is(context.Cause(ctx), errPreempted):
		j.logf("preempted after %s for a higher-priority job; the server requeues it", dur)
		rep.State, rep.Reason = api.StatePreempted, "preempted"
	case errors.Is(context.Cause(ctx), errOwner):
		j.logf("stopped after %s: this machine's owner paused it or its schedule ended; the server requeues it", dur)
		rep.State, rep.Reason = api.StateYielded, "owner"
	case timedOut:
		code = timeoutExit
		j.logf("timeout after %s; stopped", time.Duration(spec.TimeoutSec)*time.Second)
		rep.State, rep.Reason = api.StateFailed, "timeout"
	case code == 0:
		j.logf("exit code 0 (%s)", dur)
		rep.State = api.StatePassed
	default:
		j.logf("exit code %d (%s)", code, dur)
		rep.State = api.StateFailed
		if k, ok := j.oomKilled(bg, code); ok {
			who := ""
			if k.who != "" {
				who = k.who + ": "
			}
			if k.hard < k.declared {
				// Limited below what it declared: the server runs it again at its declared memory.
				j.logf("%sout of memory at %s; retrying with %s", who, api.FormatMem(k.hard), api.FormatMem(k.declared))
				rep.State, rep.Reason = api.StateOOM, "out of memory"
			} else {
				j.logf("%sout of memory at %s, its declared limit", who, api.FormatMem(k.hard))
				code, rep.Reason = oomExit, "out of memory"
			}
		}
	}
	rep.ExitCode = &code
	rep.Usage = smp.result(elapsed)
	if u := rep.Usage; u != nil {
		j.logf("measured: peak memory %s, %.2f cpus on average (p95 %.2f), %d samples", api.FormatMem(u.PeakMemory), u.AvgCPUs, u.P95CPUs, u.Samples)
	}
	if rep.State == api.StatePreempted || rep.State == api.StateOOM || rep.State == api.StateYielded {
		rep.ExitCode = nil
		return rep // no outputs: the job runs again
	}

	outs, notes, err := collectOutputs(outDir, spec.OutputsMax)
	if err != nil {
		j.logf("outputs: %v", err)
	}
	for _, n := range notes {
		j.logf("%s", n)
	}
	if len(outs) > 0 {
		rep.Outputs = outs
		j.logf("outputs: %s", strings.Join(sortedKeys(outs), ", "))
	}
	return rep
}

// env is the job's environment: the spec's env plus the PITLANE_* variables. PITLANE_CPUS and
// PITLANE_MEMORY are the job container's limits (memory: its hard limit in bytes), so a command
// can size its own parallelism (test workers, browsers) to them instead of to the machine.
func (j *job) env(memLimit int64) []string {
	l, spec := j.l, j.l.Spec
	env := map[string]string{}
	for k, v := range spec.Env {
		env[k] = v
	}
	if _, ok := env["CI"]; !ok {
		env["CI"] = "true"
	}
	// Git refuses a repository owned by another user unless safe.directory says so, and only reads
	// that from global, system or command-line config. GIT_CONFIG_* counts as command line.
	if _, ok := env["GIT_CONFIG_COUNT"]; !ok {
		env["GIT_CONFIG_COUNT"] = "1"
		env["GIT_CONFIG_KEY_0"] = "safe.directory"
		env["GIT_CONFIG_VALUE_0"] = "*"
	}
	for k, v := range map[string]string{
		"PITLANE_JOB_ID":  l.JobID,
		"PITLANE_PROJECT": l.Project,
		"PITLANE_SCOPE":   l.Scope,
		"PITLANE_COMMIT":  l.Commit,
		"PITLANE_ATTEMPT": strconv.Itoa(l.Attempt),
		"PITLANE_MACHINE": j.a.cfg.Name,
		"PITLANE_WORKDIR": pathWorkspace,
		"PITLANE_OUT":     pathOut,
		"PITLANE_SETUP":   strings.Join(spec.Setup, "\n"),
		"PITLANE_COMMAND": spec.Command,
		"PITLANE_CPUS":    strconv.FormatFloat(float64(j.a.cpuLimit(int64(math.Round(spec.Cost.CPUs*1e9))))/1e9, 'f', -1, 64),
		"PITLANE_MEMORY":  strconv.FormatInt(memLimit, 10),
	} {
		env[k] = v
	}
	// Only the agent says where the snapshot cache is and whether this job may write it.
	for _, k := range j.dropEnv {
		delete(env, k)
	}
	maps.Copy(env, j.extraEnv)
	out := make([]string, 0, len(env))
	for _, k := range sortedKeys(env) {
		out = append(out, k+"="+env[k])
	}
	return out
}

// ensureHelper makes the helper (base) image present: loaded from the server, built for a
// development build, or pulled for an explicit helper_image (BaseLoader). One at a time.
func (j *job) ensureHelper(ctx context.Context) error {
	ref := j.a.cfg.HelperImage
	mu := j.a.lockFor(j.a.imgLock, ref)
	mu.Lock()
	defer mu.Unlock()
	t := time.Now()
	how, err := j.a.baseLoader(j.logf).Ensure(ctx, ref)
	if err != nil {
		return fmt.Errorf("helper image %s: %w", ref, err)
	}
	if how != "present" {
		j.logf("helper image %s %s in %s", ref, how, time.Since(t).Round(100*time.Millisecond))
	}
	return nil
}

// workspaceOwner is the uid[:gid] the workspace is chowned to for the image's user ("" root).
func (j *job) workspaceOwner(ctx context.Context, image string) string {
	uid, err := j.imageUID(ctx, image)
	if err != nil {
		j.logf("warning: cannot resolve the image user (%v); the workspace stays owned by root", err)
	}
	return uid
}

// ensureImage pulls an image unless present, one pull per image at a time on this machine.
func (j *job) ensureImage(ctx context.Context, ref string) error {
	mu := j.a.lockFor(j.a.imgLock, ref)
	mu.Lock()
	defer mu.Unlock()
	ok, err := j.a.dk.ImageExists(ctx, ref)
	if err != nil {
		return fmt.Errorf("inspect image %s: %w", ref, err)
	}
	if ok {
		return nil
	}
	j.logf("pulling image %s", ref)
	t := time.Now()
	progress := &lineWriter{line: func(s string) { j.logf("  %s", s) }}
	_, err = j.a.dk.EnsureImage(ctx, ref, progress)
	progress.Flush()
	if err != nil {
		err = fmt.Errorf("pull image %s: %w", ref, err)
		if docker.IsMissingImage(err) {
			err = jobFault{err}
		}
		return err
	}
	j.logf("pulled %s in %s", ref, time.Since(t).Round(100*time.Millisecond))
	return nil
}

var numericUser = regexp.MustCompile(`^\d+(:\d+)?$`)

// imageUID resolves the image's default user to uid:gid ("" for root or no user).
func (j *job) imageUID(ctx context.Context, ref string) (string, error) {
	ii, err := j.a.dk.ImageInspect(ctx, ref)
	if err != nil {
		return "", err
	}
	u := ii.Config.User
	switch {
	case u == "" || u == "root" || u == "0" || u == "0:0" || strings.HasPrefix(u, "root:"):
		return "", nil
	case numericUser.MatchString(u):
		return u, nil
	}
	out, code, err := j.a.runCapture(ctx, docker.ContainerConfig{
		Image:      ref,
		Entrypoint: []string{},
		Cmd:        []string{"sh", "-c", `echo "$(id -u):$(id -g)"`},
		User:       u,
		Labels:     j.labels,
	})
	if err != nil {
		return "", err
	}
	out = strings.TrimSpace(out)
	if code != 0 || !numericUser.MatchString(out) {
		return "", fmt.Errorf("`id` as user %q printed %q (exit %d)", u, out, code)
	}
	if out == "0:0" {
		return "", nil
	}
	return out, nil
}

// volume creates a named volume. Job volumes carry the job label (removed after the job);
// mirror and cache volumes carry the project label and persist.
func (j *job) volume(ctx context.Context, name string, extra map[string]string, perJob bool) error {
	labels := j.a.baseLabels()
	labels[LabelProject] = j.l.Project
	if perJob {
		labels[LabelJob] = j.l.JobID
	}
	for k, v := range extra {
		labels[k] = v
	}
	if err := j.a.dk.VolumeCreate(ctx, name, labels); err != nil {
		return fmt.Errorf("create volume %s: %w", name, err)
	}
	return nil
}

// helper runs `pitlane helper <args>` in the helper image and returns its stdout.
func (j *job) helper(ctx context.Context, mounts []docker.Mount, args ...string) (string, error) {
	out, code, err := j.a.runCapture(ctx, docker.ContainerConfig{
		Image:      j.a.cfg.HelperImage,
		Entrypoint: []string{},
		Cmd:        append([]string{"pitlane", "helper"}, args...),
		User:       "0",
		Labels:     j.labels,
		HostConfig: docker.HostConfig{Mounts: mounts},
	})
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("helper %s failed (exit %d): %s", args[0], code, strings.TrimSpace(out))
	}
	return out, nil
}

var shaLine = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// checkout brings the commit into the project's mirror volume (fetching only what the machine
// lacks) and checks it out into the job's workspace volume. One checkout per project at a time.
func (j *job) checkout(ctx context.Context, mirrorVol, wsVol, uid string) error {
	l := j.l
	mu := j.a.lockFor(j.a.projLock, l.Project)
	mu.Lock()
	defer mu.Unlock()
	t := time.Now()
	mirror := docker.Mount{Type: "volume", Source: mirrorVol, Target: pathMirror}
	out, err := j.helper(ctx, []docker.Mount{mirror}, "haves", "--mirror", pathMirror)
	if err != nil {
		return err
	}
	var haves []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); shaLine.MatchString(line) {
			haves = append(haves, line)
		}
	}
	inDir := filepath.Join(j.dir, "in")
	f, err := os.Create(filepath.Join(inDir, "bundle"))
	if err != nil {
		return err
	}
	got, err := j.a.mc.Bundle(ctx, l.JobID, l.LeaseID, haves, f)
	cerr := f.Close()
	if err != nil {
		if revoked(err) {
			j.cancel(errStale)
			return errStale
		}
		err = fmt.Errorf("fetch bundle: %w", err)
		if bundleRefused(err) {
			return jobFault{err}
		}
		return err
	}
	if cerr != nil {
		return cerr
	}
	var size int64
	if got {
		fi, _ := os.Stat(filepath.Join(inDir, "bundle"))
		size = fi.Size()
	} else {
		os.Remove(filepath.Join(inDir, "bundle"))
	}
	args := []string{"checkout", "--mirror", pathMirror, "--bundle", pathIn + "/bundle",
		"--commit", l.Commit, "--workspace", pathWorkspace}
	if uid != "" {
		args = append(args, "--uid", uid)
	}
	if _, err := j.helper(ctx, []docker.Mount{
		mirror,
		{Type: "volume", Source: wsVol, Target: pathWorkspace},
		{Type: "bind", Source: inDir, Target: pathIn, ReadOnly: true},
	}, args...); err != nil {
		return err
	}
	os.Remove(filepath.Join(inDir, "bundle"))
	if got {
		j.logf("checkout %.12s done in %s (bundle %s, %d haves)", l.Commit, time.Since(t).Round(100*time.Millisecond), api.FormatSize(size), len(haves))
	} else {
		j.logf("checkout %.12s done in %s (commit already on this machine)", l.Commit, time.Since(t).Round(100*time.Millisecond))
	}
	return nil
}

// org is the job's org (DefaultOrg from servers that do not say).
func (j *job) org() string { return cmp.Or(j.l.Org, api.DefaultOrg) }

// volumeName is prefix plus a hash of parts: unambiguous whatever characters the parts hold
// ("a-b"+"c" and "a"+"b-c" differ), and of a fixed length.
func volumeName(prefix string, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return prefix + hex.EncodeToString(sum[:8])
}

// cacheVolume is the volume of the job's cache name. Job and service caches share one namespace
// per project: the same name is the same volume, shared by the project's jobs, or, per job, by
// the job and its services only.
func (j *job) cacheVolume(name string, perJob bool) string {
	if perJob {
		return volumeName("pitlane-cache-", j.org(), j.l.Project, name, j.l.JobID)
	}
	return volumeName("pitlane-cache-", j.org(), j.l.Project, name)
}

// jobCacheSet is every cache the job and its services mount, by name (the server checked that a
// name is per-job everywhere in the job or nowhere).
func jobCacheSet(spec api.JobSpec) map[string]api.Cache {
	set := maps.Clone(spec.Caches)
	if set == nil {
		set = map[string]api.Cache{}
	}
	for _, svc := range spec.Services {
		maps.Copy(set, svc.Caches)
	}
	return set
}

// cacheMounts mounts the caches (name -> path); execute created their volumes.
func (j *job) cacheMounts(caches map[string]api.Cache) []docker.Mount {
	var mounts []docker.Mount
	for _, name := range sortedKeys(caches) {
		c := caches[name]
		mounts = append(mounts, docker.Mount{Type: "volume", Source: j.cacheVolume(name, c.PerJob), Target: c.Path})
	}
	return mounts
}

// startServices creates the job's network, starts each service on it (reachable by its name), and
// waits until every service with a readiness check passes it. A service built from the
// repository gets its image like the job's (ensureBuilt), from the workspace volume wsVol.
func (j *job) startServices(ctx context.Context, network, wsVol string) error {
	a, spec := j.a, j.l.Spec
	if _, err := a.dk.NetworkCreate(ctx, network, j.labels); err != nil {
		return fmt.Errorf("create network %s: %w", network, err)
	}
	// Pull (or build) first, so the services start close together and each readiness timeout
	// measures the service, not the other services' pulls.
	built := map[string]string{} // service -> the tag of its built image
	for _, name := range sortedKeys(spec.Services) {
		svc := spec.Services[name]
		if svc.ImageBuild != nil {
			im, err := j.ensureBuilt(ctx, svc.ImageBuild, wsVol)
			if err != nil {
				return fmt.Errorf("service %s: %w", name, err)
			}
			built[name] = im.Tag
		} else if err := j.ensureImage(ctx, svc.Image); err != nil {
			return fmt.Errorf("service %s: %w", name, err)
		}
	}
	started := map[string]startedService{}
	for _, name := range sortedKeys(spec.Services) {
		svc := spec.Services[name]
		if tag := built[name]; tag != "" {
			svc.Image = tag
		}
		var env []string
		for _, k := range sortedKeys(svc.Env) {
			env = append(env, k+"="+svc.Env[k])
		}
		cost := svc.EffectiveCost()
		mem, err := api.ParseSize(cost.Memory)
		if err != nil {
			return jobFault{fmt.Errorf("service %s: cost.memory: %w", name, err)}
		}
		hard := j.hardMem(mem)
		id, err := a.createContainer(ctx, "pitlane-"+sanitize(j.l.JobID)+"-"+sanitize(name), docker.ContainerConfig{
			Image:  svc.Image,
			Cmd:    svc.Command,
			Env:    env,
			Labels: j.labels,
			HostConfig: docker.HostConfig{NetworkMode: network, Mounts: j.cacheMounts(svc.Caches),
				NanoCPUs: int64(cost.CPUs * 1e9), Memory: hard, MemoryReservation: j.softMem(mem)},
			Networking: &docker.NetworkingConfig{EndpointsConfig: map[string]docker.EndpointSettings{
				network: {Aliases: []string{name}},
			}},
		})
		if err != nil {
			return badRequest(fmt.Errorf("service %s: %w", name, err))
		}
		if err := a.dk.ContainerStart(ctx, id); err != nil {
			return badRequest(fmt.Errorf("service %s: %w", name, err))
		}
		if j.services == nil {
			j.services = map[string]string{}
		}
		j.services[name] = id
		j.limits = append(j.limits, memLimit{who: "service " + name, id: id, hard: hard, declared: mem})
		started[name] = startedService{id: id, at: time.Now()}
		j.logf("service %s up (%s)", name, svc.Image)
	}
	return j.waitReady(ctx, network, started)
}

// softMem is the soft memory reservation of a container whose declared limit is limit: its
// share of the job's scheduling cost (what the server counts the job as holding when it learned
// the job needs less than declared), never above the limit. 0 (none) when the job is scheduled
// at its declared cost.
func (j *job) softMem(limit int64) int64 {
	sc := j.l.SchedCost
	_, declared := j.l.Spec.Total()
	if sc == nil || declared <= 0 || sc.Memory <= 0 || sc.Memory >= declared {
		return 0
	}
	return min(limit, int64(float64(limit)*float64(sc.Memory)/float64(declared)))
}

// hardMem is the hard memory limit of a container whose declared limit is declared: the job's
// scheduling memory times the lease's memory_limit_factor, never above declared. So several jobs
// scheduled by their estimates cannot all burst to their declared memory at once; one that
// needs more is killed and runs again at its declared memory (see oomKilled). It is the job's
// whole scheduling memory, not the container's share of it, so a small service is not killed
// while the job as a whole stays within its estimate. The declared limit when the job is
// scheduled at its declared cost or the factor is 0.
func (j *job) hardMem(declared int64) int64 {
	sc, f := j.l.SchedCost, j.l.MemoryLimitFactor
	if sc == nil || sc.Memory <= 0 || f <= 0 {
		return declared
	}
	return min(declared, int64(float64(sc.Memory)*max(f, 1)))
}

// serviceOOM is the report of a job whose services exited before they were ready because the
// kernel killed one for memory: below its declared limit, the server runs the job again at its
// declared memory (oom), as for a job container killed there; at its declared limit, the job
// ends in error, the reason saying so. nil when no service was killed for memory.
func (j *job) serviceOOM(ctx context.Context, err error) *api.Report {
	var nrs errServices
	if !errors.As(err, &nrs) || ctx.Err() != nil {
		return nil
	}
	// One pass over every container (only services run yet), re-checked for a moment when a
	// service that exited was SIGKILLed.
	code, exited := 0, false
	for _, nr := range nrs {
		if nr.exited {
			if !exited || nr.exitCode == oomExit {
				code = nr.exitCode
			}
			exited = true
		}
	}
	if !exited {
		return nil
	}
	k, ok := j.oomKilled(ctx, code)
	switch {
	case !ok:
		return nil
	case k.hard >= k.declared:
		j.logf("%s: out of memory at %s, its declared limit", k.who, api.FormatMem(k.hard))
		return &api.Report{State: api.StateError, Reason: k.who + " out of memory"}
	}
	j.logf("%s: out of memory at %s; retrying with %s", k.who, api.FormatMem(k.hard), api.FormatMem(k.declared))
	return &api.Report{State: api.StateOOM, Reason: "out of memory"}
}

// oomKilled reports the first of the job's containers (the job container first) the kernel
// killed a process of for memory, if any. The runtime records an OOM kill from an event that can
// arrive just after the container exits, so a SIGKILL exit (137) is checked again for a moment
// before it counts as an ordinary failure.
func (j *job) oomKilled(ctx context.Context, code int) (memLimit, bool) {
	// The job script's own record of an OOM kill in the job container (see jobScript).
	if _, err := os.Stat(filepath.Join(j.dir, "state", "oom")); err == nil && len(j.limits) > 0 && j.limits[0].who == "" {
		return j.limits[0], true
	}
	tries := 1
	if code == oomExit {
		tries = 10
	}
	for i := 0; i < tries; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return memLimit{}, false
			case <-time.After(200 * time.Millisecond):
			}
		}
		for _, k := range j.limits {
			st, err := j.a.dk.ContainerInspectState(ctx, k.id)
			if err != nil {
				if i == 0 {
					j.logf("inspect %s: %v", cmp.Or(k.who, "job container"), err)
				}
				continue
			}
			if st.OOMKilled {
				return k, true
			}
		}
	}
	return memLimit{}, false
}

// cleanup removes everything labelled with this job (containers, network, workspace volume) and
// the job directory. Mirror and cache volumes carry no job label and stay.
func (j *job) cleanup(ctx context.Context) {
	if j.releaseSnaps != nil {
		j.releaseSnaps()
		j.releaseSnaps = nil
	}
	if len(j.persistent) > 0 {
		j.a.touchVolumes(j.persistent...)
	}
	j.a.removeLabelled(ctx, j.sel(), func(map[string]string) bool { return true })
	j.a.removeDir(ctx, j.dir)
}

// captureKillWait is how long runCapture, given up on, waits for the killed container to stop.
const captureKillWait = 10 * time.Second

// runCapture runs a short-lived container to completion and returns its stdout+stderr and exit code.
func (a *Agent) runCapture(ctx context.Context, cfg docker.ContainerConfig) (string, int, error) {
	id, err := a.createContainer(ctx, "", cfg)
	if err != nil {
		return "", -1, err
	}
	bg := context.WithoutCancel(ctx)
	defer func() {
		if ctx.Err() != nil { // given up on: the removal must not hold the caller either
			go a.dk.ContainerRemove(bg, a.owned(), id)
			return
		}
		a.dk.ContainerRemove(bg, a.owned(), id)
	}()
	if err := a.dk.ContainerStart(ctx, id); err != nil {
		return "", -1, err
	}
	type res struct {
		code int
		err  error
	}
	ch := make(chan res, 1)
	go func() { c, err := a.dk.ContainerWait(bg, id); ch <- res{c, err} }()
	var r res
	select {
	case r = <-ch:
	case <-ctx.Done():
		a.dk.ContainerKill(bg, id, "KILL")
		select { // a daemon that hangs does not hold the caller: the removal goes on in the background
		case <-ch:
		case <-time.After(captureKillWait):
		}
		return "", -1, context.Cause(ctx)
	}
	if r.err != nil {
		return "", -1, r.err
	}
	rc, err := a.dk.ContainerLogs(ctx, id, false)
	if err != nil {
		return "", r.code, err
	}
	defer rc.Close()
	var out bytes.Buffer
	if err := docker.Demux(rc, &out, &out); err != nil {
		return out.String(), r.code, err
	}
	return out.String(), r.code, nil
}

var unsafeName = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)

// sanitize makes s usable inside a container, network or volume name.
func sanitize(s string) string {
	s = unsafeName.ReplaceAllString(s, "-")
	if s == "" {
		return "x"
	}
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
