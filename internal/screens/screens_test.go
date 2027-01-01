package screens

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"slices"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

func TestCheckSpec(t *testing.T) {
	ok := api.ScreensSpec{WebDir: "web", DevCmd: "vite --port {port}", DBTemplate: "seed_db", DBPaths: []string{"db/**"},
		ReadySelector: `[data-sidebar="sidebar"]`, LoadingSelector: ".skeleton", ReadyTimeoutMs: 20000, PrimeRoutes: []string{"/dashboard"},
		Headers: map[string]string{"X-App-State": "{state}"}, FixtureEnv: map[string]string{"APP_FIXTURES": "1"}}
	if errs := CheckSpec(ok); len(errs) != 0 {
		t.Fatalf("a good spec: %v", errs)
	}
	for _, c := range []struct {
		spec api.ScreensSpec
		want string
	}{
		{api.ScreensSpec{}, "dev_cmd is required"},
		{api.ScreensSpec{DevCmd: "vite"}, "must use {port}"},
		{api.ScreensSpec{DevCmd: "x {port}", StorybookCmd: "sb"}, "storybook_cmd must use {port}"},
		{api.ScreensSpec{DevCmd: "x {port}", WebDir: "../up"}, "web_dir"},
		{api.ScreensSpec{DevCmd: "x {port}", WebDir: "/abs"}, "web_dir"},
		{api.ScreensSpec{DevCmd: "x {port}", HealthPath: "health"}, "health_path"},
		{api.ScreensSpec{DevCmd: "x {port}", DBTemplate: `x"; DROP DATABASE y; --`}, "db_template"},
		{api.ScreensSpec{DevCmd: "x {port}", Env: map[string]string{"PITLANE_TOKEN": "x"}}, "PITLANE_"},
		{api.ScreensSpec{DevCmd: "x {port}", Headers: map[string]string{"Bad Header": "x"}}, "header name"},
		{api.ScreensSpec{DevCmd: "x {port}", StoryPath: "/iframe.html"}, "{story}"},
		{api.ScreensSpec{DevCmd: "x {port}", SettleMs: 99999}, "settle_ms"},
		{api.ScreensSpec{DevCmd: "x {port}", InstallOn: []string{"../x"}}, "install_on"},
		{api.ScreensSpec{DevCmd: "x {port}", ReadyTimeoutMs: 120000}, "ready_timeout_ms"},
		{api.ScreensSpec{DevCmd: "x {port}", ReadySelector: "nav\nmain"}, "ready_selector"},
		{api.ScreensSpec{DevCmd: "x {port}", PrimeRoutes: []string{"dashboard"}}, "prime_routes"},
		{api.ScreensSpec{DevCmd: "x {port}", PrimeRoutes: make([]string, 17)}, "at most 16"},
	} {
		errs := CheckSpec(c.spec)
		if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, c.want) }) {
			t.Errorf("%+v: errors %v, want one with %q", c.spec, errs, c.want)
		}
	}
}

func TestWithDefaults(t *testing.T) {
	s := WithDefaults(api.ScreensSpec{DevCmd: "x {port}", WebDir: "web/"})
	if s.WebDir != "web" || s.HealthPath != "/" || s.SettleMs != DefaultSettleMs || s.StoryPath != DefaultStoryPath ||
		s.ReadyTimeoutMs != DefaultReadyTimeoutMs || s.LoadingSelector != DefaultLoadingSelector {
		t.Fatalf("%+v", s)
	}
	if own := WithDefaults(api.ScreensSpec{DevCmd: "x {port}", LoadingSelector: ".skeleton"}); own.LoadingSelector != ".skeleton" {
		t.Fatalf("a spec's loading_selector replaces the default: %q", own.LoadingSelector)
	}
	if s.Headers["X-Pitlane-Screen-State"] != "{state}" || len(s.Headers) != 3 {
		t.Fatalf("headers %v", s.Headers)
	}
	if !slices.Contains(s.InstallOn, "package.json") || !slices.Contains(s.InstallOn, "web/bun.lock") {
		t.Fatalf("install_on %v", s.InstallOn)
	}
	own := WithDefaults(api.ScreensSpec{DevCmd: "x {port}", Headers: map[string]string{"X-App": "{state}"}})
	if len(own.Headers) != 1 {
		t.Fatalf("a spec's own headers replace the defaults: %v", own.Headers)
	}
}

