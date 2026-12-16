package agent

import (
	"context"
	"errors"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

// The container runtime's health: the agent pings it before each lease poll and in each host
// report. After a failed ping it polls for no jobs (a cheap pause, until a ping passes); only
// failures that last (runtimeSickAfter in a row, or for runtimeSickFor) go into its host reports
// (HostStats.RuntimeError), so one slow ping on a loaded VM does not take the machine off the
// schedule. The first ping that passes clears both.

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
)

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

// checkRuntime pings the container runtime and returns why it does not answer ("" when it
// does): the agent takes no job while it is not "". It also updates what the host reports say
// (runtimeSick); a change there is logged, and with report the host is reported at once, so the
// server learns it before the next report is due.
func (a *Agent) checkRuntime(ctx context.Context, report bool) string {
	err := a.pingRuntime(ctx)
	if err != nil && ctx.Err() != nil { // shutting down: no news
		return a.runtimeError()
	}
	why, sick, changed := a.noteRuntime(runtimeProblem(err), time.Now())
	if !changed {
		return why
	}
	if sick != "" {
		a.logf("container runtime: %s; taking no jobs until it answers", sick)
	} else {
		a.logf("container runtime answers again; taking jobs")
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
// the host reports say from now on, and whether that changed.
func (a *Agent) noteRuntime(why string, now time.Time) (string, string, bool) {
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
		if a.runtimeFails >= runtimeSickAfter || now.Sub(a.runtimeSince) >= runtimeSickFor {
			a.runtimeSick = why
		} else if a.runtimeSick != "" {
			a.runtimeSick = why // still sick: the latest reason
		}
	}
	return why, a.runtimeSick, (was == "") != (a.runtimeSick == "")
}

// markSick makes the host reports say why at once, without waiting for failures to last.
func (a *Agent) markSick(why string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runtimeSick = why
	return why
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
	why := "Docker not responding: " + err.Error()
	if len(why) > api.RuntimeErrorMax {
		why = why[:api.RuntimeErrorMax]
	}
	return why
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
			a.noteRuntime("", time.Now())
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
		a.noteRuntime(why, time.Now())
		sick := a.markSick(why)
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
