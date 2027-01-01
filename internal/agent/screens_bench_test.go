package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/screens"
)

// TestScreensViteBenchmark measures warm captures of 4 screens (light and dark, desktop and
// mobile) of a Vite app with a few hundred modules, a patch to one of them each round, through
// the real server, agent loop, runner and browser. It installs vite with bun, so it runs only with
// PITLANE_SCREENS_BENCH=1 (and bun on PATH or in ~/.bun/bin):
//
//	PITLANE_SCREENS_BENCH=1 go test -run TestScreensViteBenchmark -v ./internal/agent/
//
// Each round changes the color one module sets, alternating, and checks every picture shows it
// (a stale transform would show the previous one).
func TestScreensViteBenchmark(t *testing.T) {
	r := viteRig(t)
	four := screens.Ask{Routes: []string{"/"}}

	cold := time.Now()
	res, _ := r.capture(four, "", 5*time.Minute)
	t.Logf("cold, install and warm-up included: %s", time.Since(cold).Round(time.Millisecond))
	if got := r.rgb(res.Screens[0]); got != "0,0,255" {
		t.Fatalf("base shows %s", got)
	}
	var total, server []time.Duration
	colors := []string{"rgb(255,0,0)", "rgb(0,128,0)"}
	for i := range 10 {
		c := colors[i%2]
		r.tree.write("web/src/theme.js", fmt.Sprintf("export const color = '%s' // round %d\n", c, i)) // a patch of its own: no cache hit
		res, took := r.capture(four, "", 0)
		want := strings.Trim(strings.TrimPrefix(c, "rgb"), "()")
		for j, s := range res.Screens {
			if got := r.rgb(s); got != want {
				t.Fatalf("round %d screen %d shows %s, want %s: a stale picture", i, j, got, want)
			}
		}
		total, server = append(total, took), append(server, time.Duration(res.ElapsedMs)*time.Millisecond)
		t.Logf("round %d: %s total, server %d ms %+v", i, took.Round(time.Millisecond), res.ElapsedMs, res.TimingsMs)
	}
	slices.Sort(total)
	slices.Sort(server)
	t.Logf("warm 4 screens over 10 rounds: median %s, max %s (server median %s)", total[5].Round(time.Millisecond), total[9].Round(time.Millisecond), server[5])
	eight := screens.Ask{Routes: []string{"/", "/?page=2"}}
	r.tree.write("web/src/theme.js", "export const color = 'rgb(0,0,0)'\n")
	res, took := r.capture(eight, "", 0)
	t.Logf("warm 8 screens: %s %+v", took.Round(time.Millisecond), res.TimingsMs)
	if total[5] > 10*time.Second {
		t.Fatalf("median warm capture of 4 screens %s, over 10 s", total[5])
	}
}

// viteRig is the rig with a Vite app of a few hundred modules (bun installs vite); it skips
// without PITLANE_SCREENS_BENCH=1 or bun.
func viteRig(t *testing.T) *screensRig {
	t.Helper()
	if os.Getenv("PITLANE_SCREENS_BENCH") == "" {
		t.Skip("set PITLANE_SCREENS_BENCH=1 to run the Vite benchmark")
	}
	home, _ := os.UserHomeDir()
	path := filepath.Join(home, ".bun", "bin") + ":" + os.Getenv("PATH")
	if _, err := exec.LookPath("bun"); err != nil {
		if _, err := os.Stat(filepath.Join(home, ".bun", "bin", "bun")); err != nil {
			t.Skip("bun is not installed")
		}
	}
	const modules = 300
	files := map[string]string{
		"web/package.json": `{"name":"bench","private":true,"type":"module","devDependencies":{"vite":"^8.4.0"}}`,
		"web/index.html":   `<!doctype html><html><head><meta name="viewport" content="width=device-width"></head><body><div id="app"></div><script type="module" src="/src/main.js"></script></body></html>`,
		"web/src/theme.js": "export const color = 'rgb(0,0,255)'\n",
		".gitignore":       "node_modules/\nbun.lock\n", // a real project commits its lockfile; here it stays out of the fixture
	}
	var imports, uses strings.Builder
	for i := range modules {
		files[fmt.Sprintf("web/src/parts/part%03d.js", i)] = fmt.Sprintf("export function part%03d(n) { return `<span class=\"p\">${n + %d}</span>` }\n", i, i)
		fmt.Fprintf(&imports, "import { part%03d } from './parts/part%03d.js'\n", i, i)
		fmt.Fprintf(&uses, "part%03d(1), ", i)
	}
	files["web/src/main.js"] = imports.String() + "import { color } from './theme.js'\n" +
		"document.body.style.margin = '0'\n" +
		"document.body.style.background = color\n" +
		"document.body.style.minHeight = '100vh'\n" +
		"document.getElementById('app').innerHTML = [" + uses.String() + "].join('')\n"
	spec := api.ScreensSpec{WebDir: "web", InstallCmd: "bun install", DevCmd: "bunx vite --host 127.0.0.1 --port {port} --strictPort"}
	return newScreensRig(t, spec, map[string]string{"PATH": path}, files)
}

// TestScreensViteStress is TestScreensConcurrencyStress on the Vite app, where a slot that was
// not reset, or a dev server that kept a transform of another request's files, would show the
// wrong color: 6 requests at once, each changing theme.js its own way, on 2 slots.
func TestScreensViteStress(t *testing.T) {
	r := viteRig(t)
	r.capture(screens.Ask{Routes: []string{"/"}, Themes: []string{"light"}, Devices: []string{"desktop"}}, "", 5*time.Minute)
	r.stress("web/src/theme.js", func(c string) string { return "export const color = '" + c + "'\n" }, stressColors[:6], screens.Ask{Routes: []string{"/"}})
}
