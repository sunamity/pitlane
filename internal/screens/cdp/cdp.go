// Package cdp drives a headless Chrome (chrome-headless-shell, or Chrome or Chromium) over the
// DevTools protocol on a pipe (--remote-debugging-pipe): a long-lived browser with a pool of
// warm tabs, each in a browser context of its own, that capture pages in parallel.
package cdp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sunamity/pitlane/internal/screens"
)

// Candidates are the browser binaries FindChrome looks for, in order, on PATH and in the usual
// install places.
var Candidates = []string{"chrome-headless-shell", "chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome"}

// FindChrome returns the browser to run: path when set, else the first candidate found (also in
// Playwright's download cache).
func FindChrome(path string) (string, error) {
	if path != "" {
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("screens_chrome %s: %w", path, err)
		}
		return path, nil
	}
	for _, c := range Candidates {
		if p, err := exec.LookPath(c); err == nil {
			return p, nil
		}
	}
	home, _ := os.UserHomeDir()
	var globs []string
	switch runtime.GOOS {
	case "darwin":
		globs = []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium",
			filepath.Join(home, "Library/Caches/ms-playwright/chromium_headless_shell-*/chrome-headless-shell-mac-*/chrome-headless-shell")}
	default:
		globs = []string{filepath.Join(home, ".cache/ms-playwright/chromium_headless_shell-*/chrome-headless-shell-linux*/chrome-headless-shell")}
	}
	for _, g := range globs {
		m, _ := filepath.Glob(g)
		if len(m) > 0 {
			return m[len(m)-1], nil // the newest version sorts last
		}
	}
	return "", errors.New("no headless Chrome found: install chrome-headless-shell (npx @puppeteer/browsers install chrome-headless-shell@stable, or npx playwright install chromium-headless-shell) or set screens_chrome")
}

// Browser is a running Chrome.
type Browser struct {
	cmd     *exec.Cmd
	dataDir string
	w       io.WriteCloser

	mu      sync.Mutex
	next    int64
	calls   map[int64]chan reply
	subs    map[string][]*queue // sessionID -> subscribers
	closed  chan struct{}
	dead    atomic.Bool
	readErr error
}

type reply struct {
	Result json.RawMessage
	Err    error
}

type event struct {
	Method string
	Params json.RawMessage
}

