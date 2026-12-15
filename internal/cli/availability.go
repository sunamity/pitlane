package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/sunamity/pitlane/internal/agent"
	"github.com/sunamity/pitlane/internal/availability"
)

// cmdAvailability is the machine owner's say over when this computer takes jobs: a pause and a
// weekly schedule in availability.yaml next to the agent's config. It needs no server token; the
// agent reads the file within 15 seconds and tells the server.
func (a *App) cmdAvailability(ctx context.Context, args []string) int {
	cf := a.newFlags("availability", "[status | pause [--finish] [--for 2h] | resume | schedule \"Sun-Fri 18:00-08:00, Sat-Sun\" [--on-stop requeue|finish] | schedule --clear]   (on the machine)")
	cfgPath := cf.String("config", agent.DefaultConfigPath(), "the agent's config (availability.yaml sits next to it)")
	finish := cf.Bool("finish", false, "pause: let running jobs finish (default: they go back to the queue now)")
	pauseFor := cf.Duration("for", 0, "pause: end the pause by itself after this long, e.g. 2h (default: until resume)")
	onStop := cf.String("on-stop", "", "schedule: when a window ends, requeue running jobs (default) or let them finish")
	clear := cf.Bool("clear", false, "schedule: remove the schedule (take jobs at any time)")
	rest, code, ok := a.parseExact(cf, args, -1)
	if !ok {
		return code
	}
	// The file must be the one the agent reads: next to its config, which needs to load. A
	// system service runs with root's config, which a plain user's default path is not.
	c, err := agent.LoadConfig(*cfgPath)
	if err != nil {
		return a.fail(cf.c, fmt.Errorf("the agent's config (%w): run this as the user the agent runs as (sudo, for a system service), or pass --config", err))
	}
	path := c.AvailabilityFile
	if path == "" {
		path = filepath.Join(filepath.Dir(*cfgPath), "availability.yaml")
	}
	verb := "status"
	if len(rest) > 0 {
		verb = rest[0]
	}
	nargs := map[string]int{"status": 1, "pause": 1, "resume": 1, "schedule": 2}
	want, known := nargs[verb]
	if !known {
		return a.usageErr(cf, "unknown %q: want status, pause, resume or schedule", verb)
	}
	if verb == "schedule" && *clear {
		want = 1
	}
	if len(rest) > want || (len(rest) < want && verb != "status") {
		return a.usageErr(cf, "%s: wrong number of arguments", verb)
	}
	switch {
	case (*finish || *pauseFor != 0) && verb != "pause":
		return a.usageErr(cf, "--finish and --for go with pause")
	case flagSet(cf.FlagSet, "for") && *pauseFor < time.Second:
		return a.usageErr(cf, "--for must be at least 1s")
	case (*onStop != "" || *clear) && verb != "schedule":
		return a.usageErr(cf, "--on-stop and --clear go with schedule")
	case *onStop != "" && *clear:
		return a.usageErr(cf, "schedule --clear takes no --on-stop")
	}
	f, err := availability.Load(path)
	if err != nil {
		var pe *fs.PathError
		if verb == "status" || errors.As(err, &pe) { // it did not read: rewriting it would lose it
			return a.fail(cf.c, err)
		}
		// A change rewrites it: a broken file is no reason to keep the owner from pausing.
		fmt.Fprintf(a.Stderr, "warning: %v; writing it afresh\n", err)
		f = availability.File{}
	}
	switch verb {
	case "pause":
		f.Paused, f.PausedUntil = availability.PauseNow, ""
		if *finish {
			f.Paused = availability.PauseFinish
		}
		if *pauseFor > 0 {
			f.PausedUntil = time.Now().Add(*pauseFor).Truncate(time.Second).Format(time.RFC3339)
		}
	case "resume":
		f.Paused, f.PausedUntil = "", ""
	case "schedule":
		if *clear {
			f.Schedule, f.OnStop = "", ""
		} else {
			f.Schedule = rest[1]
		}
		if *onStop != "" {
			f.OnStop = *onStop
		}
	}
	if verb != "status" {
		if err := f.Save(path); err != nil {
			return a.fail(cf.c, fmt.Errorf("%s: %w", path, err))
		}
	}
	st := f.At(time.Now())
	if cf.c.json {
		// The Mac app reads this: windows for its grid, so it parses no schedule of its own.
		sched, _ := availability.ParseSchedule(f.Schedule) // Load validated it
		out := map[string]any{"file": path, "paused": f.Paused, "paused_until": f.PausedUntil, "schedule": f.Schedule, "on_stop": f.OnStop,
			"available": st.Available, "reason": st.Reason, "requeue": st.Requeue, "windows": sched.Windows()}
		if !st.Until.IsZero() {
			out["until"] = st.Until
		}
		a.printJSON(out)
		return 0
	}
	fmt.Fprintf(a.Stdout, "This machine %s.\n", st)
	if f.Paused == availability.PauseNow && verb == "pause" {
		fmt.Fprintln(a.Stdout, "Running jobs go back to the queue within 15 seconds.")
	}
	if f.Schedule != "" {
		stop := "go back to the queue"
		if f.OnStop == availability.StopFinish {
			stop = "finish"
		}
		fmt.Fprintf(a.Stdout, "Schedule (local time): %s; when a window ends, running jobs %s.\n", f.Schedule, stop)
	}
	fmt.Fprintf(a.Stdout, "(%s)\n", path)
	return 0
}

// flagSet reports whether the flag name was given.
func flagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}
