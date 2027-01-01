package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/screens"
)

// Screens (docs/screens.md): screens.capture answers from the cache what it can and hands the rest
// to a screens machine as a run, waiting for its report in the same request. Runs live in memory
// only: a run the server forgets (a restart) fails its request, and the caller asks again.
// Pictures are files under <data>/screens/<org>: artifacts/<id>.png, and cache/<key> naming the
// artifact of a cache key, both removed screensRetention after their last use.

const (
	// screensOnline: a screens machine that polled this recently counts as online.
	screensOnline = 60 * time.Second
	// screensWarmAgain: a project's warm-up run is queued again after this long without a warm slot.
	screensWarmAgain   = 3 * time.Minute
	screensWaitDefault = 120 * time.Second
	screensWaitMax     = 600 * time.Second
	screensRetention   = 14 * 24 * time.Hour
	// screensRunGuess is the average run until a project's first runs are measured.
	screensRunGuess = 8 * time.Second
	maxScreenPNG    = 40 << 20
	maxScreensBody  = 48 << 20 // a gzip+base64 patch of up to MaxPatch, and the rest
)

// screensHub is the screens queue: runs wait in pending, first in first out, until a machine
// with a free slot of the project takes one (a machine polls only with a slot free, and gets at
// most one run per poll). A run has its slot to itself until it reports.
type screensHub struct {
	mu       sync.Mutex
	machines map[string]*screensMachine // org/name
	pending  []*screensRun
	runs     map[string]*screensRun
	wake     chan struct{}            // closed when a run is queued
	warming  map[string]time.Time     // org/project -> when its warm-up run was queued
	avg      map[string]time.Duration // org/project -> recent run time (moving average)
	inflight map[string]chan struct{} // org/cache key -> closed once the picture is stored (or not)
}

type screensMachine struct {
	seen     time.Time
	polling  int
	free     int // runs it takes now: from its poll, less what it took, plus what it reported
	warm     map[string]api.ScreensWarm
	postgres bool
}

type screensRun struct {
	id, org  string
	machine  string // set once taken
	work     api.ScreensWork
	pics     map[int][]byte
	done     chan api.ScreensReport // buffered 1
	queued   time.Time
	taken    time.Time
	beat     time.Time // the machine last said it has the run
	deadline time.Time // when its request stops waiting
	reported bool      // its machine reported it: its slot is free, the request stores its pictures
}

// screensSilent: a run whose machine has not reported it for this long (it polls every second
// while it runs) is handed to the next free slot: the machine crashed or lost the network. The
// machine's late uploads are refused (stale_lease). A variable for tests.
var screensSilent = 15 * time.Second

func newScreensHub() *screensHub {
	return &screensHub{machines: map[string]*screensMachine{}, runs: map[string]*screensRun{},
		wake: make(chan struct{}), warming: map[string]time.Time{}, avg: map[string]time.Duration{}, inflight: map[string]chan struct{}{}}
}

func (h *screensHub) machine(org, name string) *screensMachine {
	m := h.machines[org+"/"+name]
	if m == nil {
		m = &screensMachine{warm: map[string]api.ScreensWarm{}}
		h.machines[org+"/"+name] = m
	}
	return m
}

// availability says whether any screens machine of org is online, and whether one has a slot of
// project ready.
func (h *screensHub) availability(org, project string, db bool, now time.Time) (online, warm bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, m := range h.machines {
		if !strings.HasPrefix(key, org+"/") || (m.polling == 0 && now.Sub(m.seen) > screensOnline) || (db && !m.postgres) {
			continue
		}
		online = true
		if m.warm[project].Ready > 0 {
			warm = true
		}
	}
	return online, warm
}

// queueLocked is what a capture of project queued now would wait for.
func (h *screensHub) queueLocked(org, project string, now time.Time) api.ScreensQueue {
	q := api.ScreensQueue{Project: project, AvgRunMs: h.avgLocked(org, project).Milliseconds()}
	for key, m := range h.machines {
		if strings.HasPrefix(key, org+"/") && (m.polling > 0 || now.Sub(m.seen) <= screensOnline) {
			q.Slots += m.warm[project].Ready
		}
	}
	for _, r := range h.runs {
		if r.org != org || r.work.Project != project || r.work.WarmOnly || r.reported {
			continue
		}
		if r.machine != "" {
			q.Running++
		} else {
			q.Queued++
		}
	}
	q.WaitEstimateMs = estimate(q.Running+q.Queued, q.Slots, h.avgLocked(org, project)).Milliseconds()
	return q
}