type message struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *cdpError       `json:"error,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Launch starts the browser at path with its own profile directory under tmp.
func Launch(ctx context.Context, path, tmp string) (*Browser, error) {
	dataDir, err := os.MkdirTemp(tmp, "chrome-")
	if err != nil {
		return nil, err
	}
	// fd 3: Chrome reads the commands; fd 4: Chrome writes the answers.
	cmdR, cmdW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	args := []string{"--headless", "--remote-debugging-pipe", "--user-data-dir=" + dataDir,
		"--no-first-run", "--no-default-browser-check", "--disable-gpu", "--hide-scrollbars", "--mute-audio",
		"--disable-background-networking", "--disable-background-timer-throttling", "--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding", "--disable-extensions", "--disable-sync", "--disable-default-apps",
		"--disable-component-update", "--disable-breakpad", "--disable-dev-shm-usage", "--metrics-recording-only",
		"--force-color-profile=srgb", "--font-render-hinting=none", "--disable-features=Translate,MediaRouter,OptimizationHints",
		"--password-store=basic", "--use-mock-keychain", "about:blank"}
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		args = append(args, "--no-sandbox") // Chrome refuses to run as root with its sandbox
	}
	cmd := exec.Command(path, args...)
	cmd.ExtraFiles = []*os.File{cmdR, outW}
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	screens.SetProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		os.RemoveAll(dataDir)
		return nil, fmt.Errorf("starting %s: %w", path, err)
	}
	cmdR.Close()
	outW.Close()
	b := &Browser{cmd: cmd, dataDir: dataDir, w: cmdW, calls: map[int64]chan reply{}, subs: map[string][]*queue{}, closed: make(chan struct{})}
	go b.read(outR)
	go func() {
		cmd.Wait()
		b.dead.Store(true)
	}()
	vctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := b.Call(vctx, "", "Browser.getVersion", nil); err != nil {
		b.Close()
		return nil, fmt.Errorf("the browser did not answer: %w", err)
	}
	return b, nil
}

// Alive reports whether the browser process runs and its pipe is open.
func (b *Browser) Alive() bool {
	select {
	case <-b.closed:
		return false
	default:
		return !b.dead.Load()
	}
}

func (b *Browser) read(r io.ReadCloser) {
	defer r.Close()
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		raw, err := br.ReadBytes(0)
		if err != nil {
			b.mu.Lock()
			b.readErr = err
			calls := b.calls
			b.calls = map[int64]chan reply{}
			b.mu.Unlock()
			for _, ch := range calls {
				ch <- reply{Err: fmt.Errorf("browser closed: %v", err)}
			}
			close(b.closed)
			return
		}
		var m message
		if json.Unmarshal(raw[:len(raw)-1], &m) != nil {
			continue
		}
		b.mu.Lock()
		if m.ID != 0 {
			ch := b.calls[m.ID]
			delete(b.calls, m.ID)
			b.mu.Unlock()
			if ch != nil {
				if m.Error != nil {
					ch <- reply{Err: fmt.Errorf("%s (%d)", m.Error.Message, m.Error.Code)}
				} else {
					ch <- reply{Result: m.Result}
				}
			}
			continue
		}
		subs := append([]*queue(nil), b.subs[m.SessionID]...)
		b.mu.Unlock()
		for _, q := range subs {
			q.push(event{Method: m.Method, Params: m.Params})
		}
	}
}

// Call sends a command (to a session's target when session is set) and waits for its result.
func (b *Browser) Call(ctx context.Context, session, method string, params any) (json.RawMessage, error) {
	var raw json.RawMessage
	if params != nil {
		var err error
		if raw, err = json.Marshal(params); err != nil {
			return nil, err
		}
	}
	ch := make(chan reply, 1)
	b.mu.Lock()
	if b.readErr != nil {
		b.mu.Unlock()
		return nil, fmt.Errorf("browser closed: %v", b.readErr)
	}
	b.next++
	id := b.next
	b.calls[id] = ch
	msg, _ := json.Marshal(message{ID: id, Method: method, Params: raw, SessionID: session})
	_, err := b.w.Write(append(msg, 0))
	b.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, fmt.Errorf("%s: %w", method, r.Err)
		}
		return r.Result, nil
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.calls, id)
		b.mu.Unlock()
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

// queue holds a subscriber's events, however many come: a page's requests come as hundreds of
// events at once, and waiting for the network to go quiet needs every one.
type queue struct {
	mu    sync.Mutex
	items []event
	ready chan struct{} // has a value while items is not empty
}

func newQueue() *queue { return &queue{ready: make(chan struct{}, 1)} }

func (q *queue) push(e event) {
	q.mu.Lock()
	q.items = append(q.items, e)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// next waits for the next event.
func (q *queue) next(ctx context.Context) (event, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			e := q.items[0]
			q.items = q.items[1:]
			if len(q.items) > 0 {
				select {
				case q.ready <- struct{}{}:
				default:
				}
			}
			q.mu.Unlock()
			return e, true
		}
		q.mu.Unlock()
		select {
		case <-q.ready:
		case <-ctx.Done():
			return event{}, false
		}
	}
}

// poll returns the next event if there is one.
func (q *queue) poll() (event, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return event{}, false
	}
	e := q.items[0]
	q.items = q.items[1:]
	return e, true
}

func (q *queue) clear() {
	q.mu.Lock()
	q.items = nil
	q.mu.Unlock()
}

func (b *Browser) subscribe(session string) (*queue, func()) {
	q := newQueue()
	b.mu.Lock()
	b.subs[session] = append(b.subs[session], q)
	b.mu.Unlock()
	return q, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		s := b.subs[session]
		for i, c := range s {
			if c == q {
				b.subs[session] = append(s[:i], s[i+1:]...)
				break
			}
		}
		if len(b.subs[session]) == 0 {
			delete(b.subs, session)
		}
	}
}

// Close stops the browser and removes its profile.
func (b *Browser) Close() {
	b.w.Close()
	screens.KillProcessGroup(b.cmd)
	select {
	case <-b.closed:
	case <-time.After(5 * time.Second):
	}
	os.RemoveAll(b.dataDir)
}

// Tab is a page in a browser context of its own: cookies and storage are its own.
type Tab struct {
	b         *Browser
	contextID string
	targetID  string
	session   string
	events    *queue
	unsub     func()
	seeded    map[string]bool // origins whose auth_seed this tab opened
	frame     string          // the main frame, once navigate ran
	reloaded  bool            // quiet saw a new document start in frame
	// beforeShot runs just before each screenshot (tests change the page there).
	beforeShot func(*Tab)
}

// killAnimations runs in every document before its scripts: no transitions, animations or caret,
// so two captures of the same page are the same picture.
const killAnimations = `(() => {
  const css = '*,*::before,*::after{transition:none!important;animation:none!important;caret-color:transparent!important;scroll-behavior:auto!important}';
  const add = () => { const s = document.createElement('style'); s.setAttribute('data-pitlane-screens',''); s.textContent = css; (document.head || document.documentElement).appendChild(s); };
  if (document.documentElement) add(); else document.addEventListener('DOMContentLoaded', add, { once: true });
})();`

// NewTab opens a warm tab.
func (b *Browser) NewTab(ctx context.Context) (*Tab, error) {
	var bc struct {
		BrowserContextID string `json:"browserContextId"`
	}
	raw, err := b.Call(ctx, "", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true})
	if err != nil {
		return nil, err
	}
	json.Unmarshal(raw, &bc)
	var tg struct {
		TargetID string `json:"targetId"`
	}
	if raw, err = b.Call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": bc.BrowserContextID}); err != nil {
		return nil, err
	}
	json.Unmarshal(raw, &tg)
	var at struct {
		SessionID string `json:"sessionId"`
	}
	if raw, err = b.Call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": tg.TargetID, "flatten": true}); err != nil {
		return nil, err
	}
	json.Unmarshal(raw, &at)
	t := &Tab{b: b, contextID: bc.BrowserContextID, targetID: tg.TargetID, session: at.SessionID, seeded: map[string]bool{}}
	t.events, t.unsub = b.subscribe(at.SessionID)
	for _, c := range []struct {
		m string
		p any
	}{
		{"Page.enable", nil},
		{"Page.setLifecycleEventsEnabled", map[string]any{"enabled": true}},
		{"Network.enable", nil},
		{"Runtime.enable", nil},
		{"Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": killAnimations}},
	} {
		if _, err := t.call(ctx, c.m, c.p); err != nil {
			t.Close()
			return nil, err
		}
	}
	return t, nil
}

func (t *Tab) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return t.b.Call(ctx, t.session, method, params)
}

// Close closes the tab and its browser context.
func (t *Tab) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	t.unsub()
	t.b.Call(ctx, "", "Target.closeTarget", map[string]any{"targetId": t.targetID})
	t.b.Call(ctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": t.contextID})
}

// Shot is one capture.
type Shot struct {
	URL     string
	Width   int
	Height  int
	Mobile  bool
	Dark    bool
	Headers map[string]string
	// AuthSeed is a URL to open once per tab and origin before the first capture ("" none).
	AuthSeed string
	WaitFor  string // CSS selector to wait for (as Ready.Selector)
	Flow     string // JavaScript (async function body) run before the capture
	Ready    Ready
	Timeout  time.Duration
}

// Ready is when a page counts as ready for its picture, besides loaded with its network idle and
// fonts ready: every Selector matches an element and no visible element matches Loading, both
// for a moment and with no request open since.
type Ready struct {
	Selector []string // each must match an element
	Loading  string   // no visible element may match ("" none)
	// Storybook: the page is a Storybook story, ready once Storybook has rendered it (its play
	// function and animations done). A story that failed to render, or a story id Storybook
	// does not know, fails at once with a StoryError.
	Storybook bool
	Timeout   time.Duration
}

// NotReadyError is a page that stayed unready: what it still showed.
type NotReadyError struct {
	URL     string
	After   time.Duration // each time
	Waiting string        // what was still loading, or which selector was missing
}

// StoryError is a story Storybook could not render: its error display, or no such story.
type StoryError struct {
	URL string
	Msg string
}

func (e *StoryError) Error() string { return e.Msg }

func (e *NotReadyError) Error() string {
	return fmt.Sprintf("the page was not ready within %s, nor within %s after opening it again: %s", e.After.Round(100*time.Millisecond), e.After.Round(100*time.Millisecond), e.Waiting)
}

// Timings of a capture: until the page was ready, and the screenshot itself. Ready is the part
// of Load spent waiting for the page to be ready after its network went idle; Reopened says the
// page was not ready in time and was opened again; Retaken counts pictures taken again.
type Timings struct {
	Load, Capture, Ready time.Duration
	Reopened             bool
	Retaken              int // pictures taken again: the page was not ready any more after one
}

// DefaultTimeout is a capture's budget besides its ready waits: a route's first request makes a
// dev server compile it, which takes more than a minute for a large app on a busy machine.
const DefaultTimeout = 2 * time.Minute

// Capture opens s.URL and returns its screenshot (PNG).
func (t *Tab) Capture(ctx context.Context, s Shot) ([]byte, Timings, error) {
	var tm Timings
	if s.WaitFor != "" {
		s.Ready.Selector = append(s.Ready.Selector, s.WaitFor)
	}
	s.Ready.Timeout = cmpDur(s.Ready.Timeout, 15*time.Second)
	ctx, cancel := context.WithTimeout(ctx, cmpDur(s.Timeout, DefaultTimeout+2*s.Ready.Timeout))
	defer cancel()
	start := time.Now()
	scheme := "light"
	if s.Dark {
		scheme = "dark"
	}
	headers := map[string]string{}
	for k, v := range s.Headers {
		headers[k] = v
	}
	setup := []struct {
		m string
		p any
	}{
		{"Emulation.setDeviceMetricsOverride", map[string]any{"width": s.Width, "height": s.Height, "deviceScaleFactor": 1, "mobile": s.Mobile}},
		{"Emulation.setTouchEmulationEnabled", map[string]any{"enabled": s.Mobile}},
		{"Emulation.setEmulatedMedia", map[string]any{"media": "screen", "features": []map[string]string{
			{"name": "prefers-color-scheme", "value": scheme}, {"name": "prefers-reduced-motion", "value": "reduce"}}}},
		{"Network.setExtraHTTPHeaders", map[string]any{"headers": headers}},
	}
	for _, c := range setup {
		if _, err := t.call(ctx, c.m, c.p); err != nil {
			return nil, tm, err
		}
	}
	if s.AuthSeed != "" {
		origin := originOf(s.AuthSeed)
		if !t.seeded[origin] {
			if err := t.navigate(ctx, s.AuthSeed); err != nil {
				return nil, tm, fmt.Errorf("auth_seed %s: %w", s.AuthSeed, err)
			}
			t.seeded[origin] = true
		}
	}
	for attempt := 0; ; attempt++ {
		png, reloaded, err := t.open(ctx, s, &tm)
		if err != nil && ctx.Err() == nil && t.frame != "" && t.restarted() {
			reloaded, err = true, nil // a script ran into the reload ("execution context was destroyed")
		}
		if err != nil || !reloaded || attempt == 2 {
			tm.Load = time.Since(start) - tm.Capture
			return png, tm, err
		}
		// The dev server reloaded the page while it was taken (Vite does after a file change
		// its watcher saw late): what it showed may be half a page, or the old code.
	}
}

// open loads the page and takes the picture. reloaded says the page started over meanwhile.
func (t *Tab) open(ctx context.Context, s Shot, tm *Timings) (png []byte, reloaded bool, err error) {
	tm.Capture, tm.Retaken = 0, 0
	if err := t.navigate(ctx, s.URL); err != nil {
		return nil, false, err
	}
	if _, err := t.eval(ctx, `document.fonts ? document.fonts.ready.then(() => true) : true`); err != nil {
		return nil, false, err
	}
	readyStart := time.Now()
	if err := t.ready(ctx, s); err != nil {
		var nr *NotReadyError
		if !errors.As(err, &nr) {
			return nil, false, err
		}
		tm.Reopened = true
		// Not ready in time: a first visit can hang on a module the dev server compiled late, on
		// a request that failed while it did, or on the dev server's own reload. Once more from
		// the start.
		if err := t.navigate(ctx, s.URL); err != nil {
			return nil, false, err
		}
		if err := t.ready(ctx, s); err != nil {
			return nil, false, err
		}
	}
	tm.Ready += time.Since(readyStart) // the reopened navigation counts as waiting for ready
	if s.Flow != "" {
		if _, err := t.eval(ctx, "(async () => {\n"+s.Flow+"\n})()"); err != nil {
			return nil, false, fmt.Errorf("flow: %w", err)
		}
		t.quiet(ctx, 300*time.Millisecond, 5*time.Second)
		if err := t.ready(ctx, s); err != nil {
			return nil, false, fmt.Errorf("after the flow: %w", err)
		}
	}
	// The picture is checked against the page as it is after it: a page whose loading markers
	// came back between the ready check and the screenshot (a refetch, a late suspense
	// boundary) is waited for and taken again, at most twice; still not ready, it fails.
	for shots := 1; ; shots++ {
		png, err = t.screenshot(ctx, tm)
		if err != nil {
			return nil, false, err
		}
		waiting, err := t.readyNow(ctx, s)
		if err != nil || waiting == nil {
			return png, t.restarted(), err
		}
		if shots == 3 {
			return nil, false, &NotReadyError{URL: s.URL, After: s.Ready.Timeout, Waiting: "at the screenshot: " + *waiting}
		}
		tm.Retaken++
		again := time.Now()
		err = t.ready(ctx, s)
		tm.Ready += time.Since(again)
		if err != nil {
			return nil, false, err
		}
	}
}

// screenshot takes the picture of a fresh frame: two animation frames first, so what the page
// changed last is laid out and painted, then Page.captureScreenshot, which has the compositor
// draw a new frame of its own rather than hand back the last one.
func (t *Tab) screenshot(ctx context.Context, tm *Timings) ([]byte, error) {
	if t.beforeShot != nil {
		t.beforeShot(t)
	}
	t.eval(ctx, `new Promise(r => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
	start := time.Now()
	raw, err := t.call(ctx, "Page.captureScreenshot", map[string]any{"format": "png", "optimizeForSpeed": true})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	png, err := base64.StdEncoding.DecodeString(out.Data)
	tm.Capture += time.Since(start)
	return png, err
}

