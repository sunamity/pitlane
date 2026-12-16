package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

// The container runtime's health: the agent pings it before each lease poll and in each host
// report. After a failed ping it polls for no jobs (a cheap pause, until a ping passes); only
// failures that last (runtimeSickAfter in a row, or for runtimeSickFor) go into its host reports
// (HostStats.RuntimeError), so one slow ping on a loaded VM does not take the machine off the
// schedule. The first ping that passes clears both.
//
// Where the runtime runs in a VM (Docker Desktop), a ping is not enough: after the host sleeps,
// the VM's file sharing can go stale while the API still answers, and every job then fails on
// its bind mounts ("bind source path does not exist"). So there the check also probes file
// sharing (probeFileSharing): at the first check, every shareProbeEvery, after the machine slept
// (wakeGap), after a job failed that way, and at every check while it fails. A failed probe is
// no slow VM to ride out: it makes the machine unhealthy at once.

const (
	// runtimeCheckTimeout bounds one ping: a runtime that holds it longer does not work. A ping
	// that times out is tried once more before it counts.
	runtimeCheckTimeout = 3 * time.Second
	// healthRetryDefault is how often an agent whose runtime does not answer checks again.
	healthRetryDefault = 5 * time.Second
	// runtimeSickAfter failed checks in a row, or failures for runtimeSickFor, make the machine
	// unhealthy for the server.
	runtimeSickAfter = 3
	runtimeSickFor   = 15 * time.Second

	// shareProbeEvery is how often file sharing is probed while it works, shareProbeTimeout
	// bounds one probe, and a check more than wakeGap after the previous one (wall clock; checks
	// run every api.HostStatsInterval) means the machine slept, so file sharing is probed again.
	shareProbeEvery   = 5 * time.Minute
	shareProbeTimeout = 30 * time.Second
	wakeGap           = 2 * time.Minute
)

// now is the wall clock without its monotonic reading: on macOS that one stops while the
// machine sleeps, which is the gap wakeGap looks for.
func (a *Agent) now() time.Time {
	if a.clock != nil {
		return a.clock()
	}
	return time.Now().Round(0)
}

func (a *Agent) healthRetry() time.Duration {
	if a.healthEvery > 0 {
		return a.healthEvery
	}
	return healthRetryDefault
}

// pingRuntime pings the container runtime, a second time after a ping that timed out.
func (a *Agent) pingRuntime(ctx context.Context) error {
	var err error
	for try := 0; try < 2; try++ {
		cctx, cancel := context.WithTimeout(ctx, runtimeCheckTimeout)
		err = a.dk.Ping(cctx)
		cancel()
		if err == nil || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	return err
}

// checkRuntime pings the container runtime, probes its file sharing when due, and returns why it
// does not work ("" when it does): the agent takes no job while it is not "". It also updates
// what the host reports say (runtimeSick); a change there is logged, and with report the host is
// reported at once, so the server learns it before the next report is due.
func (a *Agent) checkRuntime(ctx context.Context, report bool) string {
	now := a.now()
	a.noteCheck(now)
	err := a.pingRuntime(ctx)
	if err != nil && ctx.Err() != nil { // shutting down: no news
		return a.runtimeError()
	}
	why, definite := runtimeProblem(err), false
	if err == nil {
		why, definite = a.checkFileSharing(ctx, now)
	}
	why, sick, changed := a.noteRuntime(why, definite, now)
	if !changed {
		return why
	}
	if sick != "" {
		a.logf("container runtime: %s; taking no jobs until it works", sick)
	} else {
		a.logf("container runtime works again; taking jobs")
	}
	if report {
		select {
		case a.statsWake <- struct{}{}:
		default:
		}
	}
	return why
}

// noteRuntime records a check's outcome (why: "" for a passed one) at now and returns it, what
// the host reports say from now on, and whether that changed. A definite failure goes into the
// host reports at once, without waiting for failures to last.
func (a *Agent) noteRuntime(why string, definite bool, now time.Time) (string, string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	was := a.runtimeSick
	a.runtimeErr = why
	if why == "" {
		a.runtimeFails, a.runtimeSince, a.runtimeSick = 0, time.Time{}, ""
	} else {
		if a.runtimeFails == 0 {
			a.runtimeSince = now
		}
		a.runtimeFails++
		if definite || a.runtimeFails >= runtimeSickAfter || now.Sub(a.runtimeSince) >= runtimeSickFor {
			a.runtimeSick = why
		} else if a.runtimeSick != "" {
			a.runtimeSick = why // still sick: the latest reason
		}
	}
	return why, a.runtimeSick, (was == "") != (a.runtimeSick == "")
}

// runtimeSickness is what the host reports say about the runtime ("" while it works, or its
// failures have not lasted yet).
func (a *Agent) runtimeSickness() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runtimeSick
}