const patch = `diff --git a/web/src/a.tsx b/web/src/a.tsx
index 1111111111111111111111111111111111111111..2222222222222222222222222222222222222222 100644
--- a/web/src/a.tsx
+++ b/web/src/a.tsx
@@ -1 +1 @@
-a
+b
diff --git a/supabase/migrations/001.sql b/supabase/migrations/001.sql
new file mode 100644
index 0000000000000000000000000000000000000000..3333333333333333333333333333333333333333
--- /dev/null
+++ b/supabase/migrations/001.sql
@@ -0,0 +1 @@
+select 1;
diff --git a/old.txt b/old.txt
deleted file mode 100644
--- a/old.txt
+++ /dev/null
@@ -1 +0,0 @@
-x
diff --git a/img.png b/img.png
index 1111111111111111111111111111111111111111..2222222222222222222222222222222222222222 100644
GIT binary patch
literal 1
Ic${0000

diff --git a/"with space.txt" b/"with space.txt"
--- "a/with space.txt"
+++ "b/with space.txt"
@@ -1 +1 @@
-a
+b
`

func TestPatchFilesAndMode(t *testing.T) {
	files := PatchFiles(patch)
	want := []string{"img.png", "old.txt", "supabase/migrations/001.sql", "web/src/a.tsx", "with space.txt"}
	for _, w := range want {
		if !slices.Contains(files, w) {
			t.Fatalf("files %q lack %q", files, w)
		}
	}
	s := api.ScreensSpec{DBTemplate: "seed", DBPaths: []string{"supabase/migrations/**", "**/*.server.ts"}}
	if m, err := ResolveMode("auto", s, files); err != nil || m != api.ScreensDB {
		t.Fatalf("auto with a migration: %q %v", m, err)
	}
	if m, _ := ResolveMode("auto", s, []string{"web/src/a.tsx"}); m != api.ScreensFixtures {
		t.Fatalf("auto without: %q", m)
	}
	if m, _ := ResolveMode("", s, []string{"web/src/routes/x.server.ts"}); m != api.ScreensDB {
		t.Fatalf("a .server.ts file at depth: %q", m)
	}
	if m, _ := ResolveMode("fixtures", s, files); m != api.ScreensFixtures {
		t.Fatalf("explicit fixtures: %q", m)
	}
	if _, err := ResolveMode("db", api.ScreensSpec{}, nil); err == nil {
		t.Fatal("db without db_template")
	}
	if _, err := ResolveMode("auto", api.ScreensSpec{DBPaths: []string{"**"}}, []string{"x"}); err == nil {
		t.Fatal("auto picking db without db_template must say so")
	}
	if _, err := ResolveMode("turbo", s, nil); err == nil {
		t.Fatal("unknown mode")
	}
}

func TestMatchGlob(t *testing.T) {
	for _, c := range []struct {
		g, p string
		ok   bool
	}{
		{"supabase/migrations/**", "supabase/migrations/001.sql", true},
		{"supabase/migrations/**", "supabase/migrations/a/b.sql", true},
		{"supabase/migrations/**", "supabase/seed.sql", false},
		{"**/*.server.ts", "a.server.ts", true},
		{"**/*.server.ts", "web/src/x/a.server.ts", true},
		{"**/*.server.ts", "web/src/a.server.tsx", false},
		{"db/*.sql", "db/x/y.sql", false},
	} {
		if got := MatchGlob(c.g, c.p); got != c.ok {
			t.Errorf("MatchGlob(%q, %q) = %v", c.g, c.p, got)
		}
	}
}

func TestPatchEncoding(t *testing.T) {
	for _, in := range []string{"", patch} {
		enc := EncodePatch(in)
		got, err := DecodePatch(enc)
		if err != nil || got != in {
			t.Fatalf("round trip: %v", err)
		}
	}
	if got, err := DecodePatch(patch); err != nil || got != patch {
		t.Fatalf("a plain diff: %v", err)
	}
	if _, err := DecodePatch("not a patch at all"); err == nil {
		t.Fatal("garbage decoded")
	}
	if _, err := DecodePatch("aGVsbG8="); err == nil {
		t.Fatal("base64 that is not gzip decoded")
	}
}