// estimate is the wait of a run with ahead runs before it on slots slots, each run taking avg:
// nothing while a slot is free, then a run's time for each round of slots ahead of it.
func estimate(ahead, slots int, avg time.Duration) time.Duration {
	if slots <= 0 {
		return time.Duration(ahead+1) * avg
	}
	if ahead < slots {
		return 0
	}
	return time.Duration((ahead-slots)/slots+1) * avg
}

func (h *screensHub) avgLocked(org, project string) time.Duration {
	if a, ok := h.avg[org+"/"+project]; ok {
		return a
	}
	return screensRunGuess
}

// ran records a run's time in its project's average.
func (h *screensHub) ran(org, project string, d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := org + "/" + project
	if a, ok := h.avg[key]; ok {
		h.avg[key] = (a*7 + d*3) / 10
	} else {
		h.avg[key] = d
	}
}

// enqueue queues a run at the end and returns the queue it joined.
func (h *screensHub) enqueue(r *screensRun, now time.Time) api.ScreensQueue {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := h.queueLocked(r.org, r.work.Project, now)
	r.queued = now
	h.runs[r.id] = r
	h.pending = append(h.pending, r)
	h.wakeLocked()
	return q
}

func (h *screensHub) wakeLocked() {
	close(h.wake)
	h.wake = make(chan struct{})
}

// requeueSilent puts r back at the head of the queue when its machine stopped saying it has it.
func (h *screensHub) requeueSilent(r *screensRun, now time.Time) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.machine == "" || now.Sub(r.beat) < screensSilent || h.runs[r.id] != r {
		return "", false
	}
	lost := r.machine
	r.machine, r.pics = "", map[int][]byte{}
	h.pending = append([]*screensRun{r}, h.pending...)
	h.wakeLocked()
	return lost, true
}

// claim marks the cache keys this request will capture. Keys another request captures now come
// back in borrowed, with a channel closed when it is done: the picture is then in the cache, or
// that request failed and this one takes it itself.
func (h *screensHub) claim(org string, keys []string) (release func(), borrowed map[string]chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	borrowed = map[string]chan struct{}{}
	var mine []string
	own := map[string]bool{} // a key twice in one request (a target and its identical baseline) is its own
	for _, k := range keys {
		if own[k] {
			continue
		}
		if ch, ok := h.inflight[org+"/"+k]; ok {
			borrowed[k] = ch
			continue
		}
		h.inflight[org+"/"+k] = make(chan struct{})
		own[k] = true
		mine = append(mine, k)
	}
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, k := range mine {
			close(h.inflight[org+"/"+k])
			delete(h.inflight, org+"/"+k)
		}
	}, borrowed
}

// forget drops a run: its request ended (answered, timed out or gone).
func (h *screensHub) forget(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.runs, id)
	for i, r := range h.pending {
		if r.id == id {
			h.pending = append(h.pending[:i], h.pending[i+1:]...)
			break
		}
	}
}

// take hands a machine with a free slot the first queued run it can do: a warm-up anywhere, a
// capture where the project has a ready slot (and Postgres for db mode). The run's deadline is
// what is left of its request's wait, so the machine gives up when the request does.
// A run taken by a poll that then failed to answer (the machine's connection dropped) is given
// to another slot once the machine has been silent about it for screensSilent.
func (h *screensHub) take(org, name string, now time.Time) (api.ScreensWork, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.machine(org, name)
	if m.free <= 0 {
		return api.ScreensWork{}, false
	}
	for i, r := range h.pending {
		if r.org != org {
			continue
		}
		if !r.work.WarmOnly && (m.warm[r.work.Project].Ready == 0 || (r.work.Mode == api.ScreensDB && !m.postgres)) {
			continue
		}
		h.pending = append(h.pending[:i], h.pending[i+1:]...)
		m.free--
		r.machine, r.taken, r.beat = name, now, now
		if !r.deadline.IsZero() {
			r.work.DeadlineMs = max(r.deadline.Sub(now).Milliseconds(), 1000)
		}
		return r.work, true
	}
	return api.ScreensWork{}, false
}

