// Package runner is the screens machine's side of screens.capture: warm slots per project (a git
// worktree each, with its dependencies installed and its dev server running), a patch applied
// to a slot and taken off again, and the pictures taken by one headless Chrome with a pool of
// warm tabs. The agent feeds it runs (api.ScreensWork) and the server connection (Server).
package runner

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/screens"
	"github.com/sunamity/pitlane/internal/screens/cdp"
)

// Server is what a run needs of the server.
type Server interface {
	// Bundle writes the git bundle of one of the run's commits without haves to w; false when
	// nothing is missing.
	Bundle(ctx context.Context, runID, commit string, haves []string, w io.Writer) (bool, error)
	Put(ctx context.Context, runID string, index int, png []byte) error
	Report(ctx context.Context, runID string, rep api.ScreensReport) error
}

// Config configures a Runner.
type Config struct {
	Dir      string // everything the runner keeps: mirrors, slots, the browser profile
	Slots    int    // warm slots per project
	Chrome   string // the browser binary ("" : cdp.FindChrome)
	Tabs     int    // warm browser tabs, the captures that run at once (default 4)
	Postgres string // the DSN of the Postgres db mode uses ("" : no db mode)
	// Env is added to every command's environment (e.g. PATH with the project's tools).
	Env    map[string]string
	Logf   func(format string, args ...any)
	Health time.Duration // how long a dev server may take to answer (default 3 min)
}

// Runner keeps the warm slots and the browser.
type Runner struct {
	cfg Config

	mu       sync.Mutex
	projects map[string]*project

	bmu     sync.Mutex
	browser *cdp.Browser
	pool    *cdp.Pool

	unlock func()
}

