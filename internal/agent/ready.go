package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

// serviceLogTail is how many lines of a service's log go into the job log when it is not ready.
const serviceLogTail = 50

// maxProbe bounds one readiness attempt; the service's timeout bounds them all.
const maxProbe = 10 * time.Second

// startedService is a running service container and when it started.
type startedService struct {
	id string
	at time.Time
}

// errNotReady is a service that did not pass its readiness check in time, or exited before it
// did. Its message is the job's error reason.
type errNotReady struct {
	service, timeout string
	exited           bool
}

func (e *errNotReady) Error() string {
	if e.exited {
		return fmt.Sprintf("service %s exited before it was ready", e.service)
	}
	return fmt.Sprintf("service %s not ready after %s", e.service, e.timeout)
}

// The TCP and HTTP probes run in a helper container (it has bash, curl and coreutils). Values
// come in as arguments, never pasted into the scripts.
const (
	// $0 host, $1 port: a TCP connect succeeds.
	probeTCP = `</dev/tcp/$0/$1`
	// $1 the attempt's limit in seconds, $2 URL: a GET answers 2xx (redirects are not followed).
	probeHTTP = `code=$(curl -sS -o /dev/null -w '%{http_code}' --max-time "$1" "$2") || exit 1
case "$code" in 2??) exit 0 ;; esac
exit 1`
)

