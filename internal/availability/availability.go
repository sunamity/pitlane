// Package availability is the machine owner's say over when their computer takes jobs: a pause
// and a weekly schedule in a small file on the machine (availability.yaml), which the agent reads
// and `pitlane availability` (or the Windows `pitlane` command) writes. No server token is
// needed: the owner controls the machine, the agent obeys and tells the server.
package availability

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// File is availability.yaml.
type File struct {
	// Paused stops new jobs: "" (not paused), "now" (running jobs go back to the queue at once)
	// or "finish" (running jobs finish first).
	Paused string `yaml:"paused,omitempty"`
	// PausedUntil ends the pause by itself (RFC 3339, e.g. 2026-12-15T08:00:00+01:00); empty:
	// until resumed. Kept in the file so the pause ends even with nothing else running.
	PausedUntil string `yaml:"paused_until,omitempty"`
	// Schedule is when the machine takes jobs, in its local time, e.g.
	// "Sun-Fri 18:00-08:00, Sat-Sun". Empty: always.
	Schedule string `yaml:"schedule,omitempty"`
	// OnStop is what happens to running jobs when a schedule window ends: "requeue" (default:
	// they go back to the queue and the computer is free on time) or "finish".
	OnStop string `yaml:"on_stop,omitempty"`
}

// Paused values and OnStop values.
const (
	PauseNow    = "now"
	PauseFinish = "finish"
	StopRequeue = "requeue"
	StopFinish  = "finish"
)

// Validate checks the file's values.
func (f File) Validate() error {
	switch f.Paused {
	case "", PauseNow, PauseFinish:
	default:
		return fmt.Errorf("paused %q: want now or finish (or nothing)", f.Paused)
	}
	if f.PausedUntil != "" {
		if f.Paused == "" {
			return fmt.Errorf("paused_until %q without paused", f.PausedUntil)
		}
		if _, err := time.Parse(time.RFC3339, f.PausedUntil); err != nil {
			return fmt.Errorf("paused_until %q: want a time like 2026-12-15T08:00:00+01:00", f.PausedUntil)
		}
	}
	switch f.OnStop {
	case "", StopRequeue, StopFinish:
	default:
		return fmt.Errorf("on_stop %q: want requeue or finish", f.OnStop)
	}
	_, err := ParseSchedule(f.Schedule)
	return err
}

