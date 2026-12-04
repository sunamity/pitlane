package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

// Bounds on what a service's log adds to the job log when it is not ready: its last lines, at
// most this many bytes of them, each line cut to lineMax, read within logTimeout.
const (
	serviceLogTail  = 50
	serviceLogBytes = 64 << 10
	serviceLogLine  = 2 << 10
	serviceLogWait  = 10 * time.Second
)

// maxProbe bounds one readiness attempt; the service's timeout bounds them all. A probe that has
// not returned probeGrace after its limit counts as failed, and no new probe of that service
// starts until it returns.
const (
	maxProbe   = 10 * time.Second
	probeGrace = time.Second
)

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
	service  string
	timeout  string // ran out of time: its ready.timeout
	last     string // the last check's result, e.g. "exit 127" or "HTTP 503"
	exited   bool
	exitCode int // the service's exit code, when it exited
}

func (e *errNotReady) Error() string {
	if e.exited {
		return fmt.Sprintf("service %s exited before it was ready (exit %d)", e.service, e.exitCode)
	}
	if e.last == "" {
		return fmt.Sprintf("service %s not ready after %s", e.service, e.timeout)
	}
	return fmt.Sprintf("service %s not ready after %s (last check: %s)", e.service, e.timeout, e.last)
}

// errServices is every service that ended the readiness wait, sorted by name. Its message is the
// first one's.
type errServices []*errNotReady

func (e errServices) Error() string { return e[0].Error() }

func (e errServices) Unwrap() []error {
	errs := make([]error, len(e))
	for i, nr := range e {
		errs[i] = nr
	}
	return errs
}