// readyCheck is what the page itself checks, for up to wait ms: every selector matches an
// element and nothing visible matches loading, without a break for stable ms (at once, when it
// holds at the first look). It resolves to what it still waited for (waiting null when ready).
const readyCheck = `((sels, loading, sb, wait, stable) => new Promise(done => {
  const visible = el => {
    const cs = getComputedStyle(el);
    if (cs.display === 'contents') return [...el.children].some(visible);
    if (el.checkVisibility && !el.checkVisibility({ opacityProperty: true, visibilityProperty: true })) return false;
    const r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0;
  };
  const describe = el => {
    let d = el.tagName.toLowerCase();
    if (el.id) d += '#' + el.id;
    const c = typeof el.className === 'string' ? el.className.trim().split(/\s+/).slice(0, 3).join('.') : '';
    if (c) d += '.' + c;
    return d;
  };
  // Storybook's own state of the story: its current render's phase (Storybook 7+), else the
  // body class its preview shows.
  const story = () => {
    const cl = document.body ? document.body.classList : null;
    const r = window.__STORYBOOK_PREVIEW__ && window.__STORYBOOK_PREVIEW__.currentRender;
    const phase = r && typeof r.phase === 'string' ? r.phase : '';
    if (phase === 'errored' || (cl && cl.contains('sb-show-errordisplay'))) {
      const el = document.getElementById('error-message');
      const msg = ((el && el.textContent) || '').trim().replace(/\s+/g, ' ').slice(0, 300);
      return { failed: 'the story failed to render' + (msg ? ': ' + msg : '') };
    }
    if (cl && cl.contains('sb-show-nopreview')) return { failed: 'Storybook has no story at this URL: check the story id' };
    if (phase) return ['completed', 'afterEach', 'finished'].includes(phase) ? null : 'Storybook is still rendering the story (' + phase + ')';
    return cl && cl.contains('sb-show-main') ? null : 'Storybook has not shown the story';
  };
  const waiting = () => {
    if (sb) { const w = story(); if (w !== null) return w; }
    for (const s of sels) {
      let found = false;
      try { found = document.querySelector(s) !== null; } catch (e) { return 'selector ' + JSON.stringify(s) + ' is not valid CSS'; }
      if (!found) return 'no element matches ' + JSON.stringify(s);
    }
    if (loading) {
      let els = [];
      try { els = [...document.querySelectorAll(loading)].filter(visible); } catch (e) { return 'loading_selector ' + JSON.stringify(loading) + ' is not valid CSS'; }
      if (els.length) {
        const shown = [...new Set(els.map(el => describe(el) + ' (' + (parts.find(p => { try { return el.matches(p); } catch (e) { return false; } }) || loading) + ')'))];
        return 'still loading: ' + els.length + ' visible element' + (els.length > 1 ? 's' : '') + ' ' + shown.slice(0, 3).join(', ') + (shown.length > 3 ? ', ...' : '');
      }
    }
    return null;
  };
  // The selectors of the loading list, to say which one an element matched.
  const parts = [];
  { let depth = 0, quote = '', cur = '';
    for (const ch of loading) {
      if (quote) { if (ch === quote) quote = ''; }
      else if (ch === '"' || ch === "'") quote = ch;
      else if (ch === '(' || ch === '[') depth++;
      else if (ch === ')' || ch === ']') depth--;
      else if (ch === ',' && depth === 0) { parts.push(cur.trim()); cur = ''; continue; }
      cur += ch;
    }
    if (cur.trim()) parts.push(cur.trim()); }
  const t0 = performance.now();
  let since = null;
  let first = true;
  const tick = () => {
    const w = waiting(), now = performance.now();
    if (w !== null && typeof w === 'object') return done({ waiting: null, failed: w.failed });
    if (w === null) {
      if (first) return done({ waiting: null, at_once: true });
      if (since === null) since = now;
      if (now - since >= stable) return done({ waiting: null, at_once: false });
    } else since = null;
    first = false;
    if (now - t0 >= wait) return done({ waiting: w || 'the page kept changing', at_once: false });
    setTimeout(tick, 50);
  };
  tick();
}))`