func TestCheckTarget(t *testing.T) {
	tg := api.ScreenTarget{Kind: "route", Path: "/dashboard/invoices?x=1", Theme: "dark", Device: "mobile"}
	if err := CheckTarget(&tg); err != nil || tg.State != "default" || tg.Viewport.Width != 390 {
		t.Fatalf("%+v %v", tg, err)
	}
	for _, bad := range []api.ScreenTarget{
		{Kind: "route", Path: "https://evil.example/", Theme: "light", Device: "desktop"},
		{Kind: "route", Path: "//evil.example/", Theme: "light", Device: "desktop"},
		{Kind: "route", Path: "relative", Theme: "light", Device: "desktop"},
		{Kind: "story", Path: "a b", Theme: "light", Device: "desktop"},
		{Kind: "page", Path: "/", Theme: "light", Device: "desktop"},
		{Kind: "route", Path: "/", Theme: "sepia", Device: "desktop"},
		{Kind: "route", Path: "/", Theme: "light", Device: "watch"},
		{Kind: "route", Path: "/", State: "../x", Theme: "light", Device: "desktop"},
		{Kind: "route", Path: "/", Theme: "light", Device: "desktop", ClosureHash: "abc"},
		{Kind: "route", Path: "/", Theme: "light", Device: "desktop", Viewport: &api.Viewport{Width: 10, Height: 10}},
	} {
		if err := CheckTarget(&bad); err == nil {
			t.Errorf("%+v passed", bad)
		}
	}
}

func TestCacheKey(t *testing.T) {
	tg := api.ScreenTarget{Kind: "route", Path: "/a", State: "default", Theme: "light", Device: "desktop", Viewport: &api.Viewport{Width: 1440, Height: 960}}
	in := KeyInputs{Project: "p", Version: 1, Target: tg, Mode: "fixtures", BaseCommit: "c1", Patch: "diff"}
	k := CacheKey(in)
	if !strings.HasPrefix(k, "sha256:") || len(k) != 7+64 || CacheKey(in) != k {
		t.Fatalf("key %q", k)
	}
	changes := []func(*KeyInputs){
		func(i *KeyInputs) { i.Project = "q" },
		func(i *KeyInputs) { i.Version = 2 },
		func(i *KeyInputs) { i.Target.Path = "/b" },
		func(i *KeyInputs) { i.Target.State = "empty" },
		func(i *KeyInputs) { i.Target.Theme = "dark" },
		func(i *KeyInputs) { i.Target.Device = "mobile" },
		func(i *KeyInputs) { i.Target.Viewport = &api.Viewport{Width: 1441, Height: 960} },
		func(i *KeyInputs) { i.Mode = "db" },
		func(i *KeyInputs) { i.Flow = "click()" },
		func(i *KeyInputs) { i.BaseCommit = "c2" },
		func(i *KeyInputs) { i.Patch = "other" },
		func(i *KeyInputs) { i.Target.Kind = "story" },
	}
	for n, ch := range changes {
		c := in
		ch(&c)
		if CacheKey(c) == k {
			t.Errorf("change %d kept the key", n)
		}
	}
	// With a closure hash the key is the target's content, whatever the commit and patch.
	a, b := in, in
	a.Target.ClosureHash, b.Target.ClosureHash = strings.Repeat("a", 64), "sha256:"+strings.Repeat("a", 64)
	b.BaseCommit, b.Patch = "c9", "else"
	if CacheKey(a) != CacheKey(b) {
		t.Fatal("the same closure hash gave two keys")
	}
	// Length prefixes: moving a character between fields is another key.
	x, y := in, in
	x.Project, x.Target.Path = "ab", "/c"
	y.Project, y.Target.Path = "a", "b/c"
	if CacheKey(x) == CacheKey(y) {
		t.Fatal("fields run into each other")
	}
}