// runtimeProblem is the reason a failed ping gives, "" for none.
func runtimeProblem(err error) string {
	if err == nil {
		return ""
	}
	return capRuntimeError("Docker not responding: " + err.Error())
}

// shareProblem is the reason a failed file-sharing probe of dir gives, "" for none.
func shareProblem(dir string, err error) string {
	if err == nil {
		return ""
	}
	return capRuntimeError(fmt.Sprintf("Docker cannot see files in %s (file sharing; restart Docker Desktop): %v", dir, err))
}

func capRuntimeError(why string) string {
	if len(why) > api.RuntimeErrorMax {
		why = why[:api.RuntimeErrorMax]
	}
	return why
}

// noteCheck records a runtime check at now. One that comes more than wakeGap after the previous
// one follows a sleep, which can leave the VM's file sharing stale: it is probed again.
func (a *Agent) noteCheck(now time.Time) {
	a.mu.Lock()
	slept := !a.lastCheck.IsZero() && now.Sub(a.lastCheck) > wakeGap
	a.lastCheck = now
	a.mu.Unlock()
	if slept {
		a.shareAgain.Store(true)
	}
}

// checkFileSharing probes file sharing when due (see the top of this file) and returns why it
// fails ("" when it works, or where nothing shares files through a VM), and whether that is
// definite: a container ran and did not see the file (errSharingLost). Any other failure of the
// probe (a slow or briefly failing daemon) counts like a failed ping, so a busy Mac is not made
// unhealthy by one. A check that comes while a probe is under way does not wait for it (host
// reports must not stall): it uses the last outcome.
func (a *Agent) checkFileSharing(ctx context.Context, now time.Time) (string, bool) {
	if a.shareProbe == nil {
		return "", false
	}
	if !a.shareMu.TryLock() {
		a.shareState.Lock()
		defer a.shareState.Unlock()
		return a.shareErr, a.shareDefinite
	}
	defer a.shareMu.Unlock()
	a.shareState.Lock()
	why, definite, at := a.shareErr, a.shareDefinite, a.shareAt
	a.shareState.Unlock()
	again := a.shareAgain.Swap(false)
	if !again && why == "" && !at.IsZero() && now.Sub(at) < shareProbeEvery {
		return "", false
	}
	err := a.shareProbe(ctx)
	if ctx.Err() != nil { // shutting down: no news
		if again {
			a.shareAgain.Store(true)
		}
		return why, definite
	}
	why, definite = shareProblem(a.cfg.WorkDir, err), errors.Is(err, errSharingLost)
	a.shareState.Lock()
	a.shareAt, a.shareErr, a.shareDefinite = now, why, definite
	a.shareState.Unlock()
	return why, definite
}

// sharingLostError marks a probe whose container ran (or was refused its bind mount) but did not
// see the file: file sharing is broken, not just slow. errors.Is(err, errSharingLost) finds it;
// its text is the cause's.
type sharingLostError struct{ error }

func (sharingLostError) Is(target error) bool { return target == errSharingLost }
func (e sharingLostError) Unwrap() error      { return e.error }

var errSharingLost = errors.New("file sharing lost")