// ready waits until the page is ready for its picture (Shot.Ready) and its network has gone quiet
// since, for at most Ready.Timeout. A NotReadyError says what the page still showed.
func (t *Tab) ready(ctx context.Context, s Shot) error {
	end := time.Now().Add(s.Ready.Timeout)
	if d, ok := ctx.Deadline(); ok && d.Add(-time.Second).Before(end) {
		end = d.Add(-time.Second) // say what it waited for before the capture's own deadline
	}
	check := func(wait time.Duration, stable int) (*string, bool, error) {
		return t.readyEval(ctx, s, wait, stable)
	}
	for {
		waiting, atOnce, err := check(max(time.Until(end), 0), 250)
		if err != nil {
			return err
		}
		if waiting != nil {
			return &NotReadyError{URL: s.URL, After: s.Ready.Timeout, Waiting: *waiting}
		}
		if atOnce {
			return nil // ready as soon as the network went idle (navigate waited for that)
		}
		// What the page fetches once its markers went away (the data of the rows that replaced
		// the skeleton, their images) is part of the picture too.
		if !t.quiet(ctx, 300*time.Millisecond, max(time.Until(end), 500*time.Millisecond)) {
			return nil // a page that keeps polling is captured as it is
		}
		if waiting, _, err = check(0, 0); err != nil || waiting == nil {
			return err
		}
		if time.Now().After(end) {
			return &NotReadyError{URL: s.URL, After: s.Ready.Timeout, Waiting: *waiting}
		}
	}
}