// The TCP and HTTP probes run in a helper container (it has bash, curl and coreutils). Values
// come in as arguments, never pasted into the scripts. On failure each prints one line saying
// why, which becomes the check's last result.
const (
	// $0 host, $1 port, $2 the attempt's limit in seconds: a TCP connect succeeds.
	probeTCP = `out=$(timeout "$2" bash -c ': </dev/tcp/$0/$1' "$0" "$1" 2>&1) && exit 0
[ $? -eq 124 ] && { echo "no answer from $0:$1 within $2s"; exit 1; }
echo "connect to $0:$1: ${out##*: }"
exit 1`
	// $1 the attempt's limit in seconds, $2 URL: a GET answers 2xx. Redirects are not followed:
	// a 302 is a failed check.
	probeHTTP = `out=$(curl -sS -o /dev/null -w '%{http_code}' --max-time "$1" "$2" 2>&1); rc=$?
if [ $rc -eq 0 ]; then
  case "$out" in 2??) exit 0 ;; esac
  echo "HTTP $out"
  exit 1
fi
echo "${out%%$'\n'*}"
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
	helper            bool                     // the probe runs in a helper and prints why it failed
}

// waitReady waits until every started service that declares a readiness check passes it. TCP
// probes run from one helper container on the job network (so they test the service's name);
// HTTP probes from a helper in the service's network namespace (so localhost is the service);
// command probes are a docker exec in the service container. The first service that runs out of
// time or exits ends the wait; the error (errServices) names every one that ended, the first by
// name first, and the last log lines of each go into the job log.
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
			c.container, c.helper = tcpHelper, true
			c.cmd = func(limit int) []string {
				return []string{"bash", "-c", probeTCP, host, port, strconv.Itoa(limit)}
			}
		case r.HTTP != "":
			id, err := helper("container:" + c.svc.id)
			if err != nil {
				if code, gone := j.serviceExit(ctx, c.svc.id); gone { // its network namespace is gone
					nr := &errNotReady{service: name, exited: true, exitCode: code}
					j.serviceLog(bg, nr, c.svc.id)
					return errServices{nr}
				}
				return fmt.Errorf("service %s: %w", name, err)
			}
			u := r.HTTP
			c.container, c.helper = id, true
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
	var notReady errServices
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
		j.serviceLog(bg, nr, started[nr.service].id)
	}
	return notReady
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

// probeResult is one readiness attempt: passed, or why not.
type probeResult struct {
	ok     bool
	detail string
}

// awaitReady probes one service every interval until a probe passes, the service's timeout
// (counted from its start) is over, or the service container has exited. At most one probe of
// the service runs at a time: one that outlives its attempt counts as failed, and the next starts
// only once it has returned.
func (j *job) awaitReady(ctx context.Context, c check) error {
	exited := j.watchExit(ctx, c.svc.id)
	deadline := c.svc.at.Add(c.timeout)
	var (
		pending chan probeResult // the outstanding probe, if any
		limit   time.Duration    // its limit
		ends    <-chan time.Time // when it counts as failed
		last    string
	)
	// got takes a probe's result; true when the service is ready.
	got := func(r probeResult) bool {
		pending, ends = nil, nil
		if r.ok {
			j.logf("service %s ready in %s", c.name, time.Since(c.svc.at).Round(100*time.Millisecond))
			return true
		}
		last = r.detail
		return false
	}
	for {
		if pending == nil {
			left := time.Until(deadline)
			if left <= 0 {
				return &errNotReady{service: c.name, timeout: c.ready.Timeout, last: last}
			}
			limit = min(left, maxProbe)
			ch := make(chan probeResult, 1)
			go func() { ch <- j.probe(ctx, c, limit) }()
			pending, ends = ch, time.After(limit+probeGrace)
		}
		// The attempt: its result, or its end while it still runs.
		select {
		case r := <-pending:
			if got(r) {
				return nil
			}
		case <-ends:
			ends = nil
			last = fmt.Sprintf("did not finish within %s", limit.Round(time.Second))
		case code := <-exited:
			return &errNotReady{service: c.name, exited: true, exitCode: code}
		case <-ctx.Done():
			return ctx.Err()
		}
		if time.Until(deadline) <= 0 {
			return &errNotReady{service: c.name, timeout: c.ready.Timeout, last: last}
		}
		// The pause before the next attempt; a probe still running may return meanwhile.
		select {
		case r := <-pending:
			if got(r) {
				return nil
			}
			continue
		case <-time.After(min(c.interval, time.Until(deadline))):
		case code := <-exited:
			return &errNotReady{service: c.name, exited: true, exitCode: code}
		case <-ctx.Done():
			return ctx.Err()
		}
		if pending != nil && time.Until(deadline) <= 0 {
			return &errNotReady{service: c.name, timeout: c.ready.Timeout, last: last}
		}
	}
}

// probe runs one readiness attempt of at most limit. It returns when the probe does, however
// long that takes (or ctx ends): an exec cannot be killed, so the caller keeps one at a time.
func (j *job) probe(ctx context.Context, c check, limit time.Duration) probeResult {
	secs := max(1, int((limit+time.Second-1)/time.Second))
	var out *cappedBuffer
	var w io.Writer // a command probe's output is not read
	if c.helper {
		out = &cappedBuffer{max: 4 << 10}
		w = out
	}
	code, err := j.a.dk.ContainerExec(ctx, j.sel(), c.container, c.cmd(secs), w)
	switch {
	case err != nil:
		return probeResult{detail: err.Error()}
	case code == 0:
		return probeResult{ok: true}
	case out != nil:
		if line := lastLine(out.String()); line != "" {
			return probeResult{detail: line}
		}
	}
	return probeResult{detail: fmt.Sprintf("exit %d", code)}
}

// watchExit delivers the service's exit code once it has exited. It waits on the runtime and,
// if that wait fails, polls the container's state every second instead, so an early exit is
// never missed.
func (j *job) watchExit(ctx context.Context, id string) <-chan int {
	exited := make(chan int, 1)
	go func() {
		code, err := j.a.dk.ContainerWait(ctx, id)
		if err == nil {
			exited <- code
			return
		}
		for ctx.Err() == nil {
			if code, gone := j.serviceExit(ctx, id); gone {
				exited <- code
				return
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}()
	return exited
}

// serviceExit reports whether the container has exited (or is gone, exit code -1), and its exit
// code. When it cannot tell, it says no: the readiness timeout still ends the wait.
func (j *job) serviceExit(ctx context.Context, id string) (code int, exited bool) {
	st, err := j.a.dk.ContainerInspectState(ctx, id)
	switch {
	case docker.IsNotFound(err):
		return -1, true
	case err != nil:
		return 0, false
	}
	return st.ExitCode, !st.Running
}

// serviceLog puts why a service ended the readiness wait and the last lines of its log into the
// job log, bounded in bytes, line length and time.
func (j *job) serviceLog(ctx context.Context, nr *errNotReady, id string) {
	ctx, cancel := context.WithTimeout(ctx, serviceLogWait)
	defer cancel()
	rc, err := j.a.dk.ContainerLogTail(ctx, id, serviceLogTail)
	if err != nil {
		j.logf("%s; cannot read its log: %v", nr, err)
		return
	}
	defer rc.Close()
	var out bytes.Buffer
	docker.Demux(io.LimitReader(rc, serviceLogBytes), &out, &out) // what arrived before an error or the limit still shows
	text := strings.TrimRight(out.String(), "\n")
	if text == "" {
		j.logf("%s; it logged nothing", nr)
		return
	}
	j.logf("%s; its last %d log lines:", nr, serviceLogTail)
	for _, line := range strings.Split(text, "\n") {
		if len(line) > serviceLogLine {
			line = strings.ToValidUTF8(line[:serviceLogLine], "") + " …"
		}
		j.logf("  %s", line)
	}
}

// cappedBuffer keeps the first max bytes written to it and discards the rest.
type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// lastLine is the last non-empty line of s, trimmed.
func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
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
