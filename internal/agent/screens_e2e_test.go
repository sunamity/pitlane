package agent

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/screens"
	"github.com/sunamity/pitlane/internal/screens/cdp"
)

// The node fixture: a dev server that reads color.txt on every request.
const screensServerJS = `const http = require('http'), fs = require('fs');
http.createServer((q, s) => {
  if (q.url === '/health') { s.end('ok'); return; }
  const color = fs.readFileSync('color.txt', 'utf8').trim();
  s.setHeader('content-type', 'text/html');
  s.end('<!doctype html><html><body style="margin:0;background:' + color + '">' + (q.headers['x-pitlane-screen-state'] || '') + '</body></html>');
}).listen(Number(process.env.PORT), '127.0.0.1');
`

type workTree struct {
	t   *testing.T
	dir string
}

func (w *workTree) write(name, body string) {
	w.t.Helper()
	p := filepath.Join(w.dir, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *workTree) git(args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = w.dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// screensRig is a server, a screens machine (the real agent loop, runner and browser) and a
// client with a work tree.
type screensRig struct {
	t    *testing.T
	ps   *pitlaneServer
	c    *client.Client
	tree *workTree
	work string // the agent's work dir
}

func newScreensRig(t *testing.T, spec api.ScreensSpec, env map[string]string, files map[string]string) *screensRig {
	t.Helper()
	if _, err := cdp.FindChrome(""); err != nil {
		skipScreens(t, err)
	}
	ps := newPitlaneServer(t)
	tok := ps.join("shots")
	ps.call("POST", "/v1/projects/demo/apply", api.ApplyRequest{Spec: api.ProjectSpec{Image: "registry.example.com/demo:1", Screens: &spec,
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "true", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}}, nil)
	tree := &workTree{t: t, dir: t.TempDir()}
	tree.git("init", "-q", "-b", "main")
	for name, body := range files {
		tree.write(name, body)
	}
	tree.git("add", "-A")
	tree.git("commit", "-q", "-m", "base")
	tree.git("checkout", "-q", "-b", "feature")

	work := t.TempDir()
	a, err := New(&Config{Server: ps.url, Token: tok, Name: "shots", Budget: api.Budget{CPUs: 1, Memory: "1GiB"},
		WorkDir: work, ScreensSlots: 2, ScreensEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	a.logger.SetOutput(testWriter{t})
	ctx, cancel := context.WithCancel(context.Background())
	stop, err := a.startScreens(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); stop() })
	return &screensRig{t: t, ps: ps, c: client.New(client.Config{Server: ps.url, Token: ps.admin}), tree: tree, work: work}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// capture packs the work tree and asks for the targets; it retries while the project warms.
func (r *screensRig) capture(ask screens.Ask, baseline string, warmFor time.Duration) (api.ScreensResult, time.Duration) {
	r.t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(warmFor)
	for {
		start := time.Now()
		p, err := screens.Pack(ctx, r.c, "demo", r.tree.dir, "main", baseline)
		if err != nil {
			r.t.Fatal(err)
		}
		res, err := r.c.Screens(ctx, api.ScreensRequest{Project: "demo", BaseCommit: p.BaseCommit, Patch: screens.EncodePatch(p.Patch),
			Targets: screens.Targets(ask), BaselineRef: baseline, BaselineCommit: p.BaselineCommit})
		took := time.Since(start)
		if e := api.AsError(err); err != nil && (e.Code == api.CodeScreensWarming || e.Code == api.CodeNoScreenWorker) && time.Now().Before(deadline) {
			time.Sleep(300 * time.Millisecond)
			continue
		}
		if err != nil {
			r.t.Fatal(err)
		}
		for i, s := range res.Screens {
			if s.Error != nil {
				r.t.Fatalf("screen %d: %s", i, *s.Error)
			}
		}
		return res, took
	}
}

func (r *screensRig) picture(s api.Screen) []byte {
	r.t.Helper()
	var b bytes.Buffer
	if err := r.c.Artifact(context.Background(), s.ArtifactID, &b); err != nil {
		r.t.Fatal(err)
	}
	return b.Bytes()
}

func (r *screensRig) rgb(s api.Screen) string {
	r.t.Helper()
	img, err := png.Decode(bytes.NewReader(r.picture(s)))
	if err != nil {
		r.t.Fatal(err)
	}
	c := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()-4)
	rr, g, b, _ := c.RGBA()
	return fmt.Sprintf("%d,%d,%d", rr>>8, g>>8, b>>8)
}

// TestScreensEndToEnd: a work tree's uncommitted change, packed as `pitlane screens` packs it,
// captured by a warm slot through the real server and machine protocol.
func TestScreensEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		skipScreens(t, "node is not installed")
	}
	spec := api.ScreensSpec{WebDir: "web", DevCmd: "PORT={port} exec node server.js", HealthPath: "/health", SettleMs: 50}
	r := newScreensRig(t, spec, nil, map[string]string{"web/server.js": screensServerJS, "web/color.txt": "rgb(0,0,255)\n"})
	four := screens.Ask{Routes: []string{"/"}} // light and dark, desktop and mobile

	cold := time.Now()
	res, _ := r.capture(four, "", 90*time.Second)
	t.Logf("cold (warm-up included): %s", time.Since(cold).Round(time.Millisecond))
	if took := time.Since(cold); took > 20*time.Second {
		t.Fatalf("the first capture, warm-up included, took %s: the server must learn a slot is warm soon after it is", took)
	}
	if len(res.Screens) != 4 || r.rgb(res.Screens[0]) != "0,0,255" {
		t.Fatalf("base: %+v", res)
	}
	if w, h := res.Screens[1].Width, res.Screens[1].Height; w != 390 || h != 844 {
		t.Fatalf("mobile picture %dx%d", w, h)
	}

	// Uncommitted and untracked changes, alternated: every picture shows the tree as it is.
	var warm []time.Duration
	for i, color := range []string{"rgb(255,0,0)", "rgb(0,128,0)", "rgb(255,0,0)", "rgb(0,128,0)", "rgb(0,0,0)"} {
		r.tree.write("web/color.txt", color+"\n")
		r.tree.write(fmt.Sprintf("web/untracked-%d.txt", i), "x\n")
		res, took := r.capture(four, "", 0)
		want := strings.Trim(strings.TrimPrefix(color, "rgb"), "()")
		for j, s := range res.Screens {
			if s.Cached {
				t.Fatalf("round %d screen %d came from the cache", i, j)
			}
			if got := r.rgb(s); got != want {
				t.Fatalf("round %d screen %d shows %s, want %s (a stale picture)", i, j, got, want)
			}
		}
		warm = append(warm, took)
		t.Logf("warm 4 screens: %s (server %d ms: %+v)", took.Round(time.Millisecond), res.ElapsedMs, res.TimingsMs)
	}
	slices.Sort(warm)
	if med := warm[len(warm)/2]; med > 10*time.Second {
		t.Fatalf("median warm capture of 4 screens took %s, over 10 s", med)
	}

	// The same tree again: every picture from the cache.
	res, took := r.capture(four, "", 0)
	for _, s := range res.Screens {
		if !s.Cached {
			t.Fatal("asked twice, captured twice")
		}
	}
	t.Logf("cache hit, 4 screens: %s", took.Round(time.Millisecond))
	if took > 2*time.Second {
		t.Fatalf("a cache hit took %s", took)
	}

	// Against main: the change shows as a diff.
	res, _ = r.capture(screens.Ask{Routes: []string{"/"}, Themes: []string{"light"}, Devices: []string{"desktop"}}, "main", 0)
	if s := res.Screens[0]; s.DiffPct == nil || *s.DiffPct < 50 || s.DiffArtifactURL == "" {
		t.Fatalf("baseline diff: %+v", s)
	}
}

// skipScreens skips a test that needs a browser or node, or fails it where
// PITLANE_TEST_SCREENS=required (CI): there a skip would hide that it did not run.
func skipScreens(t *testing.T, why any) {
	t.Helper()
	if os.Getenv("PITLANE_TEST_SCREENS") == "required" {
		t.Fatalf("PITLANE_TEST_SCREENS=required: %v", why)
	}
	t.Skip(why)
}