// readyNow checks once, without waiting, whether the page is ready; nil when it is, else what it
// still waits for.
func (t *Tab) readyNow(ctx context.Context, s Shot) (*string, error) {
	waiting, _, err := t.readyEval(ctx, s, 0, 0)
	return waiting, err
}

// readyEval runs readyCheck in the page: what it still waits for (nil when ready), whether it
// was ready at the first look, or a StoryError for a story Storybook failed to render.
func (t *Tab) readyEval(ctx context.Context, s Shot, wait time.Duration, stable int) (*string, bool, error) {
	sels, _ := json.Marshal(cmpSlice(s.Ready.Selector))
	loading, _ := json.Marshal(s.Ready.Loading)
	raw, err := t.eval(ctx, fmt.Sprintf("%s(%s, %s, %t, %d, %d)", readyCheck, sels, loading, s.Ready.Storybook, wait.Milliseconds(), stable))
	if err != nil {
		return nil, false, err
	}
	var out struct {
		Value struct {
			Waiting *string `json:"waiting"`
			AtOnce  bool    `json:"at_once"`
			Failed  string  `json:"failed"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false, err
	}
	if out.Value.Failed != "" {
		return nil, false, &StoryError{URL: s.URL, Msg: out.Value.Failed}
	}
	return out.Value.Waiting, out.Value.AtOnce, nil
}

func cmpSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// restarted says whether a new document started in the page's frame since navigate returned.
func (t *Tab) restarted() bool {
	if t.reloaded {
		t.reloaded = false
		return true
	}
	for {
		e, ok := t.events.poll()
		if !ok {
			return false
		}
		if e.Method != "Page.lifecycleEvent" {
			continue
		}
		var lc struct {
			FrameID string `json:"frameId"`
			Name    string `json:"name"`
		}
		json.Unmarshal(e.Params, &lc)
		if lc.FrameID == t.frame && lc.Name == "init" {
			return true
		}
	}
}

func cmpDur(a, b time.Duration) time.Duration {
	if a > 0 {
		return a
	}
	return b
}

func originOf(u string) string {
	if i := strings.Index(u, "://"); i >= 0 {
		if j := strings.IndexByte(u[i+3:], '/'); j >= 0 {
			return u[:i+3+j]
		}
	}
	return u
}

// navigate opens url and waits until it loaded and its network went idle (Chrome's own
// networkIdle: no request open for 500 ms; WebSockets and EventSource do not count). A page the
// dev server reloads while it loads (Vite after a file change) starts over, and its requests
// that were cut off never report an end, which is why this is not counted from Network events.
func (t *Tab) navigate(ctx context.Context, url string) error {
	t.drain()
	t.reloaded = false
	raw, err := t.call(ctx, "Page.navigate", map[string]any{"url": url})
	if err != nil {
		return err
	}
	var nav struct {
		FrameID   string `json:"frameId"`
		LoaderID  string `json:"loaderId"`
		ErrorText string `json:"errorText"`
	}
	json.Unmarshal(raw, &nav)
	if nav.ErrorText != "" {
		return fmt.Errorf("opening %s: %s", url, nav.ErrorText)
	}
	t.frame = nav.FrameID
	loaded, idle := false, false
	var idleBy time.Time // after load, a page that keeps polling is captured as it is
	for !loaded || !idle {
		wait, cancel := ctx, context.CancelFunc(func() {})
		if !idleBy.IsZero() {
			wait, cancel = context.WithDeadline(ctx, idleBy)
		}
		e, ok := t.events.next(wait)
		cancel()
		if !ok {
			if ctx.Err() != nil {
				return fmt.Errorf("opening %s: not loaded: %w", url, ctx.Err())
			}
			return nil
		}
		if e.Method != "Page.lifecycleEvent" {
			continue
		}
		var lc struct {
			FrameID  string `json:"frameId"`
			LoaderID string `json:"loaderId"`
			Name     string `json:"name"`
		}
		json.Unmarshal(e.Params, &lc)
		if lc.FrameID != nav.FrameID {
			continue
		}
		switch lc.Name {
		case "init": // a new document in the frame: a reload, or the navigation itself
			nav.LoaderID = lc.LoaderID
			loaded, idle = false, false
		case "load":
			if lc.LoaderID == nav.LoaderID || nav.LoaderID == "" {
				loaded = true
				if idleBy.IsZero() {
					idleBy = time.Now().Add(10 * time.Second)
				}
			}
		case "networkIdle":
			if lc.LoaderID == nav.LoaderID || nav.LoaderID == "" {
				idle = true
			}
		}
	}
	return nil
}

// quiet waits until no request has been open for idle (at most max) and says whether it was:
// after a flow, or once a page looks ready, when requests no longer make lifecycle events.
// Requests already open when it starts are not known to it.
func (t *Tab) quiet(ctx context.Context, idle, max time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, max)
	defer cancel()
	inflight := map[string]bool{}
	for {
		wait, done := context.WithTimeout(ctx, idle)
		e, ok := t.events.next(wait)
		done()
		switch {
		case ok:
			var p struct {
				RequestID string `json:"requestId"`
				Type      string `json:"type"`
				FrameID   string `json:"frameId"`
				Name      string `json:"name"`
			}
			json.Unmarshal(e.Params, &p)
			switch e.Method {
			case "Page.lifecycleEvent":
				if p.FrameID == t.frame && p.Name == "init" {
					t.reloaded = true // for restarted, which no longer sees this event
				}
			case "Network.requestWillBeSent":
				if p.Type != "EventSource" && p.Type != "WebSocket" {
					inflight[p.RequestID] = true
				}
			case "Network.loadingFinished", "Network.loadingFailed", "Network.requestServedFromCache":
				delete(inflight, p.RequestID)
			}
		case ctx.Err() != nil:
			return false
		case len(inflight) == 0:
			return true // idle passed without a request open
		}
	}
}

// drain drops events of an earlier page.
func (t *Tab) drain() { t.events.clear() }

// eval runs JavaScript in the page, awaiting a promise it returns.
func (t *Tab) eval(ctx context.Context, expr string) (json.RawMessage, error) {
	raw, err := t.call(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "awaitPromise": true, "returnByValue": true})
	if err != nil {
		return nil, err
	}
	var out struct {
		Result           json.RawMessage `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	json.Unmarshal(raw, &out)
	if d := out.ExceptionDetails; d != nil {
		msg := d.Text
		if d.Exception != nil && d.Exception.Description != "" {
			msg = d.Exception.Description
		}
		if i := strings.IndexByte(msg, '\n'); i > 0 && len(msg) > 300 {
			msg = msg[:i]
		}
		return nil, errors.New(msg)
	}
	return out.Result, nil
}

// Pool hands out tabs for captures, at most n at a time. Every tab has its own browser context
// (cookies, storage, cache) and serves one capture: Put closes it and disposes of its context,
// so nothing one capture left behind reaches another. Spare tabs are opened ahead, so a capture
// does not wait for one.
type Pool struct {
	b      *Browser
	slots  chan struct{} // one per tab in use
	spare  chan *Tab
	mu     sync.Mutex
	closed bool
	quit   chan struct{}
	wg     sync.WaitGroup
}

// NewPool opens n spare tabs.
func (b *Browser) NewPool(ctx context.Context, n int) (*Pool, error) {
	p := &Pool{b: b, slots: make(chan struct{}, n), spare: make(chan *Tab, n), quit: make(chan struct{})}
	for range n {
		t, err := b.NewTab(ctx)
		if err != nil {
			p.Close()
			return nil, err
		}
		p.spare <- t
	}
	return p, nil
}

// Get waits until fewer than n tabs are in use and returns a fresh one.
func (p *Pool) Get(ctx context.Context) (*Tab, error) {
	select {
	case p.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.quit:
		return nil, errors.New("tab pool closed")
	}
	select {
	case t := <-p.spare:
		return t, nil
	default:
	}
	t, err := p.b.NewTab(ctx)
	if err != nil {
		<-p.slots
		return nil, err
	}
	return t, nil
}

// Put closes a tab Get returned and opens a spare in its place.
func (p *Pool) Put(t *Tab) {
	t.Close()
	<-p.slots
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		n, err := p.b.NewTab(ctx)
		if err != nil {
			return
		}
		select {
		case p.spare <- n:
		default:
			n.Close()
		}
	}()
}

// Close closes the spare tabs; tabs in use are closed by their Put.
func (p *Pool) Close() {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.quit)
	}
	p.mu.Unlock()
	p.wg.Wait()
	for {
		select {
		case t := <-p.spare:
			t.Close()
		default:
			return
		}
	}
}
