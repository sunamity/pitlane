package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/availability"
)

func TestAvailabilityCommand(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "agent.yaml")
	os.WriteFile(cfg, []byte("server: http://x\ntoken: t\nname: pc\nbudget: {cpus: 1, memory: 1GiB}\n"), 0o600)
	file := filepath.Join(dir, "availability.yaml")
	run := func(args ...string) string {
		t.Helper()
		ta := newTestApp(t, nil)
		if code := ta.run(append([]string{"availability", "--config", cfg}, args...)...); code != 0 {
			t.Fatalf("%v: %d %s", args, code, ta.errb.String())
		}
		return ta.out.String()
	}
	if out := run(); !strings.Contains(out, "takes jobs") {
		t.Fatalf("status: %s", out)
	}
	if out := run("pause", "--finish"); !strings.Contains(out, "paused by its owner") {
		t.Fatalf("pause: %s", out)
	}
	if f, _ := availability.Load(file); f.Paused != availability.PauseFinish {
		t.Fatalf("file: %+v", f)
	}
	run("pause", "--for", "90m")
	if f, _ := availability.Load(file); f.Paused != availability.PauseNow || f.PausedUntil == "" {
		t.Fatalf("pause --for: %+v", f)
	} else if until, _ := time.Parse(time.RFC3339, f.PausedUntil); until.Sub(time.Now()) < 89*time.Minute || until.Sub(time.Now()) > 91*time.Minute {
		t.Fatalf("pause --for 90m: until %s", f.PausedUntil)
	}
	run("resume")
	if f, _ := availability.Load(file); f.Paused != "" || f.PausedUntil != "" {
		t.Fatalf("resume: %+v", f)
	}
	run("schedule", "Sun-Fri 18:00-08:00, Sat-Sun", "--on-stop", "finish")
	if f, _ := availability.Load(file); f.Paused != "" || f.Schedule != "Sun-Fri 18:00-08:00, Sat-Sun" || f.OnStop != "finish" {
		t.Fatalf("file: %+v", f)
	}
	// What the Mac app reads.
	ta := newTestApp(t, nil)
	if code := ta.run("availability", "--config", cfg, "--json"); code != 0 {
		t.Fatalf("json: %d %s", code, ta.errb.String())
	}
	var js struct {
		Schedule string                `json:"schedule"`
		OnStop   string                `json:"on_stop"`
		Windows  []availability.Window `json:"windows"`
		Until    *time.Time            `json:"until"`
	}
	if err := json.Unmarshal([]byte(ta.out.String()), &js); err != nil || js.OnStop != "finish" || len(js.Windows) != 8 || js.Until == nil {
		t.Fatalf("json: %v %s", err, ta.out.String())
	}
	if w := js.Windows[0]; w.Day != 0 || w.Start != 18*60 || w.End != 8*60 { // Sun-Fri 18:00-08:00 first
		t.Fatalf("first window: %+v", w)
	}
	run("schedule", "--clear")
	if f, _ := availability.Load(file); f != (availability.File{}) {
		t.Fatalf("cleared: %+v", f)
	}
	ta = newTestApp(t, nil)
	if code := ta.run("availability", "--config", cfg, "schedule", "Funday"); code == 0 {
		t.Fatal("bad schedule accepted")
	}
	for _, args := range [][]string{{"resume", "--finish"}, {"resume", "--for", "1h"}, {"pause", "--for", "-1h"}, {"pause", "--for", "0s"}, {"pause", "--for", "500ms"}, {"pause", "--clear"}, {"pause", "--on-stop", "finish"}, {"schedule", "--clear", "--on-stop", "finish"}} {
		ta := newTestApp(t, nil)
		if code := ta.run(append([]string{"availability", "--config", cfg}, args...)...); code == 0 {
			t.Errorf("%v accepted", args)
		}
	}
	// A broken file: status says so, a change writes it afresh.
	os.WriteFile(file, []byte("paused: sometimes\n"), 0o600)
	ta = newTestApp(t, nil)
	if code := ta.run("availability", "--config", cfg); code == 0 {
		t.Fatal("status of a broken file: ok")
	}
	if out := run("pause"); !strings.Contains(out, "paused by its owner") {
		t.Fatalf("pause over a broken file: %s", out)
	}
	if f, err := availability.Load(file); err != nil || f.Paused != availability.PauseNow {
		t.Fatalf("rewritten: %+v %v", f, err)
	}
	// No agent config: no file written somewhere the agent does not read.
	ta = newTestApp(t, nil)
	missing := filepath.Join(dir, "nope", "agent.yaml")
	if code := ta.run("availability", "--config", missing, "pause"); code == 0 || !strings.Contains(ta.errb.String(), "--config") {
		t.Fatalf("missing config: %d %s", code, ta.errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "nope")); err == nil {
		t.Fatal("wrote next to a missing config")
	}
}