// New makes a runner; slots and the browser start when first needed.
func New(cfg Config) (*Runner, error) {
	if cfg.Slots <= 0 {
		return nil, errors.New("screens: slots must be at least 1")
	}
	if cfg.Tabs <= 0 {
		cfg.Tabs = 4
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.Health == 0 {
		cfg.Health = 3 * time.Minute
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil, errors.New("screens: git is not installed (slots are git worktrees)")
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	unlock, err := screens.LockDir(cfg.Dir)
	if err != nil {
		return nil, fmt.Errorf("screens: another agent uses %s: %w", cfg.Dir, err)
	}
	r := &Runner{cfg: cfg, projects: map[string]*project{}, unlock: unlock}
	r.recoverSlots()
	return r, nil
}

type project struct {
	name   string
	mirror string     // bare repository the slots are worktrees of
	fetch  sync.Mutex // one fetch at a time
	slots  []*slot
}

type slot struct {
	project *project
	index   int
	dir     string
	lock    chan struct{} // held during a run (buffered 1)

	// Guarded by lock.
	commit    string   // checked out, clean
	patched   []string // files the last patch touched (removed at reset when untracked)
	installed string   // hash of the install_on files the last install ran for
	dev       *server
	story     *server
	version   int    // the spec version the servers run with
	mode      string // the mode the dev server runs in
}

// server is a dev or story server of a slot.
type server struct {
	cmd    *exec.Cmd
	port   int
	exited chan struct{}
	log    string
	stamp  procStamp
}

func (s *server) alive() bool {
	if s == nil {
		return false
	}
	select {
	case <-s.exited:
		return false
	default:
		return true
	}
}

func (s *server) stop() {
	if s == nil || s.cmd == nil {
		return
	}
	screens.KillProcessGroup(s.cmd)
	select {
	case <-s.exited:
	case <-time.After(10 * time.Second):
	}
}

func (r *Runner) project(name string) *project {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.projects[name]
	if p == nil {
		root := filepath.Join(r.cfg.Dir, "projects", name)
		p = &project{name: name, mirror: filepath.Join(root, "mirror.git")}
		for i := range r.cfg.Slots {
			s := &slot{project: p, index: i, dir: filepath.Join(root, "slot-"+strconv.Itoa(i)), lock: make(chan struct{}, 1)}
			s.loadPatched() // an earlier runner's patch, undone at the first checkout
			p.slots = append(p.slots, s)
		}
		r.projects[name] = p
	}
	return p
}

// Warm says, per project, how many slots have a dev server up and how many of those run now.
func (r *Runner) Warm() []api.ScreensWarm {
	r.mu.Lock()
	ps := slices.Collect(maps.Values(r.projects))
	r.mu.Unlock()
	var out []api.ScreensWarm
	for _, p := range ps {
		w := api.ScreensWarm{Project: p.name}
		for _, s := range p.slots {
			select {
			case s.lock <- struct{}{}:
				if s.dev.alive() {
					w.Ready++
				}
				<-s.lock
			default:
				w.Ready++ // capturing (or warming): it is, or soon will be, up
				w.Busy++
			}
		}
		if w.Ready > 0 {
			out = append(out, w)
		}
	}
	slices.SortFunc(out, func(a, b api.ScreensWarm) int { return strings.Compare(a.Project, b.Project) })
	return out
}

// Postgres reports whether db mode is possible here.
func (r *Runner) Postgres() bool { return r.cfg.Postgres != "" }

// Close stops every server and the browser.
func (r *Runner) Close() {
	r.mu.Lock()
	ps := slices.Collect(maps.Values(r.projects))
	r.mu.Unlock()
	for _, p := range ps {
		for _, s := range p.slots {
			s.lock <- struct{}{}
			s.dev.stop()
			s.story.stop()
			s.dev, s.story = nil, nil
			<-s.lock
		}
	}
	r.bmu.Lock()
	defer r.bmu.Unlock()
	if r.pool != nil {
		r.pool.Close()
	}
	if r.browser != nil {
		r.browser.Close()
	}
	r.pool, r.browser = nil, nil
	if r.unlock != nil {
		r.unlock()
		r.unlock = nil
	}
}

// Watch restarts the dev servers of idle slots that exited, every interval, until ctx ends.
func (r *Runner) Watch(ctx context.Context, every time.Duration, spec func(project string) (api.ScreensSpec, int, bool)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		r.mu.Lock()
		ps := slices.Collect(maps.Values(r.projects))
		r.mu.Unlock()
		for _, p := range ps {
			sp, version, ok := spec(p.name)
			if !ok {
				continue
			}
			for _, s := range p.slots {
				select {
				case s.lock <- struct{}{}:
				default:
					continue
				}
				if s.dev != nil && !s.dev.alive() && s.commit != "" {
					r.cfg.Logf("screens: %s slot %d: the dev server exited; starting it again", p.name, s.index)
					if err := r.ensureDev(ctx, s, sp, version, s.mode); err != nil {
						r.cfg.Logf("screens: %s slot %d: %v", p.name, s.index, err)
					}
				}
				<-s.lock
			}
		}
	}
}

// Run does one run and reports it. It returns once the report is sent; the slot is reset after.
func (r *Runner) Run(ctx context.Context, srv Server, w api.ScreensWork) {
	// The run ends when its request stops waiting (the server sets the deadline when the machine
	// takes the run): the pictures are stopped, their browser contexts closed, the slot reset.
	deadline := time.Duration(max(w.DeadlineMs, 1000)) * time.Millisecond
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	spec := screens.WithDefaults(w.Spec)
	p := r.project(w.Project)
	if w.WarmOnly {
		r.warm(ctx, srv, p, spec, w)
		return
	}
	s, err := r.acquire(ctx, p, w.Mode, w.BaseCommit)
	if err != nil {
		srv.Report(context.WithoutCancel(ctx), w.RunID, api.ScreensReport{Error: err.Error()})
		return
	}
	var rep api.ScreensReport
	pics, err := r.capture(ctx, srv, s, spec, w, &rep)
	if err != nil {
		rep.Error = err.Error()
	}
	up := time.Now()
	r.upload(ctx, srv, w, pics, &rep)
	rep.Timings.DiffAndUpload = time.Since(up).Milliseconds()
	if err := srv.Report(context.WithoutCancel(ctx), w.RunID, rep); err != nil {
		r.cfg.Logf("screens: reporting run %s: %v", w.RunID, err)
	}
	// Off the request's path, still holding the slot: back to the base commit, clean and checked,
	// or recycled, before the next run gets it.
	r.finish(s, srv, spec, w)
	<-s.lock
}

// warm brings every slot of the project up at the run's commit, one after another.
func (r *Runner) warm(ctx context.Context, srv Server, p *project, spec api.ScreensSpec, w api.ScreensWork) {
	var errs []string
	for _, s := range p.slots {
		select {
		case s.lock <- struct{}{}:
		default:
			continue // in use: it is warm
		}
		_, err := r.prepare(ctx, srv, s, spec, w, w.BaseCommit, "", w.Mode)
		if err == nil {
			r.prime(ctx, s, spec)
		}
		<-s.lock
		if err != nil {
			errs = append(errs, fmt.Sprintf("slot %d: %v", s.index, err))
			r.cfg.Logf("screens: warming %s slot %d: %v", p.name, s.index, err)
			break
		}
		r.cfg.Logf("screens: %s slot %d warm at %.12s", p.name, s.index, w.BaseCommit)
	}
	if _, err := r.tabs(ctx); err != nil {
		errs = append(errs, err.Error())
	}
	srv.Report(context.WithoutCancel(ctx), w.RunID, api.ScreensReport{Error: strings.Join(errs, "; ")})
}

// prime opens the app's root page once, so the dev server has transformed the app before the
// first capture needs it (Vite transforms modules on first request).
func (r *Runner) prime(ctx context.Context, s *slot, spec api.ScreensSpec) {
	pool, err := r.tabs(ctx)
	if err != nil {
		return
	}
	tab, err := pool.Get(ctx)
	if err != nil {
		return
	}
	defer pool.Put(tab)
	start := time.Now()
	base := "http://127.0.0.1:" + strconv.Itoa(s.dev.port)
	vars := screens.Vars{State: "default", Theme: api.ThemeLight}
	u := screens.PageURL(base, spec, api.WorkTarget{Kind: api.ScreenRoute, Path: "/"}, vars)
	if _, _, err := tab.Capture(ctx, cdp.Shot{URL: u, Width: 1440, Height: 960, Headers: screens.Headers(spec, vars)}); err != nil {
		r.cfg.Logf("screens: %s slot %d: priming /: %v", s.project.name, s.index, err)
		return
	}
	r.cfg.Logf("screens: %s slot %d: primed / in %s", s.project.name, s.index, time.Since(start).Round(100*time.Millisecond))
}

// acquire takes a free slot, the best first: up in the run's mode at its base commit, then up in
// its mode, then up, then any. It waits while every slot is busy.
func (r *Runner) acquire(ctx context.Context, p *project, mode, commit string) (*slot, error) {
	for {
		var free []*slot
		for _, s := range p.slots {
			select {
			case s.lock <- struct{}{}:
				free = append(free, s)
			default:
			}
		}
		if len(free) > 0 {
			score := func(s *slot) int {
				n := 0
				if s.dev.alive() {
					n += 4
					if s.mode == mode {
						n += 2
					}
					if s.commit == commit {
						n++
					}
				}
				return n
			}
			best := slices.MaxFunc(free, func(a, b *slot) int { return cmp.Compare(score(a), score(b)) })
			for _, s := range free {
				if s != best {
					<-s.lock
				}
			}
			return best, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("every slot of %s stayed busy: %w", p.name, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// capture takes the run's pictures on s (which it holds).
func (r *Runner) capture(ctx context.Context, srv Server, s *slot, spec api.ScreensSpec, w api.ScreensWork, rep *api.ScreensReport) (map[int][]byte, error) {
	pics := map[int][]byte{}
	var now, base []api.WorkTarget
	for _, t := range w.Targets {
		if t.Baseline {
			base = append(base, t)
		} else {
			now = append(now, t)
		}
	}
	db := ""
	if w.Mode == api.ScreensDB {
		start := time.Now()
		var err error
		if db, err = r.createDB(ctx, spec, w.RunID); err != nil {
			return nil, err
		}
		defer r.dropDB(context.WithoutCancel(ctx), db)
		rep.Timings.DataSetup = time.Since(start).Milliseconds()
	}
	for _, pass := range []struct {
		targets []api.WorkTarget
		commit  string
		patch   string
	}{{now, w.BaseCommit, w.Patch}, {base, w.BaselineCommit, ""}} {
		if len(pass.targets) == 0 {
			continue
		}
		start := time.Now()
		compile, err := r.prepare(ctx, srv, s, spec, w, pass.commit, pass.patch, w.Mode)
		rep.Timings.Compile += compile.Milliseconds()
		rep.Timings.PatchSync += (time.Since(start) - compile).Milliseconds()
		if err != nil {
			return pics, err
		}
		r.shoot(ctx, s, spec, w, pass.targets, db, pics, rep)
	}
	return pics, nil
}

// prepare brings s to commit plus patch with its servers up in mode; its timings go to the
// caller's patch_sync, except installing and starting servers (compile).
func (r *Runner) prepare(ctx context.Context, srv Server, s *slot, spec api.ScreensSpec, w api.ScreensWork, commit, patch, mode string) (compile time.Duration, err error) {
	if err := r.ensureCommit(ctx, srv, s.project, w.RunID, commit); err != nil {
		return 0, err
	}
	changed, err := r.checkout(ctx, s, commit, patch)
	if err != nil {
		return 0, err
	}
	start := time.Now()
	err = r.ensureDev(ctx, s, spec, w.Version, mode)
	compile = time.Since(start)
	if err != nil {
		return compile, err
	}
	if changed && spec.SettleMs > 0 {
		time.Sleep(time.Duration(spec.SettleMs) * time.Millisecond) // the dev server's watcher sees the files
	}
	return compile, nil
}

// ensureCommit fetches commit into the project's mirror unless it has it.
func (r *Runner) ensureCommit(ctx context.Context, srv Server, p *project, runID, commit string) error {
	p.fetch.Lock()
	defer p.fetch.Unlock()
	if _, err := os.Stat(filepath.Join(p.mirror, "HEAD")); err != nil {
		if err := os.MkdirAll(p.mirror, 0o700); err != nil {
			return err
		}
		if _, err := git(ctx, p.mirror, nil, "init", "--bare", "-q"); err != nil {
			return err
		}
	}
	if _, err := git(ctx, p.mirror, nil, "cat-file", "-e", commit+"^{commit}"); err == nil {
		return nil
	}
	haves, _ := git(ctx, p.mirror, nil, "for-each-ref", "--format=%(objectname)", "--count=64", "--sort=-committerdate", "refs/pitlane/")
	f, err := os.CreateTemp(filepath.Dir(p.mirror), "bundle-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	got, err := srv.Bundle(ctx, runID, commit, strings.Fields(haves), f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("fetching commit %.12s: %w", commit, err)
	}
	if got {
		if _, err := git(ctx, p.mirror, nil, "fetch", "-q", f.Name(), "+refs/pitlane/screens/*:refs/pitlane/tmp/*"); err != nil {
			return err
		}
	}
	if _, err := git(ctx, p.mirror, nil, "update-ref", "refs/pitlane/c/"+commit, commit); err != nil {
		return fmt.Errorf("commit %.12s is not in the bundle: %w", commit, err)
	}
	return nil
}

// checkout brings s's worktree to commit, clean, with patch applied, and says whether any file
// changed.
func (r *Runner) checkout(ctx context.Context, s *slot, commit, patch string) (bool, error) {
	if _, err := os.Stat(filepath.Join(s.dir, ".git")); err != nil {
		os.RemoveAll(s.dir)
		if _, err := git(ctx, s.project.mirror, nil, "worktree", "prune"); err != nil {
			return false, err
		}
		if _, err := git(ctx, s.project.mirror, nil, "worktree", "add", "-q", "--detach", "-f", s.dir, commit); err != nil {
			return false, err
		}
		s.commit, s.patched = commit, nil
	}
	changed := false
	if s.commit != commit || len(s.patched) > 0 {
		if err := r.reset(ctx, s, commit); err != nil {
			return false, err
		}
		changed = true
	}
	if patch != "" {
		s.patched = screens.PatchFiles(patch)
		s.saveState() // before the files change: an agent that dies now leaves a note to undo them
		if _, err := git(ctx, s.dir, strings.NewReader(patch), "apply", "--binary", "--whitespace=nowarn", "-"); err != nil {
			r.reset(ctx, s, commit)
			return false, fmt.Errorf("the patch does not apply to %.12s: %w", commit, err)
		}
		changed = true
	}
	return changed, nil
}

// reset puts s back at commit without local changes, keeping ignored files (dependencies and
// the dev server's caches) except those a patch added.
func (r *Runner) reset(ctx context.Context, s *slot, commit string) error {
	if s.commit == commit && len(s.patched) == 0 {
		return nil
	}
	if _, err := git(ctx, s.dir, nil, "reset", "-q", "--hard", commit); err != nil {
		return err
	}
	if _, err := git(ctx, s.dir, nil, "clean", "-q", "-fd"); err != nil {
		return err
	}
	for _, f := range s.patched {
		// A file the patch created that .gitignore hides survives clean -fd.
		if _, err := git(ctx, s.dir, nil, "ls-files", "--error-unmatch", "--", f); err != nil {
			os.Remove(filepath.Join(s.dir, filepath.FromSlash(f)))
		}
	}
	s.commit, s.patched = commit, nil
	s.saveState()
	return nil
}

// installHash hashes the install_on files as the worktree has them.
func installHash(dir string, spec api.ScreensSpec) string {
	h := sha256.New()
	for _, f := range spec.InstallOn {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil {
			fmt.Fprintf(h, "%s:-;", f)
			continue
		}
		sum := sha256.Sum256(b)
		fmt.Fprintf(h, "%s:%x;", f, sum)
	}
	fmt.Fprintf(h, "cmd:%s", spec.InstallCmd)
	return hex.EncodeToString(h.Sum(nil))
}

// ensureDev installs when the install_on files changed and starts the dev server when it is not
// up in mode with this spec version.
func (r *Runner) ensureDev(ctx context.Context, s *slot, spec api.ScreensSpec, version int, mode string) error {
	web := filepath.Join(s.dir, filepath.FromSlash(spec.WebDir))
	restart := !s.dev.alive() || s.version != version || s.mode != mode
	if h := installHash(s.dir, spec); h != s.installed {
		if spec.InstallCmd != "" {
			start := time.Now()
			s.dev.stop()
			s.story.stop()
			s.dev, s.story = nil, nil
			if out, err := r.run(ctx, web, r.env(spec, mode, 0), spec.InstallCmd); err != nil {
				return fmt.Errorf("install_cmd: %w\n%s", err, tailOf(out, 20))
			}
			r.cfg.Logf("screens: %s slot %d: installed in %s", s.project.name, s.index, time.Since(start).Round(100*time.Millisecond))
			h = installHash(s.dir, spec) // an install may write its lockfile
		}
		s.installed = h
		restart = true
	}
	if !restart {
		return nil
	}
	s.dev.stop()
	s.story.stop()
	s.dev, s.story = nil, nil
	dev, err := r.start(ctx, s, web, spec.DevCmd, r.env(spec, mode, 0), spec.HealthPath, "dev")
	if err != nil {
		return err
	}
	s.dev, s.version, s.mode = dev, version, mode
	s.saveState()
	return nil
}

// ensureStory starts the story server when it is not up.
func (r *Runner) ensureStory(ctx context.Context, s *slot, spec api.ScreensSpec, mode string) error {
	if s.story.alive() {
		return nil
	}
	web := filepath.Join(s.dir, filepath.FromSlash(spec.WebDir))
	st, err := r.start(ctx, s, web, spec.StorybookCmd, r.env(spec, mode, 0), "/", "story")
	if err != nil {
		return err
	}
	s.story = st
	s.saveState()
	return nil
}

// env is a command's environment: a few of the agent's variables (never its token or runtime),
// the runner's, the spec's, the mode's and PORT.
func (r *Runner) env(spec api.ScreensSpec, mode string, port int) []string {
	env := map[string]string{}
	for _, k := range []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "TZ", "TMPDIR", "TERM"} {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	maps.Copy(env, r.cfg.Env)
	maps.Copy(env, spec.Env)
	if mode == api.ScreensFixtures {
		maps.Copy(env, spec.FixtureEnv)
	}
	if mode == api.ScreensDB {
		env["PITLANE_SCREENS_POSTGRES"] = r.cfg.Postgres
	}
	env["PITLANE_SCREENS"] = "1"
	env["PITLANE_SCREENS_MODE"] = mode
	if port > 0 {
		env["PORT"] = strconv.Itoa(port)
	}
	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out
}

func (r *Runner) run(ctx context.Context, dir string, env []string, command string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir, cmd.Env = dir, env
	screens.SetProcessGroup(cmd)
	cmd.Cancel = func() error { screens.KillProcessGroup(cmd); return nil }
	return cmd.CombinedOutput()
}

// start runs a server command with a free port and waits until health answers below 500.
func (r *Runner) start(ctx context.Context, s *slot, dir, command string, env []string, health, what string) (*server, error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(filepath.Dir(s.dir), fmt.Sprintf("slot-%d-%s.log", s.index, what))
	logf, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("/bin/sh", "-c", strings.ReplaceAll(command, "{port}", strconv.Itoa(port)))
	cmd.Dir = dir
	cmd.Env = append(env, "PORT="+strconv.Itoa(port))
	cmd.Stdout, cmd.Stderr = logf, logf
	screens.SetProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		logf.Close()
		return nil, fmt.Errorf("starting the %s server: %w", what, err)
	}
	sv := &server{cmd: cmd, port: port, exited: make(chan struct{}), log: logPath, stamp: procStamp{PID: cmd.Process.Pid, Start: processStart(cmd.Process.Pid)}}
	go func() {
		cmd.Wait()
		logf.Close()
		close(sv.exited)
	}()
	start := time.Now()
	url := "http://127.0.0.1:" + strconv.Itoa(port) + health
	hc := &http.Client{Timeout: 5 * time.Second}
	hctx, cancel := context.WithTimeout(ctx, r.cfg.Health)
	defer cancel()
	for {
		req, _ := http.NewRequestWithContext(hctx, "GET", url, nil)
		if resp, err := hc.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode < 500 {
				r.cfg.Logf("screens: %s slot %d: %s server up on port %d in %s", s.project.name, s.index, what, port, time.Since(start).Round(100*time.Millisecond))
				return sv, nil
			}
		}
		select {
		case <-sv.exited:
			b, _ := os.ReadFile(logPath)
			return nil, fmt.Errorf("the %s server exited before it answered %s:\n%s", what, health, tailOf(b, 20))
		case <-hctx.Done():
			sv.stop()
			b, _ := os.ReadFile(logPath)
			return nil, fmt.Errorf("the %s server did not answer %s within %s:\n%s", what, health, r.cfg.Health, tailOf(b, 20))
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func tailOf(b []byte, lines int) string {
	s := strings.TrimRight(string(b), "\n")
	parts := strings.Split(s, "\n")
	if len(parts) > lines {
		parts = parts[len(parts)-lines:]
	}
	return strings.Join(parts, "\n")
}

// tabs returns the browser's warm tabs, starting the browser when it is not running.
func (r *Runner) tabs(ctx context.Context) (*cdp.Pool, error) {
	r.bmu.Lock()
	defer r.bmu.Unlock()
	if r.browser != nil && r.browser.Alive() {
		return r.pool, nil
	}
	if r.browser != nil {
		r.cfg.Logf("screens: the browser stopped; starting it again")
		r.browser.Close()
		r.browser, r.pool = nil, nil
	}
	path, err := cdp.FindChrome(r.cfg.Chrome)
	if err != nil {
		return nil, err
	}
	tmp := filepath.Join(r.cfg.Dir, "browser")
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return nil, err
	}
	b, err := cdp.Launch(ctx, path, tmp)
	if err != nil {
		return nil, err
	}
	pool, err := b.NewPool(ctx, r.cfg.Tabs)
	if err != nil {
		b.Close()
		return nil, err
	}
	r.browser, r.pool = b, pool
	return pool, nil
}

// shoot captures targets on s, in parallel over the warm tabs.
func (r *Runner) shoot(ctx context.Context, s *slot, spec api.ScreensSpec, w api.ScreensWork, targets []api.WorkTarget, db string, pics map[int][]byte, rep *api.ScreensReport) {
	fail := func(t api.WorkTarget, err error) {
		if rep.Errors == nil {
			rep.Errors = map[string]string{}
		}
		rep.Errors[strconv.Itoa(t.Index)] = err.Error()
	}
	pool, err := r.tabs(ctx)
	if err != nil {
		for _, t := range targets {
			fail(t, err)
		}
		return
	}
	if slices.ContainsFunc(targets, func(t api.WorkTarget) bool { return t.Kind == api.ScreenStory }) {
		start := time.Now()
		if err := r.ensureStory(ctx, s, spec, w.Mode); err != nil {
			for _, t := range targets {
				if t.Kind == api.ScreenStory {
					fail(t, err)
				}
			}
		}
		rep.Timings.Compile += time.Since(start).Milliseconds()
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var load, shot time.Duration
	for _, t := range targets {
		sv := s.dev
		if t.Kind == api.ScreenStory {
			if !s.story.alive() {
				continue // failed above
			}
			sv = s.story
		}
		base := "http://127.0.0.1:" + strconv.Itoa(sv.port)
		vars := screens.Vars{State: t.State, Theme: t.Theme, DB: db}
		shotSpec := cdp.Shot{URL: screens.PageURL(base, spec, t, vars), Width: t.Viewport.Width, Height: t.Viewport.Height,
			Mobile: t.Device == api.DeviceMobile, Dark: t.Theme == api.ThemeDark, Headers: screens.Headers(spec, vars),
			WaitFor: spec.WaitFor, Flow: w.Flow}
		if spec.AuthSeed != "" {
			shotSpec.AuthSeed = base + spec.AuthSeed
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			tab, err := pool.Get(ctx)
			if err != nil {
				mu.Lock()
				fail(t, err)
				mu.Unlock()
				return
			}
			png, tm, err := tab.Capture(ctx, shotSpec)
			pool.Put(tab)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				fail(t, err)
				return
			}
			pics[t.Index] = png
			load, shot = max(load, tm.Load), max(shot, tm.Capture)
		}()
	}
	wg.Wait()
	// In parallel, the slowest page is what the run waited for.
	rep.Timings.Compile += load.Milliseconds()
	rep.Timings.Capture += shot.Milliseconds()
}

// upload sends the pictures, a few at a time.
func (r *Runner) upload(ctx context.Context, srv Server, w api.ScreensWork, pics map[int][]byte, rep *api.ScreensReport) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, png := range pics {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := srv.Put(ctx, w.RunID, i, png); err != nil {
				mu.Lock()
				if rep.Errors == nil {
					rep.Errors = map[string]string{}
				}
				rep.Errors[strconv.Itoa(i)] = "uploading the picture: " + err.Error()
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

func git(ctx context.Context, dir string, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=pitlane", "GIT_AUTHOR_EMAIL=pitlane@localhost",
		"GIT_COMMITTER_NAME=pitlane", "GIT_COMMITTER_EMAIL=pitlane@localhost")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(tailOf(errb.Bytes(), 5)))
	}
	return strings.TrimSpace(out.String()), nil
}