// leased finds a run taken by this machine.
func (h *screensHub) leased(org, machine, id string) (*screensRun, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.runs[id]
	if r == nil || r.org != org || r.machine != machine {
		return nil, api.E(api.CodeStaleLease, "drop the run", "screens run %s is not this machine's (it ended, it went to another machine, or the server restarted)", id)
	}
	r.beat = time.Now()
	return r, nil
}

func (s *Server) screensDir(org string) string { return filepath.Join(s.opts.DataDir, "screens", org) }

var artifactRE = regexp.MustCompile(`^art_[0-9a-f]{20}$`)

func newArtifactID() string {
	b := make([]byte, 10)
	rand.Read(b)
	return "art_" + hex.EncodeToString(b)
}

// cacheEntry is a cache file: the picture of a key, or (for a diff key) the comparison.
type cacheEntry struct {
	Artifact string   `json:"artifact,omitempty"`
	Width    int      `json:"width,omitempty"`
	Height   int      `json:"height,omitempty"`
	DiffPct  *float64 `json:"diff_pct,omitempty"`
}

func (s *Server) cachePath(org, key string) string {
	return filepath.Join(s.screensDir(org), "cache", strings.TrimPrefix(key, "sha256:"))
}

// cacheGet reads a cache entry whose artifact still exists, and marks both used.
func (s *Server) cacheGet(org, key string) (cacheEntry, bool) {
	p := s.cachePath(org, key)
	b, err := os.ReadFile(p)
	if err != nil {
		return cacheEntry{}, false
	}
	var e cacheEntry
	if json.Unmarshal(b, &e) != nil {
		return cacheEntry{}, false
	}
	now := s.now()
	if e.Artifact != "" {
		ap := s.artifactPath(org, e.Artifact)
		if os.Chtimes(ap, now, now) != nil {
			return cacheEntry{}, false // swept meanwhile
		}
	}
	os.Chtimes(p, now, now)
	return e, true
}