// Load reads path; a missing file is an empty one (always available).
func Load(path string) (File, error) {
	var f File
	b, err := readSmall(path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if err := yaml.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("%s: %w", path, err)
	}
	if err := f.Validate(); err != nil {
		return f, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// maxSize caps what Load reads: the file is a few lines.
const maxSize = 64 << 10

// readSmall reads path if it is a regular file of at most maxSize bytes.
func readSmall(path string) ([]byte, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(fh, maxSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxSize {
		return nil, fmt.Errorf("%s: larger than %d KiB", path, maxSize>>10)
	}
	return b, nil
}

// Save writes path through a temporary file next to it.
func (f File) Save(path string) error {
	if err := f.Validate(); err != nil {
		return err
	}
	b, err := yaml.Marshal(f)
	if err != nil {
		return err
	}
	b = append([]byte("# When this machine takes Pitlane jobs: pitlane availability --help\n"), b...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".availability-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// State is the machine's availability at a moment.
type State struct {
	Available bool
	Reason    string    // "paused" or "off_schedule" when not available
	Until     time.Time // when it changes by itself: the schedule, or the pause's end (zero: not)
	Requeue   bool      // running jobs go back to the queue (not available only)
}

// At is the file's state at t (in t's location: the machine's local time).
func (f File) At(t time.Time) State {
	if f.Paused != "" {
		until, _ := time.Parse(time.RFC3339, f.PausedUntil)
		if until.IsZero() || t.Before(until) {
			return State{Reason: "paused", Requeue: f.Paused == PauseNow, Until: until.In(t.Location())}
		}
		// The pause is over: the schedule decides.
	}
	s, err := ParseSchedule(f.Schedule)
	if err != nil || s == nil {
		return State{Available: true}
	}
	in := s.In(t)
	st := State{Available: in, Until: s.Next(t)}
	if !in {
		st.Reason, st.Requeue = "off_schedule", f.OnStop != StopFinish
	}
	return st
}

// Schedule is a set of weekly windows.
type Schedule []window

type window struct {
	day        time.Weekday
	start, end int // minutes from midnight; end <= start runs past midnight into the next day
}

var dayNames = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday,
	"wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

// ParseSchedule parses "Sun-Fri 18:00-08:00, Sat-Sun": comma-separated entries, each days
// (Mon, Mon-Fri, Sat-Sun, daily) and optionally a time range; without one, the whole day. A
// range that ends at or before its start runs past midnight: "Mon 22:00-06:00" is Monday 22:00
// to Tuesday 06:00. An empty spec is nil: always.
func ParseSchedule(spec string) (Schedule, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	var s Schedule
	for _, entry := range strings.Split(spec, ",") {
		f := strings.Fields(entry)
		if len(f) == 0 || len(f) > 2 {
			return nil, fmt.Errorf("schedule entry %q: want days and an optional time range, e.g. Mon-Fri 18:00-08:00", strings.TrimSpace(entry))
		}
		days, err := parseDays(f[0])
		if err != nil {
			return nil, err
		}
		start, end := 0, 24*60
		if len(f) == 2 {
			a, b, ok := strings.Cut(f[1], "-")
			if !ok {
				return nil, fmt.Errorf("schedule time %q: want HH:MM-HH:MM", f[1])
			}
			if start, err = parseClock(a); err != nil {
				return nil, err
			}
			if end, err = parseClock(b); err != nil {
				return nil, err
			}
			if start == end {
				return nil, fmt.Errorf("schedule time %q is empty; leave the time out for the whole day", f[1])
			}
		}
		for _, d := range days {
			s = append(s, window{d, start, end})
		}
	}
	return s, nil
}

func parseDays(s string) ([]time.Weekday, error) {
	l := strings.ToLower(s)
	if l == "daily" || l == "everyday" || l == "mon-sun" {
		return []time.Weekday{0, 1, 2, 3, 4, 5, 6}, nil
	}
	a, b, isRange := strings.Cut(l, "-")
	from, ok1 := dayNames[short(a)]
	to, ok2 := from, true
	if isRange {
		to, ok2 = dayNames[short(b)]
	}
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("schedule days %q: want Mon, Mon-Fri, Sat-Sun or daily", s)
	}
	var out []time.Weekday
	for d := from; ; d = (d + 1) % 7 {
		out = append(out, d)
		if d == to {
			return out, nil
		}
	}
}

func short(s string) string {
	if len(s) > 3 {
		return s[:3]
	}
	return s
}

func parseClock(s string) (int, error) {
	h, m, ok := strings.Cut(s, ":")
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if !ok || err1 != nil || err2 != nil || hh < 0 || hh > 24 || mm < 0 || mm > 59 || (hh == 24 && mm != 0) {
		return 0, fmt.Errorf("schedule time %q: want HH:MM, 00:00 to 24:00", s)
	}
	return hh*60 + mm, nil
}

// In reports whether t falls in a window.
func (s Schedule) In(t time.Time) bool {
	mins := t.Hour()*60 + t.Minute()
	today, yesterday := t.Weekday(), (t.Weekday()+6)%7
	for _, w := range s {
		if w.end > w.start {
			if w.day == today && mins >= w.start && mins < w.end {
				return true
			}
			continue
		}
		// Past midnight: from start on its day to end on the next.
		if (w.day == today && mins >= w.start) || (w.day == yesterday && mins < w.end) {
			return true
		}
	}
	return false
}

// Window is one weekly window, for display (the Mac app's grid): Day 0 is Sunday; Start and
// End are minutes from midnight, End <= Start running past midnight into the next day.
type Window struct {
	Day   int `json:"day"`
	Start int `json:"start"`
	End   int `json:"end"`
}

// Windows lists the schedule's windows.
func (s Schedule) Windows() []Window {
	out := make([]Window, 0, len(s))
	for _, w := range s {
		out = append(out, Window{int(w.day), w.start, w.end})
	}
	return out
}

// Next is the next minute after t at which In changes, within a week (zero: never).
func (s Schedule) Next(t time.Time) time.Time {
	now := s.In(t)
	m := t.Truncate(time.Minute)
	for i := 1; i <= 7*24*60; i++ {
		c := m.Add(time.Duration(i) * time.Minute)
		if s.In(c) != now {
			return c
		}
	}
	return time.Time{}
}

// String is the schedule's state in words, e.g. "off schedule until Mon 18:00".
func (st State) String() string {
	until := ""
	if !st.Until.IsZero() {
		until = " until " + st.Until.Format("Mon 15:04")
	}
	switch {
	case st.Available:
		return "takes jobs" + until
	case st.Reason == "paused":
		return "paused by its owner" + until
	}
	return "off schedule" + until
}