// probeFileSharing checks that the runtime sees what the agent writes under its work dir, as jobs
// need for their bind mounts: a helper container reads a fresh file there, mounted read-only.
// With no base image on the runtime yet (it is loaded for the first job) there is nothing to
// probe with; it is never pulled for that.
func (a *Agent) probeFileSharing(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, shareProbeTimeout)
	defer cancel()
	img, err := a.diskImage(ctx)
	if errors.Is(err, errNoBaseImage) {
		return nil
	} else if err != nil {
		return err
	}
	token := NewInstallID()
	dir := filepath.Join(a.cfg.WorkDir, "probe", token)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "probe"), []byte(token), 0o644); err != nil {
		return err
	}
	out, code, err := a.runCapture(ctx, docker.ContainerConfig{
		Image:      img,
		Entrypoint: []string{},
		Cmd:        []string{"cat", "/probe/probe"},
		HostConfig: docker.HostConfig{
			NetworkMode: "none", ReadonlyRootfs: true, Memory: 64 << 20, NanoCPUs: 500_000_000,
			Mounts: []docker.Mount{{Type: "bind", Source: dir, Target: "/probe", ReadOnly: true}},
		},
	})
	switch {
	case err != nil && sharingLost(err.Error(), dir):
		return sharingLostError{err}
	case err != nil:
		return err
	case code != 0 || strings.TrimSpace(out) != token:
		return sharingLostError{fmt.Errorf("a container read %q from a file holding %q (exit %d)", oneLine(out), token, code)}
	}
	return nil
}

// noteInfra has file sharing probed before the next lease poll when an attempt's infrastructure
// error says the runtime did not find a bind mount's source under the work dir.
func (a *Agent) noteInfra(rep *api.Report) {
	if rep.Infra && sharingLost(rep.Reason, a.cfg.WorkDir) {
		a.shareAgain.Store(true)
	}
}

// sharingLost is whether a job's error says the runtime did not find a bind mount's source under
// dir, the work dir: its file sharing may have gone stale.
func sharingLost(msg, dir string) bool {
	if !strings.Contains(msg, "bind source path does not exist") && !strings.Contains(msg, "invalid mount config") {
		return false
	}
	// Docker Desktop names the path as its VM sees it (/host_mnt/Users/…, /run/desktop/mnt/host/c/…).
	dir = filepath.ToSlash(strings.TrimPrefix(dir, filepath.VolumeName(dir)))
	return dir != "" && strings.Contains(filepath.ToSlash(msg), dir)
}

func (a *Agent) runtimeError() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runtimeErr
}

// awaitRuntime waits until the container runtime answers (ping and info), reporting the host as
// unhealthy meanwhile, so a machine whose runtime is down when its agent starts shows why
// instead of vanishing. It returns the runtime's info, or ctx's error once it ends.
func (a *Agent) awaitRuntime(ctx context.Context) (docker.Info, error) {
	var hs *hostSampler
	logged := ""
	for {
		err := a.pingRuntime(ctx)
		var info docker.Info
		if err == nil {
			cctx, cancel := context.WithTimeout(ctx, runtimeCheckTimeout)
			info, err = a.dk.Info(cctx)
			cancel()
		}
		if err == nil {
			if logged != "" {
				a.logf("container runtime answers")
			}
			a.noteRuntime("", false, a.now())
			return info, nil
		}
		if ctx.Err() != nil {
			return docker.Info{}, ctx.Err()
		}
		why := runtimeProblem(err)
		if why != logged {
			a.logf("container runtime: %s; waiting for it (this machine shows as unhealthy meanwhile)", why)
			logged = why
		}
		// Never reached since the start: no slow ping to ride out, so it reports at once (a
		// restart while the runtime is down does not look healthy first).
		_, sick, _ := a.noteRuntime(why, true, a.now())
		if hs == nil {
			hs = newHostSampler()
		}
		h := hs.sample(ctx)
		h.AgentVersion, h.Upgrade, h.RuntimeError = Version, a.upgradeStatus(), sick
		// Best effort: the server may be older, or away too. Its answer still counts: a budget
		// set there, and an upgrade, which may be what brings the runtime back.
		if reply, err := a.mc.Stats(ctx, h); err == nil {
			a.learnBudget(reply.Budget)
			a.learnUpgrade(ctx, reply.Upgrade)
		}
		select {
		case <-ctx.Done():
			return docker.Info{}, ctx.Err()
		case <-time.After(a.healthRetry()):
		}
	}
}