func (s *Server) cachePut(org, key string, e cacheEntry) error {
	return writeScreenFile(s.cachePath(org, key), mustJSON(e))
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func writeScreenFile(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s *Server) artifactPath(org, id string) string {
	return filepath.Join(s.screensDir(org), "artifacts", id+".png")
}

// putArtifact stores a PNG and returns its artifact.
func (s *Server) putArtifact(org, project string, png []byte) (api.ScreenArtifact, error) {
	w, h, err := screens.PNGSize(png)
	if err != nil {
		return api.ScreenArtifact{}, api.E(api.CodeUnsupportedType, "", "not a PNG: %v", err)
	}
	sum := sha256.Sum256(png)
	a := api.ScreenArtifact{ID: newArtifactID(), Project: project, Width: w, Height: h, Size: int64(len(png)),
		SHA256: hex.EncodeToString(sum[:]), CreatedAt: s.now().UTC()}
	if err := writeScreenFile(s.artifactPath(org, a.ID), png); err != nil {
		return api.ScreenArtifact{}, err
	}
	return a, nil
}

// openArtifact opens a stored picture.
func (s *Server) openArtifact(org, id string) (*os.File, int64, error) {
	if !artifactRE.MatchString(id) {
		return nil, 0, api.E(api.CodeNotFound, "", "no artifact %q", id)
	}
	f, err := os.Open(s.artifactPath(org, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, api.E(api.CodeNotFound, "", "no artifact %s (pictures are kept %d days after their last use)", id, int(screensRetention.Hours()/24))
	}
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, st.Size(), nil
}

func (s *Server) artifactsGet(c *call) (any, error) {
	f, size, err := s.openArtifact(c.org(), c.r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c.w.Header().Set("Content-Type", "image/png")
	c.w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	c.w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
	c.w.WriteHeader(http.StatusOK)
	io.Copy(c.w, f)
	return written, nil
}

// sweepScreens removes cache entries and pictures unused since cutoff.
func (s *Server) sweepScreens(cutoff time.Time) (removed int) {
	root := filepath.Join(s.opts.DataDir, "screens")
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.ModTime().Before(cutoff) && os.Remove(p) == nil {
			removed++
		}
		return nil
	})
	return removed
}

// screensTarget is one picture a capture needs: a target (at the patch) or its baseline.
type screensTarget struct {
	t        api.ScreenTarget
	key      string
	baseline bool
	entry    cacheEntry
	cached   bool
	err      string
}

func (s *Server) screensCapture(c *call) (any, error) {
	start := time.Now()
	var req api.ScreensRequest
	if err := decode(c, &req, maxScreensBody); err != nil {
		return nil, err
	}
	ctx, org := c.r.Context(), c.org()
	p, err := s.store.Project(ctx, org, req.Project)
	if err != nil {
		return nil, err
	}
	if p.Spec.Screens == nil {
		return nil, api.E(api.CodeBadRequest, "add a screens block to the project's spec (docs/screens.md)", "project %s has no screens block", p.Name)
	}
	spec := screens.WithDefaults(*p.Spec.Screens)
	if err := validCommit(req.BaseCommit); err != nil {
		return nil, err
	}
	if req.BaselineCommit != "" {
		if err := validCommit(req.BaselineCommit); err != nil {
			return nil, err
		}
	}
	for _, commit := range []string{req.BaseCommit, req.BaselineCommit} {
		if commit == "" {
			continue
		}
		if ok, err := s.relay.Has(ctx, org, p.Name, commit); err != nil {
			return nil, err
		} else if !ok {
			return nil, api.E(api.CodeCommitMissing, "upload it first: git.negotiate + git.upload (pitlane screens does)", "the server lacks commit %s", commit)
		}
	}
	if len(req.Targets) == 0 || len(req.Targets) > screens.MaxTargets {
		return nil, api.E(api.CodeBadRequest, "", "give 1 to %d targets", screens.MaxTargets)
	}
	if len(req.Flow) > screens.MaxFlow {
		return nil, api.E(api.CodeTooLarge, "", "flow is larger than %d KiB", screens.MaxFlow>>10)
	}
	patch, err := screens.DecodePatch(req.Patch)
	if err != nil {
		return nil, api.E(api.CodeBadRequest, "send git diff --binary output, plain or gzip then base64", "%v", err)
	}
	mode, err := screens.ResolveMode(req.Mode, spec, screens.PatchFiles(patch))
	if err != nil {
		return nil, api.E(api.CodeBadRequest, "", "%v", err)
	}
	wait := screensWaitDefault
	if req.WaitS > 0 {
		wait = min(time.Duration(req.WaitS)*time.Second, screensWaitMax)
	}
	s.bg.Add(1)
	go func() { // keeps the commits in the mirror; not on the request's path
		defer s.bg.Done()
		s.relay.Touch(context.WithoutCancel(ctx), org, p.Name, req.BaseCommit, req.BaselineCommit)
	}()

	// The pictures: each target, then each target's baseline.
	var want []*screensTarget
	for i := range req.Targets {
		t := req.Targets[i]
		if err := screens.CheckTarget(&t); err != nil {
			return nil, api.E(api.CodeBadRequest, "", "targets[%d]: %v", i, err)
		}
		if t.Kind == api.ScreenStory && spec.StorybookCmd == "" {
			return nil, api.E(api.CodeBadRequest, "set storybook_cmd in the project's screens block", "targets[%d]: a story, but the project has no storybook_cmd", i)
		}
		want = append(want, &screensTarget{t: t, key: screens.CacheKey(screens.KeyInputs{Project: p.Name, Version: p.Version,
			Target: t, Mode: mode, Flow: req.Flow, BaseCommit: req.BaseCommit, Patch: patch})})
	}
	n := len(want)
	if req.BaselineCommit != "" {
		for i := range n {
			t := want[i].t
			t.ClosureHash = "" // the caller's hash is of its own files, not the baseline's
			want = append(want, &screensTarget{t: t, baseline: true, key: screens.CacheKey(screens.KeyInputs{Project: p.Name, Version: p.Version,
				Target: t, Mode: mode, Flow: req.Flow, BaseCommit: req.BaselineCommit})})
		}
	}
	var missing []*screensTarget
	for _, w := range want {
		if !req.NoCache || w.baseline {
			w.entry, w.cached = s.cacheGet(org, w.key)
		}
		if !w.cached {
			missing = append(missing, w)
		}
	}

	res := api.ScreensResult{RunID: "scr_" + newArtifactID()[4:20], Commit: req.BaseCommit, ModeUsed: mode}
	if len(missing) > 0 {
		db := mode == api.ScreensDB
		online, warm := s.screens.availability(org, p.Name, db, s.now())
		switch {
		case !online && db:
			return nil, api.E(api.CodeNoScreenWorker, "give a screens machine screens_postgres (docs/screens.md), use mode fixtures, or take the screenshots another way",
				"no screens machine with Postgres (db mode) is online")
		case !online:
			return nil, api.E(api.CodeNoScreenWorker, "start a machine with screens_slots (docs/screens.md), or take the screenshots another way",
				"no screens machine is online")
		case !warm:
			s.warmProject(org, p, spec, req.BaseCommit)
			return nil, api.E(api.CodeScreensWarming, "retry in a minute, or take the screenshots another way",
				"no screens machine has project %s warm yet; one is being warmed", p.Name)
		}
		// Pictures another request takes now are waited for, not taken twice; if that request
		// fails they are taken here after all.
		deadline := time.Now().Add(wait)
		mine, borrowed := missing, map[string]chan struct{}{}
		if !req.NoCache {
			keys := make([]string, len(missing))
			for i, w := range missing {
				keys[i] = w.key
			}
			var release func()
			release, borrowed = s.screens.claim(org, keys)
			defer release()
			mine = nil
			for _, w := range missing {
				if _, ok := borrowed[w.key]; !ok {
					mine = append(mine, w)
				}
			}
		}
		if len(mine) > 0 {
			if err := s.captureMissing(ctx, org, p, spec, &res, req, patch, mode, mine, deadline); err != nil {
				return nil, err
			}
		}
		var again []*screensTarget
		for _, w := range missing {
			ch, ok := borrowed[w.key]
			if !ok {
				continue
			}
			select {
			case <-ch:
			case <-time.After(time.Until(deadline)):
				return nil, api.E(api.CodeScreensTimeout, "retry with a larger wait_s", "the same picture, taken for another request, was not done within %s", wait)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if w.entry, w.cached = s.cacheGet(org, w.key); !w.cached {
				again = append(again, w)
			}
		}
		if len(again) > 0 {
			if err := s.captureMissing(ctx, org, p, spec, &res, req, patch, mode, again, deadline); err != nil {
				return nil, err
			}
		}
	}

	base := strings.TrimRight(s.publicURL(c.r), "/")
	artURL := func(id string) string {
		if id == "" {
			return ""
		}
		return base + "/v1/artifacts/" + id
	}
	diffStart := time.Now()
	for i := range n {
		w := want[i]
		sc := api.Screen{Kind: w.t.Kind, Path: w.t.Path, State: w.t.State, Theme: w.t.Theme, Device: w.t.Device,
			Cached: w.cached, CacheKey: w.key, ArtifactID: w.entry.Artifact, ArtifactURL: artURL(w.entry.Artifact),
			Width: w.entry.Width, Height: w.entry.Height}
		if w.err != "" {
			sc.Error = &w.err
		}
		if req.BaselineCommit != "" && w.err == "" {
			b := want[n+i]
			switch {
			case b.err != "":
				msg := "baseline: " + b.err
				sc.Error = &msg
			default:
				sc.BaselineArtifactURL = artURL(b.entry.Artifact)
				pct, diffID, err := s.screenDiff(org, p.Name, b.entry.Artifact, w.entry.Artifact)
				if err != nil {
					msg := "comparing with the baseline: " + err.Error()
					sc.Error = &msg
				} else {
					sc.DiffPct, sc.DiffArtifactURL = &pct, artURL(diffID)
				}
			}
		}
		res.Screens = append(res.Screens, sc)
	}
	res.TimingsMs.DiffAndUpload += time.Since(diffStart).Milliseconds()
	res.ElapsedMs = time.Since(start).Milliseconds()
	return res, nil
}

// captureMissing has a screens machine take the missing pictures and stores them (artifact and
// cache); a picture the machine could not take gets its error.
func (s *Server) captureMissing(ctx context.Context, org string, p api.Project, spec api.ScreensSpec, res *api.ScreensResult,
	req api.ScreensRequest, patch, mode string, missing []*screensTarget, deadline time.Time) error {
	out, err := s.runScreens(ctx, org, p, spec, res.RunID, req, patch, mode, missing, deadline)
	if err != nil {
		return err
	}
	res.Worker = out.machine
	res.QueuePosition, res.WaitEstimateMs, res.QueuedMs = max(res.QueuePosition, out.position), max(res.WaitEstimateMs, out.estimate), res.QueuedMs+out.queued
	t := out.rep.Timings
	res.TimingsMs.PatchSync += t.PatchSync
	res.TimingsMs.Compile += t.Compile
	res.TimingsMs.DataSetup += t.DataSetup
	res.TimingsMs.Capture += t.Capture
	res.TimingsMs.DiffAndUpload += t.DiffAndUpload
	upload := time.Now()
	for i, w := range missing {
		if msg := out.rep.Errors[strconv.Itoa(i)]; msg != "" {
			w.err = msg
			continue
		}
		png := out.pics[i]
		if png == nil {
			w.err = cmp.Or(out.rep.Error, "the screens machine sent no picture")
			continue
		}
		a, err := s.putArtifact(org, p.Name, png)
		if err != nil {
			w.err = err.Error()
			continue
		}
		w.entry = cacheEntry{Artifact: a.ID, Width: a.Width, Height: a.Height}
		if err := s.cachePut(org, w.key, w.entry); err != nil {
			s.log.Warn("screens: caching a picture", "err", err)
		}
	}
	res.TimingsMs.DiffAndUpload += time.Since(upload).Milliseconds()
	return nil
}

// screenDiff compares two stored pictures, cached by the pair.
func (s *Server) screenDiff(org, project, baseID, newID string) (float64, string, error) {
	sum := sha256.Sum256([]byte("diff:" + baseID + ":" + newID))
	key := "diff-" + hex.EncodeToString(sum[:])
	if e, ok := s.cacheGet(org, key); ok && e.DiffPct != nil {
		return *e.DiffPct, e.Artifact, nil
	}
	a, err := os.ReadFile(s.artifactPath(org, baseID))
	if err != nil {
		return 0, "", err
	}
	b, err := os.ReadFile(s.artifactPath(org, newID))
	if err != nil {
		return 0, "", err
	}
	pct, diffPNG, err := screens.Diff(a, b)
	if err != nil {
		return 0, "", err
	}
	e := cacheEntry{DiffPct: &pct}
	if diffPNG != nil {
		art, err := s.putArtifact(org, project, diffPNG)
		if err != nil {
			return 0, "", err
		}
		e.Artifact, e.Width, e.Height = art.ID, art.Width, art.Height
	}
	s.cachePut(org, key, e)
	return pct, e.Artifact, nil
}

// warmProject queues a warm-up of the project at commit, unless one was queued lately.
func (s *Server) warmProject(org string, p api.Project, spec api.ScreensSpec, commit string) {
	h := s.screens
	h.mu.Lock()
	key := org + "/" + p.Name
	if at, ok := h.warming[key]; ok && s.now().Sub(at) < screensWarmAgain {
		h.mu.Unlock()
		return
	}
	h.warming[key] = s.now()
	h.mu.Unlock()
	r := &screensRun{id: "scr_" + newArtifactID()[4:20], org: org, pics: map[int][]byte{}, done: make(chan api.ScreensReport, 1),
		work: api.ScreensWork{Project: p.Name, Version: p.Version, Spec: spec, BaseCommit: commit, Mode: api.ScreensFixtures,
			WarmOnly: true, DeadlineMs: screensWarmAgain.Milliseconds()}}
	r.work.RunID = r.id
	h.enqueue(r, time.Now())
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		t := time.NewTimer(screensWarmAgain)
		defer t.Stop()
		select {
		case <-r.done:
		case <-t.C:
		}
		h.forget(r.id)
	}()
}

type screensOutcome struct {
	rep              api.ScreensReport
	machine          string
	pics             map[int][]byte
	position         int
	estimate, queued int64
}

// runScreens queues the missing pictures as a run and waits until a screens machine reports it,
// or deadline. A run whose machine goes silent goes back to the head of the queue.
func (s *Server) runScreens(ctx context.Context, org string, p api.Project, spec api.ScreensSpec, id string, req api.ScreensRequest,
	patch, mode string, missing []*screensTarget, deadline time.Time) (screensOutcome, error) {
	r := &screensRun{id: id + "-" + newArtifactID()[4:10], org: org, pics: map[int][]byte{}, done: make(chan api.ScreensReport, 1), deadline: deadline,
		work: api.ScreensWork{Project: p.Name, Version: p.Version, Spec: spec, BaseCommit: req.BaseCommit,
			Patch: patch, Mode: mode, Flow: req.Flow, DeadlineMs: time.Until(deadline).Milliseconds()}}
	r.work.RunID = r.id
	for i, w := range missing {
		r.work.Targets = append(r.work.Targets, api.WorkTarget{Index: i, Kind: w.t.Kind, Path: w.t.Path, State: w.t.State,
			Theme: w.t.Theme, Device: w.t.Device, Viewport: *w.t.Viewport, Baseline: w.baseline})
	}
	if req.BaselineCommit != "" {
		r.work.BaselineCommit = req.BaselineCommit
	}
	q := s.screens.enqueue(r, time.Now())
	out := screensOutcome{position: q.Running + q.Queued, estimate: q.WaitEstimateMs}
	defer s.screens.forget(r.id)
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	check := time.NewTicker(time.Second)
	defer check.Stop()
	for {
		select {
		case rep := <-r.done:
			h := s.screens
			h.mu.Lock()
			out.rep, out.machine, out.pics = rep, r.machine, maps.Clone(r.pics)
			out.queued = r.taken.Sub(r.queued).Milliseconds()
			took := time.Since(r.taken)
			h.mu.Unlock()
			if rep.Error == "" {
				h.ran(org, p.Name, took)
			}
			return out, nil
		case <-check.C:
			if lost, ok := s.screens.requeueSilent(r, time.Now()); ok {
				s.log.Warn("screens: a machine went silent during a run; queued it again", "machine", lost, "run", r.id)
			}
		case <-t.C:
			s.screens.mu.Lock()
			taken, pos := r.machine, s.screens.queueLocked(org, p.Name, time.Now())
			s.screens.mu.Unlock()
			if taken == "" {
				return out, api.E(api.CodeScreensTimeout, "retry with a larger wait_s; screens.queue (GET /v1/screens/queue?project=P) shows the queue",
					"no screens machine with a ready slot of %s took the run within %s (%d ahead of it when queued; %d running, %d queued now)",
					p.Name, time.Since(r.queued).Round(time.Second), out.position, pos.Running, pos.Queued-1)
			}
			return out, api.E(api.CodeScreensTimeout, "retry with a larger wait_s, or check "+taken+"'s agent log",
				"screens machine %s did not finish within %s; it stops the run and resets its slot", taken, time.Since(r.queued).Round(time.Second))
		case <-ctx.Done():
			return out, ctx.Err()
		}
	}
}

func (s *Server) screensQueue(c *call) (any, error) {
	name := c.r.URL.Query().Get("project")
	p, err := s.store.Project(c.r.Context(), c.org(), name)
	if err != nil {
		return nil, err
	}
	h := s.screens
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.queueLocked(c.org(), p.Name, time.Now()), nil
}

// machineScreensLease is a screens machine's long poll.
func (s *Server) machineScreensLease(c *call) (any, error) {
	var req api.ScreensLeaseRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	org, name, h := c.org(), c.p.Machine, s.screens
	wait := time.Duration(min(max(req.WaitMs, 0), 60000)) * time.Millisecond
	h.mu.Lock()
	m := h.machine(org, name)
	m.seen, m.postgres, m.free = s.now(), req.Postgres, req.Free
	m.polling++
	now := time.Now()
	for _, id := range req.Running {
		if r := h.runs[id]; r != nil && r.org == org && r.machine == name {
			r.beat = now
		}
	}
	clear(m.warm)
	for _, w := range req.Warm {
		m.warm[w.Project] = w
		if w.Ready > 0 {
			delete(h.warming, org+"/"+w.Project)
		}
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		m.polling--
		m.seen = s.now()
		h.mu.Unlock()
	}()
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		h.mu.Lock()
		wake := h.wake
		h.mu.Unlock()
		if w, ok := h.take(org, name, time.Now()); ok {
			return w, nil
		}
		select {
		case <-wake:
		case <-t.C:
			return nil, nil
		case <-c.r.Context().Done():
			return nil, nil
		}
	}
}