// waitReady waits until every started service that declares a readiness check passes it. TCP
// probes run from one helper container on the job network (so they test the service's name);
// HTTP probes from a helper in the service's network namespace (so localhost is the service);
// command probes are a docker exec in the service container. The first service that runs out of
// time ends the wait: its last log lines go into the job log and the error names it.
func (j *job) waitReady(ctx context.Context, network string, started map[string]startedService) error {
	a, spec := j.a, j.l.Spec
	var names []string
	for _, name := range sortedKeys(spec.Services) {
		if spec.Services[name].Ready != nil {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}

	bg := context.WithoutCancel(ctx)
	var probers []string
	defer func() {
		for _, id := range probers {
			a.dk.ContainerRemove(bg, j.sel(), id)
		}
	}()
	prober := func(networkMode string) (string, error) {
		init := true
		// Created without the job's context: a cancel that cut the request short could leave the
		// daemon to finish the create after cleanup has looked. The id is always recorded.
		id, err := a.createContainer(bg, "", docker.ContainerConfig{
			Image:      a.cfg.HelperImage,
			Entrypoint: []string{},
			Cmd:        []string{"sleep", "infinity"},
			Labels:     j.labels,
			HostConfig: docker.HostConfig{NetworkMode: networkMode, Init: &init},
		})
		if err != nil {
			return "", fmt.Errorf("create readiness helper: %w", err)
		}
		probers = append(probers, id)
		if err := a.dk.ContainerStart(ctx, id); err != nil {
			return "", fmt.Errorf("start readiness helper: %w", err)
		}
		return id, nil
	}

	type check struct {
		name      string
		ready     api.Ready
		container string                   // where the probe runs
		cmd       func(limit int) []string // the probe for one attempt of at most limit seconds
	}
	var checks []check
	tcpProber := ""
	for _, name := range names {
		r := spec.Services[name].Ready.WithDefaults()
		c := check{name: name, ready: r}
		switch {
		case r.TCP != 0:
			if tcpProber == "" {
				id, err := prober(network)
				if err != nil {
					return err
				}
				tcpProber = id
			}
			host, port := name, strconv.Itoa(r.TCP)
			c.container = tcpProber
			c.cmd = func(limit int) []string {
				return []string{"timeout", strconv.Itoa(limit), "bash", "-c", probeTCP, host, port}
			}
		case r.HTTP != "":
			id, err := prober("container:" + started[name].id)
			if err != nil {
				if !j.serviceRunning(ctx, started[name].id) { // its network namespace is gone
					j.serviceLog(bg, name, started[name].id)
					return &errNotReady{service: name, exited: true}
				}
				return fmt.Errorf("service %s: %w", name, err)
			}
			u := r.HTTP
			c.container = id
			c.cmd = func(limit int) []string {
				return []string{"bash", "-c", probeHTTP, "probe", strconv.Itoa(limit), u}
			}
		default:
			c.container = started[name].id
			c.cmd = func(int) []string { return r.Command }
		}
		checks = append(checks, c)
	}

	// The first failure stops the other checks.
	wctx, stop := context.WithCancel(ctx)
	defer stop()
	errs := make(chan error, len(checks))
	for _, c := range checks {
		go func() {
			err := j.awaitReady(wctx, c.name, c.ready, started[c.name], c.container, c.cmd)
			if err != nil {
				stop()
			}
			errs <- err
		}()
	}
	var notReady []*errNotReady
	for range checks {
		var nr *errNotReady
		if err := <-errs; errors.As(err, &nr) {
			notReady = append(notReady, nr)
		}
	}
	if ctx.Err() != nil { // cancelled, stale lease or shutdown: the job's cause decides
		return context.Cause(ctx)
	}
	if len(notReady) == 0 {
		return nil
	}
	first := notReady[0]
	for _, nr := range notReady[1:] {
		if nr.service < first.service {
			first = nr
		}
	}
	for _, nr := range notReady {
		j.serviceLog(bg, nr.service, started[nr.service].id)
	}
	return first
}

// awaitReady probes one service every interval until a probe passes, the service's timeout
// (counted from its start) is over, or the service container has exited.
func (j *job) awaitReady(ctx context.Context, name string, r api.Ready, svc startedService, container string, cmd func(int) []string) error {
	since := svc.at
	timeout, err := time.ParseDuration(r.Timeout)
	if err != nil || timeout <= 0 {
		timeout, _ = time.ParseDuration(api.DefaultReadyTimeout)
	}
	interval, err := time.ParseDuration(r.Interval)
	if err != nil || interval <= 0 {
		interval, _ = time.ParseDuration(api.DefaultReadyInterval)
	}
	deadline := since.Add(timeout)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return &errNotReady{service: name, timeout: r.Timeout}
		}
		limit := min(left, maxProbe)
		secs := max(1, int((limit+time.Second-1)/time.Second))
		pctx, cancel := context.WithTimeout(ctx, limit+time.Second) // the helper's own timeout ends it first
		code, err := j.a.dk.ContainerExec(pctx, j.sel(), container, cmd(secs))
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && code == 0 {
			j.logf("service %s ready in %s", name, time.Since(since).Round(100*time.Millisecond))
			return nil
		}
		if !j.serviceRunning(ctx, svc.id) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &errNotReady{service: name, timeout: r.Timeout, exited: true}
		}
		wait := min(interval, time.Until(deadline))
		if wait > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
	}
}

// serviceLog copies the last lines of a service's log into the job log.
func (j *job) serviceLog(ctx context.Context, name, id string) {
	rc, err := j.a.dk.ContainerLogTail(ctx, id, serviceLogTail)
	if err != nil {
		j.logf("service %s: cannot read its log: %v", name, err)
		return
	}
	defer rc.Close()
	var out bytes.Buffer
	docker.Demux(rc, &out, &out)
	text := strings.TrimRight(out.String(), "\n")
	if text == "" {
		j.logf("service %s logged nothing", name)
		return
	}
	j.logf("service %s, last %d log lines:", name, serviceLogTail)
	for _, line := range strings.Split(text, "\n") {
		j.logf("  %s", line)
	}
}

// serviceRunning reports whether the container is still running. When it cannot tell, it says
// yes: the readiness timeout still ends the wait.
func (j *job) serviceRunning(ctx context.Context, id string) bool {
	cs, err := j.a.dk.ContainerList(ctx, j.sel())
	if err != nil {
		return true
	}
	for _, c := range cs {
		if c.ID == id {
			return c.State == "running"
		}
	}
	return false
}

// sel selects this job's Docker objects.
func (j *job) sel() docker.Selector { return j.a.owned().With(LabelJob, j.l.JobID) }