func TestHeadersAndURL(t *testing.T) {
	s := WithDefaults(api.ScreensSpec{DevCmd: "x {port}", Headers: map[string]string{"X-S": "{state}", "X-T": "{theme}", "X-D": "{db}"},
		Query: map[string]string{"__screen_state": "{state}", "__db": "{db}"}})
	h := Headers(s, Vars{State: "empty", Theme: "dark"})
	if h["X-S"] != "empty" || h["X-T"] != "dark" {
		t.Fatalf("%v", h)
	}
	if _, ok := h["X-D"]; ok {
		t.Fatal("a {db} header without a database")
	}
	if Headers(s, Vars{DB: "job_x"})["X-D"] != "job_x" {
		t.Fatal("db header")
	}
	u := PageURL("http://127.0.0.1:5000", s, api.WorkTarget{Kind: "route", Path: "/a?b=1"}, Vars{State: "empty"})
	if u != "http://127.0.0.1:5000/a?__screen_state=empty&b=1" {
		t.Fatalf("route url %s", u)
	}
	u = PageURL("http://127.0.0.1:6006", s, api.WorkTarget{Kind: "story", Path: "button--primary"}, Vars{State: "default"})
	if u != "http://127.0.0.1:6006/iframe.html?__screen_state=default&id=button--primary&viewMode=story" {
		t.Fatalf("story url %s", u)
	}
	if DBName("job_", "scr_AB-c") != "job_scr_ab_c" {
		t.Fatal(DBName("job_", "scr_AB-c"))
	}
}

func TestTargets(t *testing.T) {
	ts := Targets(Ask{Routes: []string{"/a", "/b"}, Stories: []string{"s1"}, Closures: map[string]string{"/b": "h"}})
	if len(ts) != 3*1*2*2 {
		t.Fatalf("%d targets", len(ts))
	}
	first := ts[0]
	if first.Path != "/a" || first.State != "default" || first.Theme != "light" || first.Device != "desktop" || ts[1].Device != "mobile" || ts[2].Theme != "dark" {
		t.Fatalf("order: %+v", ts[:3])
	}
	if ts[4].Path != "/b" || ts[4].ClosureHash != "h" || ts[8].Kind != "story" {
		t.Fatalf("%+v %+v", ts[4], ts[8])
	}
	one := Targets(Ask{Routes: []string{"/a"}, States: []string{"empty", "error"}, Themes: []string{"dark"}, Devices: []string{"mobile"}})
	if len(one) != 2 || one[1].State != "error" {
		t.Fatalf("%+v", one)
	}
}

func pngOf(t *testing.T, w, h int, paint func(x, y int) color.Color) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, paint(x, y))
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

func TestDiff(t *testing.T) {
	white := func(x, y int) color.Color { return color.White }
	a := pngOf(t, 10, 10, white)
	pct, d, err := Diff(a, a)
	if err != nil || pct != 0 || d != nil {
		t.Fatalf("same: %v %v %v", pct, d, err)
	}
	// Antialiasing-sized noise does not count.
	noisy := pngOf(t, 10, 10, func(x, y int) color.Color { return color.NRGBA{250, 252, 255, 255} })
	if pct, _, _ := Diff(a, noisy); pct != 0 {
		t.Fatalf("noise counted: %v", pct)
	}
	b := pngOf(t, 10, 10, func(x, y int) color.Color {
		if x < 5 && y < 2 {
			return color.Black
		}
		return color.White
	})
	pct, d, err = Diff(a, b)
	if err != nil || pct != 10 || d == nil {
		t.Fatalf("10 of 100: %v %v", pct, err)
	}
	img, _ := png.Decode(bytes.NewReader(d))
	if r, g, bl, _ := img.At(0, 0).RGBA(); r>>8 != 255 || g != 0 || bl != 0 {
		t.Fatal("a changed pixel is not red")
	}
	// A taller picture: the extra rows differ.
	tall := pngOf(t, 10, 20, white)
	if pct, _, _ := Diff(a, tall); pct != 50 {
		t.Fatalf("size change: %v", pct)
	}
	if _, _, err := Diff([]byte("x"), a); err == nil {
		t.Fatal("not a png")
	}
}