func (s *Server) machineScreensBundle(c *call) (any, error) {
	ctx := c.r.Context()
	r, err := s.screens.leased(c.org(), c.p.Machine, c.r.PathValue("run"))
	if err != nil {
		return nil, err
	}
	commit := c.r.URL.Query().Get("commit")
	ref := "refs/pitlane/screens/base"
	switch commit {
	case "", r.work.BaseCommit:
		commit = r.work.BaseCommit
	case r.work.BaselineCommit:
		ref = "refs/pitlane/screens/baseline"
	default:
		return nil, api.E(api.CodeBadRequest, "", "commit %s is not the run's base or baseline", commit)
	}
	haves := list(c, "have")
	if len(haves) > maxHaves {
		haves = haves[:maxHaves]
	}
	for _, h := range haves {
		if err := validCommit(h); err != nil {
			return nil, err
		}
	}
	release, err := s.gitSlot(ctx, -1)
	if err != nil {
		return nil, err
	}
	b, err := s.relay.Bundle(ctx, c.org(), r.work.Project, commit, ref, haves)
	release()
	if err != nil || b == nil {
		return nil, err
	}
	defer b.Close()
	c.w.Header().Set("Content-Type", "application/x-git-bundle")
	c.w.Header().Set("Content-Length", strconv.FormatInt(b.Size, 10))
	c.w.WriteHeader(http.StatusOK)
	io.Copy(c.w, b)
	return written, nil
}

