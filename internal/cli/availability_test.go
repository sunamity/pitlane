package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	run("resume")
	run("schedule", "Mon-Fri 18:00-08:00, Sat-Sun", "--on-stop", "finish")
	if f, _ := availability.Load(file); f.Paused != "" || f.Schedule != "Mon-Fri 18:00-08:00, Sat-Sun" || f.OnStop != "finish" {
		t.Fatalf("file: %+v", f)
	}
	run("schedule", "--clear")
	if f, _ := availability.Load(file); f != (availability.File{}) {
		t.Fatalf("cleared: %+v", f)
	}
	ta := newTestApp(t, nil)
	if code := ta.run("availability", "--config", cfg, "schedule", "Funday"); code == 0 {
		t.Fatal("bad schedule accepted")
	}
}
