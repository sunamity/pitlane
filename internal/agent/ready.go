package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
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

// A readiness helper only runs bash, timeout and curl, a few at a time (the tcp helper probes every
// tcp service of the job): small fixed limits, outside the job's cost.
const (
	probeHelperNanoCPUs = 250_000_000 // 0.25 cpus
	probeHelperMemory   = 64 << 20    // 64 MiB
)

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

// check is one service's readiness check, ready to probe.
type check struct {
	name              string
	svc               startedService
	ready             api.Ready // with its defaults
	timeout, interval time.Duration
	container         string                   // where the probe runs
	cmd               func(limit int) []string // the probe for one attempt of at most limit seconds
}

// waitReady waits until every started service that declares a readiness check passes it. TCP
// probes run from one helper container on the job network (so they test the service's name);
// HTTP probes from a helper in the service's network namespace (so localhost is the service);
// command probes are a docker exec in the service container. The first service that runs out of
// time or exits ends the wait; the error names it (the first by name if several end at once), and
// the last log lines of each one that ended go into the job log.
func (j *job) waitReady(ctx context.Context, network string, started map[string]startedService) error {
	a, spec := j.a, j.l.Spec
	bg := context.WithoutCancel(ctx)
	var helpers []string
	defer func() {
		for _, id := range helpers {
			a.dk.ContainerRemove(bg, j.sel(), id)
		}
	}()
	helper := func(networkMode string) (string, error) {
		init := true
		id, err := a.createContainer(ctx, "", docker.ContainerConfig{
			Image:      a.cfg.HelperImage,
			Entrypoint: []string{},
			Cmd:        []string{"sleep", "infinity"},
			Labels:     j.labels,
			HostConfig: docker.HostConfig{NetworkMode: networkMode, Init: &init,
				NanoCPUs: probeHelperNanoCPUs, Memory: probeHelperMemory},
		})
		if err != nil {
			return "", fmt.Errorf("create readiness helper: %w", err)
		}
		helpers = append(helpers, id)
		if err := a.dk.ContainerStart(ctx, id); err != nil {
			return "", fmt.Errorf("start readiness helper: %w", err)
		}
		return id, nil
	}

	var checks []check
	tcpHelper := ""
	for _, name := range sortedKeys(spec.Services) {
		if spec.Services[name].Ready == nil {
			continue
		}
		r := spec.Services[name].Ready.WithDefaults()
		c := check{name: name, svc: started[name], ready: r}
		c.timeout, c.interval = readyDurations(r)
		switch {
		case r.TCP != 0:
			if tcpHelper == "" {
				id, err := helper(network)
				if err != nil {
					return err
				}
				tcpHelper = id
			}
			host, port := name, strconv.Itoa(r.TCP)
			c.container = tcpHelper
			c.cmd = func(limit int) []string {
				return []string{"timeout", strconv.Itoa(limit), "bash", "-c", probeTCP, host, port}
			}
		case r.HTTP != "":
			id, err := helper("container:" + c.svc.id)
			if err != nil {
				if !j.serviceRunning(ctx, c.svc.id) { // its network namespace is gone
					j.serviceLog(bg, name, c.svc.id)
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
			c.container = c.svc.id
			c.cmd = func(int) []string { return r.Command }
		}
		checks = append(checks, c)
	}
	if len(checks) == 0 {
		return nil
	}

	// The first failure stops the other checks.
	wctx, stop := context.WithCancel(ctx)
	defer stop()
	errs := make(chan error, len(checks))
	for _, c := range checks {
		go func() {
			err := j.awaitReady(wctx, c)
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
	slices.SortFunc(notReady, func(x, y *errNotReady) int { return strings.Compare(x.service, y.service) })
	for _, nr := range notReady {
		j.serviceLog(bg, nr.service, started[nr.service].id)
	}
	return notReady[0]
}

// readyDurations parses a check's timeout and interval (validated by the server; the defaults
// otherwise) and holds the interval at api.MinReadyInterval or more.
func readyDurations(r api.Ready) (timeout, interval time.Duration) {
	timeout, err := time.ParseDuration(r.Timeout)
	if err != nil || timeout <= 0 {
		timeout, _ = time.ParseDuration(api.DefaultReadyTimeout)
	}
	interval, err = time.ParseDuration(r.Interval)
	if err != nil {
		interval, _ = time.ParseDuration(api.DefaultReadyInterval)
	}
	return timeout, max(interval, api.MinReadyInterval)
}

// awaitReady probes one service every interval until a probe passes, the service's timeout
// (counted from its start) is over, or the service container has exited.
func (j *job) awaitReady(ctx context.Context, c check) error {
	// One wait per service instead of an inspect after every failed probe; it also ends the
	// pause between probes as soon as the service exits.
	exited := make(chan struct{})
	go func() {
		if _, err := j.a.dk.ContainerWait(ctx, c.svc.id); err == nil {
			close(exited)
		}
	}()
	deadline := c.svc.at.Add(c.timeout)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return &errNotReady{service: c.name, timeout: c.ready.Timeout}
		}
		limit := min(left, maxProbe)
		secs := max(1, int((limit+time.Second-1)/time.Second))
		pctx, cancel := context.WithTimeout(ctx, limit+time.Second) // the helper's own timeout ends it first
		code, err := j.a.dk.ContainerExec(pctx, j.sel(), c.container, c.cmd(secs))
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && code == 0 {
			j.logf("service %s ready in %s", c.name, time.Since(c.svc.at).Round(100*time.Millisecond))
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-exited:
			return &errNotReady{service: c.name, exited: true}
		case <-time.After(min(c.interval, time.Until(deadline))):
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

// checkHelperImage warns, once per agent, when the helper image lacks a program the readiness
// probes run (bash and timeout for tcp, curl for http), e.g. a custom helper_image. It needs the
// image present (it never pulls) and never fails anything.
func (a *Agent) checkHelperImage(ctx context.Context) {
	a.helperChecked.Do(func() {
		img := a.cfg.HelperImage
		// Not cut short by a cancelled job: the check runs once, so it must give an answer.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		out, code, err := a.runCapture(ctx, docker.ContainerConfig{
			Image:      img,
			Entrypoint: []string{},
			Cmd:        []string{"sh", "-c", `for p in bash timeout curl; do command -v "$p" >/dev/null || echo "$p"; done`},
		})
		missing := strings.Fields(out)
		switch {
		case err != nil || code != 0:
			a.logf("warning: cannot check helper image %s for bash, timeout and curl (exit %d, %v): services' tcp and http readiness checks need them",
				img, code, err)
		case len(missing) > 0:
			a.logf("warning: helper image %s lacks %s: services' tcp readiness checks need bash and timeout, http checks need bash and curl",
				img, strings.Join(missing, ", "))
		}
	})
}

// sel selects this job's Docker objects.
func (j *job) sel() docker.Selector { return j.a.owned().With(LabelJob, j.l.JobID) }
