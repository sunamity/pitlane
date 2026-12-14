package availability

import (
	"path/filepath"
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.ParseInLocation("Mon 2006-01-02 15:04", s, time.UTC)
	if err != nil {
		panic(err)
	}
	return t
}

func TestSchedule(t *testing.T) {
	s, err := ParseSchedule("Mon-Fri 18:00-08:00, Sat-Sun")
	if err != nil {
		t.Fatal(err)
	}
	for when, want := range map[string]bool{
		"Mon 2026-12-14 12:00": false, "Mon 2026-12-14 18:00": true, "Tue 2026-12-15 07:59": true, "Tue 2026-12-15 08:00": false,
		"Sat 2026-12-19 03:00": true, "Sun 2026-12-20 23:59": true, "Mon 2026-12-14 07:00": false, // Sunday's window is the whole day only
		"Sat 2026-12-19 07:00": true, // Friday's 18:00-08:00 and Saturday both
	} {
		if got := s.In(at(when)); got != want {
			t.Errorf("%s: %v, want %v", when, got, want)
		}
	}
	if n := s.Next(at("Mon 2026-12-14 12:00")); !n.Equal(at("Mon 2026-12-14 18:00")) {
		t.Errorf("next: %v", n)
	}
	if n := s.Next(at("Sun 2026-12-20 12:00")); !n.Equal(at("Mon 2026-12-21 00:00")) {
		t.Errorf("next after the weekend: %v", n)
	}
	// The documented example: all nights and the weekend, Monday morning included.
	doc, err := ParseSchedule("Sun-Fri 18:00-08:00, Sat-Sun")
	if err != nil {
		t.Fatal(err)
	}
	for when, want := range map[string]bool{
		"Mon 2026-12-14 07:00": true, "Mon 2026-12-14 12:00": false, "Fri 2026-12-18 23:00": true,
		"Sat 2026-12-19 12:00": true, "Sun 2026-12-20 12:00": true, "Mon 2026-12-21 07:59": true,
	} {
		if got := doc.In(at(when)); got != want {
			t.Errorf("documented example, %s: %v, want %v", when, got, want)
		}
	}
	if n := doc.Next(at("Sun 2026-12-20 12:00")); !n.Equal(at("Mon 2026-12-21 08:00")) {
		t.Errorf("documented example, next: %v", n)
	}
	for _, bad := range []string{"Mon 25:00-08:00", "Funday", "Mon 08:00-08:00", "Mon 8-9", "Mon 08:00-09:00 extra"} {
		if _, err := ParseSchedule(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	d, _ := ParseSchedule("daily 09:00-17:00")
	if !d.In(at("Wed 2026-12-16 10:00")) || d.In(at("Wed 2026-12-16 17:00")) {
		t.Error("daily")
	}
	if w, _ := ParseSchedule("Fri-Mon"); !w.In(at("Sun 2026-12-20 10:00")) || w.In(at("Tue 2026-12-15 10:00")) {
		t.Error("wrapping day range")
	}
}

func TestFileState(t *testing.T) {
	now := at("Mon 2026-12-14 12:00")
	if st := (File{}).At(now); !st.Available {
		t.Fatal("empty file is available")
	}
	if st := (File{Paused: PauseFinish, Schedule: "daily"}).At(now); st.Available || st.Reason != "paused" || st.Requeue {
		t.Fatalf("paused finish: %+v", st)
	}
	st := (File{Schedule: "Mon-Fri 18:00-08:00"}).At(now)
	if st.Available || st.Reason != "off_schedule" || !st.Requeue || !st.Until.Equal(at("Mon 2026-12-14 18:00")) {
		t.Fatalf("off schedule: %+v", st)
	}
	if st.String() != "off schedule until Mon 18:00" {
		t.Fatal(st.String())
	}
	if st := (File{Schedule: "Mon-Fri 18:00-08:00", OnStop: StopFinish}).At(now); st.Requeue {
		t.Fatal("on_stop finish requeues")
	}

	p := filepath.Join(t.TempDir(), "sub", "availability.yaml")
	if f, err := Load(p); err != nil || f != (File{}) {
		t.Fatalf("missing file: %+v %v", f, err)
	}
	want := File{Paused: PauseNow, Schedule: "Sat-Sun"}
	if err := want.Save(p); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(p); err != nil || got != want {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	if err := (File{Paused: "later"}).Save(p); err == nil {
		t.Fatal("bad paused saved")
	}
}

// A pause with an end ends by itself; then the schedule decides.
func TestPausedUntil(t *testing.T) {
	now := at("Mon 2026-12-14 12:00")
	f := File{Paused: PauseNow, PausedUntil: now.Add(time.Hour).Format(time.RFC3339), Schedule: "Mon 00:00-13:30"}
	if err := f.Validate(); err != nil {
		t.Fatal(err)
	}
	if st := f.At(now); st.Available || st.Reason != "paused" || !st.Requeue || !st.Until.Equal(now.Add(time.Hour)) {
		t.Fatalf("during: %+v", st)
	}
	if st := f.At(now.Add(time.Hour)); !st.Available || !st.Until.Equal(at("Mon 2026-12-14 13:30")) {
		t.Fatalf("after: %+v", st)
	}
	if st := f.At(now.Add(2 * time.Hour)); st.Available || st.Reason != "off_schedule" {
		t.Fatalf("after, off schedule: %+v", st)
	}
	for _, bad := range []File{{PausedUntil: now.Format(time.RFC3339)}, {Paused: PauseNow, PausedUntil: "tomorrow"}} {
		if bad.Validate() == nil {
			t.Errorf("%+v valid", bad)
		}
	}
}
