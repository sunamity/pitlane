package agent

import (
	"context"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

// The container runtime's health: the agent pings it before each lease poll and in each host
// report. While it does not answer, the agent polls for no jobs and its host reports say why
// (HostStats.RuntimeError), so the server takes the machine off the schedule; the first ping
// that passes puts it back.

const (
	// runtimeCheckTimeout bounds one ping: a runtime that holds it longer does not work.
	runtimeCheckTimeout = 3 * time.Second
	// healthRetryDefault is how often an agent whose runtime does not answer checks again.
	healthRetryDefault = 5 * time.Second
)

func (a *Agent) healthRetry() time.Duration {
	if a.healthEvery > 0 {
		return a.healthEvery
	}
	return healthRetryDefault
}

// checkRuntime pings the container runtime and records why it does not answer ("" when it
// does), which it returns. A change is logged, and with report the host is reported at once,
// so the server learns it before the next report is due.
func (a *Agent) checkRuntime(ctx context.Context, report bool) string {
	cctx, cancel := context.WithTimeout(ctx, runtimeCheckTimeout)
	err := a.dk.Ping(cctx)
	cancel()
	if err != nil && ctx.Err() != nil { // shutting down: no news
		return a.runtimeError()
	}
	why := runtimeProblem(err)
	a.mu.Lock()
	was := a.runtimeErr
	a.runtimeErr = why
	a.mu.Unlock()
	if (was == "") == (why == "") {
		return why
	}
	if why != "" {
		a.logf("container runtime: %s; taking no jobs until it answers", why)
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
		cctx, cancel := context.WithTimeout(ctx, runtimeCheckTimeout)
		err := a.dk.Ping(cctx)
		var info docker.Info
		if err == nil {
			info, err = a.dk.Info(cctx)
		}
		cancel()
		if err == nil {
			if logged != "" {
				a.logf("container runtime answers")
			}
			a.mu.Lock()
			a.runtimeErr = ""
			a.mu.Unlock()
			return info, nil
		}
		if ctx.Err() != nil {
			return docker.Info{}, ctx.Err()
		}
		why := runtimeProblem(err)
		a.mu.Lock()
		a.runtimeErr = why
		a.mu.Unlock()
		if why != logged {
			a.logf("container runtime: %s; waiting for it (this machine shows as unhealthy meanwhile)", why)
			logged = why
		}
		if hs == nil {
			hs = newHostSampler()
		}
		h := hs.sample(ctx)
		h.AgentVersion, h.RuntimeError = Version, why
		a.mc.Stats(ctx, h) // best effort: the server may be older, or away too
		select {
		case <-ctx.Done():
			return docker.Info{}, ctx.Err()
		case <-time.After(a.healthRetry()):
		}
	}
}
