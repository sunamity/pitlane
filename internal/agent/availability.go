package agent

import (
	"context"
	"errors"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/availability"
)

// errOwner stops a job because the machine's owner paused it or its schedule window ended; it is
// reported yielded, and the server requeues it without counting the attempt.
var errOwner = errors.New("stopped for the machine's owner")

// availCheck is how often the agent reads availability.yaml.
var availCheck = 15 * time.Second

// watchAvailability follows the owner's availability.yaml: outside the schedule, or paused, the
// agent takes no jobs, and stops the running ones too unless the owner lets them finish.
func (a *Agent) watchAvailability(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(availCheck):
		}
		a.checkAvailability()
	}
}

// checkAvailability reads availability.yaml once and applies it (Run calls it before the first
// lease poll too). A file that does not read keeps the last setting (paused,
// if none read yet), logged once per error.
func (a *Agent) checkAvailability() {
	if a.availFile == "" {
		return
	}
	f, err := availability.Load(a.availFile)
	if err != nil {
		// Keep the last setting, its schedule still followed: a broken file must not undo a
		// pause. Before any read worked, the owner's choice is unknown: take no jobs until it reads.
		if msg := err.Error(); msg != a.availErr {
			a.logf("availability: %v; keeping the last setting until it reads", err)
			a.availErr = msg
		}
		if a.availLast == nil {
			a.applyAvailability(availability.State{Reason: "paused"})
		} else {
			a.applyAvailability(a.availLast.At(time.Now()))
		}
		return
	}
	a.availErr, a.availLast = "", &f
	a.applyAvailability(f.At(time.Now()))
}

func (a *Agent) applyAvailability(st availability.State) {
	a.mu.Lock()
	was := a.unavail
	if st.Available {
		a.unavail = nil
	} else {
		a.unavail = &st
	}
	changed := (was == nil) != st.Available || (was != nil && (was.Reason != st.Reason || was.Requeue != st.Requeue || !was.Until.Equal(st.Until)))
	var stop []*runningJob
	if !st.Available && st.Requeue {
		for _, rj := range a.running {
			stop = append(stop, rj)
		}
	}
	a.mu.Unlock()
	if changed {
		a.logf("availability: %s", st)
	}
	for _, rj := range stop {
		rj.cancel(errOwner)
	}
	if changed {
		a.signal()
		select { // the server learns it now, not at the next host report
		case a.statsWake <- struct{}{}:
		default:
		}
	}
}

// availabilityStatus is what the agent reports about its owner's choice (nil: takes jobs).
func (a *Agent) availabilityStatus() *api.Availability {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unavail == nil {
		return nil
	}
	out := &api.Availability{State: a.unavail.Reason}
	if !a.unavail.Until.IsZero() {
		u := a.unavail.Until.UTC()
		out.Until = &u
	}
	return out
}
