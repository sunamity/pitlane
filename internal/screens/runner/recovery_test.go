package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/screens"
)

func blue(t *testing.T, png []byte) bool {
	r, g, b := center(t, png)
	return r == 0 && g == 0 && b == 255
}

// TestCrashRecovery: an agent that died mid-run left a patched slot and its dev server running.
// The next runner on the directory kills the server and the slot's first run starts from a hard
// reset: nothing of the dead run shows.
func TestCrashRecovery(t *testing.T) {
	rp := newRepo(t)
	base := rp.commit("base")
	dir := t.TempDir()
	a, err := New(Config{Dir: dir, Slots: 1, Tabs: 2, Logf: t.Logf, Health: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Dir: dir, Slots: 1, Logf: t.Logf}); err == nil || !strings.Contains(err.Error(), "another agent") {
		t.Fatalf("a second runner on the same directory: %v", err)
	}
	srv := &fakeServer{r: rp, pics: map[int][]byte{}}
	a.Run(context.Background(), srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	if rep, _ := srv.last(); rep.Error != "" {
		t.Fatal(rep.Error)
	}
	// The dead run, as it stood: a patch applied (a tracked change and an ignored file), noted.
	s := a.project("demo").slots[0]
	orphan := s.dev
	os.WriteFile(filepath.Join(s.dir, "web/color.txt"), []byte("rgb(255,0,0)\n"), 0o644)
	os.WriteFile(filepath.Join(s.dir, "web/left.local"), []byte("x\n"), 0o644)
	s.patched = []string{"web/color.txt", "web/left.local"}
	s.saveState()
	a.unlock() // the process is gone; its lock with it. Its dev server is not.
	a.browser.Close()

	b, err := New(Config{Dir: dir, Slots: 1, Tabs: 2, Logf: t.Logf, Health: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	select {
	case <-orphan.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the dead run's dev server is still running")
	}
	b.Run(context.Background(), srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	rep, pics := srv.last()
	if rep.Error != "" || !blue(t, pics[0]) {
		t.Fatalf("after recovery: %+v, blue %v", rep, pics[0] != nil && blue(t, pics[0]))
	}
	if _, err := os.Stat(filepath.Join(s.dir, "web/left.local")); err == nil {
		t.Fatal("the dead patch's ignored file survived")
	}
	if _, err := os.Stat(b.project("demo").slots[0].statePath()); err == nil {
		st, _ := os.ReadFile(b.project("demo").slots[0].statePath())
		if strings.Contains(string(st), "patched") {
			t.Fatalf("state still names patched files: %s", st)
		}
	}
}

// TestRecycle: a slot whose dev server died, or whose reset failed, during a run is recycled
// before the next run: that run finds it up and clean.
func TestRecycle(t *testing.T) {
	rp := newRepo(t)
	base := rp.commit("base")
	r := newRunner(t, 1)
	srv := &fakeServer{r: rp, pics: map[int][]byte{}}
	ctx := context.Background()
	r.Run(ctx, srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	s := r.project("demo").slots[0]

	// The dev server dies during a run: the health check after it fails, the slot is recycled.
	rp.write("web/color.txt", "rgb(255,0,0)\n")
	patch := rp.diff(base)
	rp.git("checkout", "-q", "--", ".")
	first := s.dev
	srv.onReport = func() { screens.KillProcessGroup(s.dev.cmd) }
	r.Run(ctx, srv, work(base, patch, api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	srv.onReport = nil
	if s.dev == first || !s.dev.alive() {
		t.Fatal("the slot was not recycled with a new dev server")
	}
	r.Run(ctx, srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	if rep, pics := srv.last(); rep.Error != "" || !blue(t, pics[0]) {
		t.Fatalf("after recycling: %+v", rep)
	}

	// The reset fails (git's index is locked): the worktree is made again.
	gitdir := strings.TrimSpace(strings.TrimPrefix(readFile(t, filepath.Join(s.dir, ".git")), "gitdir:"))
	srv.onReport = func() { os.WriteFile(filepath.Join(gitdir, "index.lock"), nil, 0o644) }
	r.Run(ctx, srv, work(base, patch, api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	srv.onReport = nil
	if b := readFile(t, filepath.Join(s.dir, "web/color.txt")); !strings.Contains(b, "0,0,255") || !s.dev.alive() {
		t.Fatalf("after a failed reset the slot has color %q, dev up %v", b, s.dev.alive())
	}
	r.Run(ctx, srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	if rep, pics := srv.last(); rep.Error != "" || !blue(t, pics[0]) {
		t.Fatalf("after the worktree was made again: %+v", rep)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
