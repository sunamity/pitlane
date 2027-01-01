package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
	"github.com/sunamity/pitlane/internal/screens"
)

func screensRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}} {
		if out, err := gitCmd(dir, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	os.MkdirAll(filepath.Join(dir, "web"), 0o755)
	os.WriteFile(filepath.Join(dir, "web/color.txt"), []byte("blue\n"), 0o644)
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "base"}} {
		if out, err := gitCmd(dir, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	os.WriteFile(filepath.Join(dir, "web/color.txt"), []byte("red\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "web/new.txt"), []byte("new\n"), 0o644)
	return dir
}

// pitlane screens sends the work tree's change as a patch on its base, says how long the queue
// is before it waits, and prints the pictures; unavailable exits 5.
func TestScreensCommand(t *testing.T) {
	dir := screensRepo(t)
	f := clienttest.New()
	defer f.Close()
	f.Canned["git.negotiate"] = api.NegotiateResult{Present: true}
	f.Canned["screens.queue"] = api.ScreensQueue{Project: "demo", Slots: 2, Running: 2, Queued: 1, WaitEstimateMs: 5000}
	f.Canned["screens.capture"] = api.ScreensResult{RunID: "scr_1", Worker: "shots", ModeUsed: "fixtures", ElapsedMs: 4200, QueuePosition: 3, QueuedMs: 3100, WaitEstimateMs: 5000,
		Screens: []api.Screen{{Kind: "route", Path: "/", State: "default", Theme: "light", Device: "desktop", ArtifactURL: "https://pl.example/v1/artifacts/art_1"}}}
	ta := newTestApp(t, f)
	if code := ta.run("screens", "--project", "demo", "--repo", dir, "--route", "/", "--theme", "light", "--device", "desktop"); code != ExitOK {
		t.Fatalf("exit %d: %s %s", code, ta.out.String(), ta.errb.String())
	}
	if !strings.Contains(ta.errb.String(), "3 runs ahead on 2 slots of demo, about 5 s") {
		t.Fatalf("no queue note: %s", ta.errb.String())
	}
	if out := ta.out.String(); !strings.Contains(out, "art_1") || !strings.Contains(out, "waited 3.1 s in the queue behind 3 runs") {
		t.Fatalf("output: %s", out)
	}
	calls := f.CallsOf("screens.capture")
	if len(calls) != 1 {
		t.Fatalf("calls %+v", calls)
	}
	var req api.ScreensRequest
	json.Unmarshal(calls[0].Body, &req)
	patch, err := screens.DecodePatch(req.Patch)
	if err != nil || !strings.Contains(patch, "+red") || !strings.Contains(patch, "web/new.txt") || len(req.BaseCommit) != 40 || len(req.Targets) != 1 {
		t.Fatalf("request %+v, patch %q (%v)", req, patch, err)
	}

	for _, code := range []string{api.CodeNoScreenWorker, api.CodeScreensWarming} {
		g := clienttest.New()
		g.Canned["git.negotiate"] = api.NegotiateResult{Present: true}
		g.Canned["screens.queue"] = api.ScreensQueue{Project: "demo"}
		g.Errors["screens.capture"] = api.E(code, "take the screenshots another way", "unavailable")
		ta := newTestApp(t, g)
		if got := ta.run("screens", "--project", "demo", "--repo", dir, "--route", "/", "--json"); got != ExitUnavailable {
			t.Errorf("%s: exit %d, want %d", code, got, ExitUnavailable)
		}
		if !strings.Contains(ta.out.String()+ta.errb.String(), `"next"`) {
			t.Errorf("%s: no next step in the JSON error: %s %s", code, ta.out.String(), ta.errb.String())
		}
		g.Close()
	}
}

// gitCmd runs git in dir with a fixed identity: CI runners have no user.name.
func gitCmd(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	return cmd
}