func (s *Server) machineScreensPut(c *call) (any, error) {
	r, err := s.screens.leased(c.org(), c.p.Machine, c.r.PathValue("run"))
	if err != nil {
		return nil, err
	}
	i, err := strconv.Atoi(c.r.PathValue("index"))
	if err != nil || i < 0 || i >= len(r.work.Targets) {
		return nil, api.E(api.CodeBadRequest, "", "index %q is not a target of the run", c.r.PathValue("index"))
	}
	b, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, maxScreenPNG))
	if err != nil {
		return nil, api.E(api.CodeTooLarge, "", "picture: %v", err)
	}
	if !bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
		return nil, api.E(api.CodeUnsupportedType, "", "the picture is not a PNG")
	}
	s.screens.mu.Lock()
	r.pics[i] = b
	s.screens.mu.Unlock()
	return nil, nil
}

func (s *Server) machineScreensReport(c *call) (any, error) {
	var rep api.ScreensReport
	if err := decode(c, &rep, maxJSON); err != nil {
		return nil, err
	}
	r, err := s.screens.leased(c.org(), c.p.Machine, c.r.PathValue("run"))
	if err != nil {
		return nil, err
	}
	select {
	case r.done <- rep:
	default:
		return nil, api.E(api.CodeConflict, "", "screens run %s was already reported", r.id)
	}
	// The machine's slot is free again (once it reset it, which it does before it takes the
	// next run): its poll going on now may take the next run at once, not at its next poll.
	h := s.screens
	h.mu.Lock()
	r.reported = true
	h.machine(c.org(), c.p.Machine).free++
	h.wakeLocked()
	h.mu.Unlock()
	return nil, nil
}
