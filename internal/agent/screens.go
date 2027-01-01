package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/screens/runner"
)

// startScreens starts taking screens runs (docs/screens.md) beside jobs: a long poll of its own,
// with up to screens_slots runs at once. The returned func stops it and the slots' servers.
func (a *Agent) startScreens(ctx context.Context) (func(), error) {
	r, err := runner.New(runner.Config{Dir: filepath.Join(a.cfg.WorkDir, "screens"), Slots: a.cfg.ScreensSlots,
		Chrome: a.cfg.ScreensChrome, Tabs: a.cfg.ScreensTabs, Postgres: a.cfg.ScreensPostgres, Env: a.cfg.ScreensEnv,
		Logf: a.logf})
	if err != nil {
		return nil, err
	}
	r.DropLeftovers(ctx)
	sctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	specs := &screenSpecs{m: map[string]screenSpec{}}
	// Every slot of each project served before comes up now, not at its first capture.
	for _, k := range r.WarmKnown() {
		specs.m[k.Project] = screenSpec{k.Spec, k.Version}
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		r.Watch(sctx, 15*time.Second, specs.get)
	}()
	go func() {
		defer wg.Done()
		a.pollScreens(sctx, r, specs)
	}()
	a.logf("screens: taking screens runs, %d slots per project", a.cfg.ScreensSlots)
	return func() {
		cancel()
		wg.Wait()
		r.Close()
	}, nil
}

type screenSpec struct {
	spec    api.ScreensSpec
	version int
}

// screenSpecs is the latest spec of each project a run brought (Watch restarts servers with it).
type screenSpecs struct {
	mu sync.Mutex
	m  map[string]screenSpec
}

func (s *screenSpecs) set(w api.ScreensWork) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.m[w.Project]; !ok || w.Version >= cur.version {
		s.m[w.Project] = screenSpec{w.Spec, w.Version}
	}
}

func (s *screenSpecs) get(project string) (api.ScreensSpec, int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, ok := s.m[project]
	return sp.spec, sp.version, ok
}

// pollScreens polls for screens runs all along: with a slot free it may get one; with none the
// poll is the heartbeat of the runs going on (their ids), and tells the server what is warm.
func (a *Agent) pollScreens(ctx context.Context, r *runner.Runner, specs *screenSpecs) {
	var mu sync.Mutex
	running := map[string]context.CancelFunc{}
	var runs sync.WaitGroup
	defer runs.Wait()
	backoff := time.Second
	for ctx.Err() == nil {
		a.mu.Lock()
		paused := a.unavail != nil
		a.mu.Unlock()
		mu.Lock()
		ids := slices.Sorted(maps.Keys(running))
		mu.Unlock()
		free := a.cfg.ScreensSlots - len(ids)
		if paused {
			free = 0 // the owner's availability: finish what runs, take nothing new
		}
		// While a run goes on or a slot warms, what is warm may change (a warm-up ends) and a
		// run's heartbeat is due, so polls are short then.
		wait := leaseWait
		if len(ids) > 0 || paused || r.Warming() {
			wait = time.Second
		}
		warm := r.Warm()
		if paused {
			warm = nil // captures then get screens_warming at once, not a wait in the queue until it resumes
		}
		w, err := a.mc.ScreensLease(ctx, api.ScreensLeaseRequest{Slots: a.cfg.ScreensSlots, WaitMs: wait.Milliseconds(),
			Free: max(free, 0), Running: ids, Warm: warm, Postgres: r.Postgres()})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if isCode(err, api.CodeNotFound) {
				a.logf("screens: the server does not take screens runs (older release); stopping")
				return
			}
			a.logf("screens: lease: %v", err)
			sleepCtx(ctx, backoff)
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
		if w == nil {
			continue
		}
		specs.set(*w)
		rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		mu.Lock()
		running[w.RunID] = cancel
		mu.Unlock()
		runs.Add(1)
		go func() {
			defer runs.Done()
			defer func() {
				mu.Lock()
				delete(running, w.RunID)
				mu.Unlock()
				cancel()
			}()
			start := time.Now()
			// The server dropping the run (its request gave up, or it went to another machine)
			// stops it at the next call.
			r.Run(rctx, screensServer{mc: a.mc, stale: cancel}, *w)
			what := fmt.Sprintf("%d pictures", len(w.Targets))
			if w.WarmOnly {
				what = "warm-up"
			}
			a.logf("screens: run %s (%s, %s) done in %s", w.RunID, w.Project, what, time.Since(start).Round(time.Millisecond))
		}()
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// screensServer is the runner's view of the server, for one run: stale cancels the run when
// the server says it is no longer this machine's.
type screensServer struct {
	mc    *machineClient
	stale context.CancelFunc
}

func (s screensServer) check(err error) error {
	if isCode(err, api.CodeStaleLease) {
		s.stale()
	}
	return err
}

func (s screensServer) Bundle(ctx context.Context, runID, commit string, haves []string, w io.Writer) (bool, error) {
	ok, err := s.mc.ScreensBundle(ctx, runID, commit, haves, w)
	return ok, s.check(err)
}

func (s screensServer) Put(ctx context.Context, runID string, index int, png []byte) error {
	return s.check(s.mc.ScreensPut(ctx, runID, index, png))
}

func (s screensServer) Report(ctx context.Context, runID string, rep api.ScreensReport) error {
	return s.mc.postJSON(ctx, screensPath(runID, "report"), nil, rep, 60*time.Second)
}

func screensPath(runID, leaf string) string {
	return "/v1/machine/screens/" + url.PathEscape(runID) + "/" + leaf
}

// ScreensLease long-polls for a screens run; nil when none came.
func (c *machineClient) ScreensLease(ctx context.Context, req api.ScreensLeaseRequest) (*api.ScreensWork, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(req.WaitMs)*time.Millisecond+30*time.Second)
	defer cancel()
	resp, err := c.do(ctx, "POST", "/v1/machine/screens/lease", nil, bytes.NewReader(b), "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	var w api.ScreensWork
	if err := json.NewDecoder(resp.Body).Decode(&w); err != nil {
		return nil, fmt.Errorf("decode screens run: %w", err)
	}
	if w.RunID == "" || w.Project == "" {
		return nil, fmt.Errorf("screens run without run_id or project")
	}
	return &w, nil
}

// ScreensBundle writes the bundle of a run's commit without haves to w; false on a 204.
func (c *machineClient) ScreensBundle(ctx context.Context, runID, commit string, haves []string, w io.Writer) (bool, error) {
	q := url.Values{"commit": {commit}}
	if len(haves) > 0 {
		q.Set("have", strings.Join(haves, ","))
	}
	resp, err := c.do(ctx, "GET", screensPath(runID, "bundle"), q, nil, "")
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return false, nil
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		return false, fmt.Errorf("download bundle: %w", err)
	}
	return true, nil
}

// ScreensPut uploads one picture of a run.
func (c *machineClient) ScreensPut(ctx context.Context, runID string, index int, png []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := c.do(ctx, "PUT", screensPath(runID, "screens/"+strconv.Itoa(index)), nil, bytes.NewReader(png), "image/png")
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}
