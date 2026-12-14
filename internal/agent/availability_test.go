package agent

import (
	"context"
	"errors"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/availability"
)

func TestOwnerAvailability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "availability.yaml")
	a := &Agent{availFile: path, logger: log.New(io.Discard, "", 0), running: map[string]*runningJob{}, wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancelCause(context.Background())
	a.running["j1"] = &runningJob{cancel: cancel}

	a.checkAvailability() // no file: takes jobs
	if a.availabilityStatus() != nil {
		t.Fatal("no file: unavailable")
	}
	// Paused, letting jobs finish: no new jobs, the running one goes on.
	availability.File{Paused: availability.PauseFinish}.Save(path)
	a.checkAvailability()
	if st := a.availabilityStatus(); st == nil || st.State != "paused" || ctx.Err() != nil {
		t.Fatalf("pause finish: %+v %v", st, ctx.Err())
	}
	a.mu.Lock()
	unavail := a.unavail != nil
	a.mu.Unlock()
	if !unavail {
		t.Fatal("paused machine has capacity")
	}
	// Off schedule (requeue by default): the running job stops for its owner.
	now := time.Now()
	other := (now.Weekday() + 3) % 7
	availability.File{Schedule: [...]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}[other]}.Save(path)
	a.checkAvailability()
	if st := a.availabilityStatus(); st == nil || st.State != "off_schedule" || st.Until == nil || !errors.Is(context.Cause(ctx), errOwner) {
		t.Fatalf("off schedule: %+v %v", st, context.Cause(ctx))
	}
	// Resumed.
	availability.File{}.Save(path)
	a.checkAvailability()
	if a.availabilityStatus() != nil {
		t.Fatal("resumed: still unavailable")
	}
}
