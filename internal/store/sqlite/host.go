package sqlite

import (
	"context"
	"slices"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
)

// Host samples (machine.stats) live in memory only: one per machine, the latest. They refill
// within a sample interval after a restart.

// hostWake is how much more memory a host must have available than in its previous sample for
// the new one to count as a scheduling change (it may let a held-back job start). Less room is
// never one: the next decision simply sees it.
const hostWake = 256 << 20

func (s *Store) SetHostStats(ctx context.Context, org, name string, h api.HostStats) error {
	now := s.now()
	h.SampledAt, h.Stale = now.UTC(), false
	s.mu.Lock()
	hosts := s.host[org]
	if hosts == nil {
		hosts = map[string]api.HostStats{}
		s.host[org] = hosts
	}
	prev, had := hosts[name]
	hosts[name] = h
	// The owner paused or resumed it (no sample yet counts as available).
	owner := (had && prev.Availability != nil) != (h.Availability != nil)
	wake := owner || had && moreRoom(prev, h, now) && s.queuedMayUse(org, h)
	if owner {
		s.gen++ // a decision made from the old view (Preempt's idle mark) does not stand
	}
	s.mu.Unlock()
	if wake {
		s.schedNotify.Broadcast()
	}
	return nil
}

// queuedMayUse reports whether the room h leaves may matter to the org's queue, as far as the
// cached scheduler inputs tell (without them, it may): the policy counts the host, and some
// queued job's memory fits what h has available. Hold s.mu.
func (s *Store) queuedMayUse(org string, h api.HostStats) bool {
	c := s.cache[org]
	if c == nil || c.base == nil {
		return true
	}
	if !c.base.set.HostMemory {
		return false
	}
	avail, ok := h.MemAvailable()
	return !ok || slices.ContainsFunc(c.base.queue, func(j sched.Job) bool { return j.Need.Mem <= avail })
}

// moreRoom reports whether next may let a job start that prev held back: prev was fresh and
// knew the host's memory, and next has hostWake more available or no longer says.
func moreRoom(prev, next api.HostStats, now time.Time) bool {
	before, ok := prev.MemAvailable()
	if !ok || now.Sub(prev.SampledAt) >= api.HostStatsStale {
		return false // it held nothing back
	}
	after, ok := next.MemAvailable()
	return !ok || after >= before+hostWake
}

// hostStats is a machine's latest sample as machines.list shows it, nil if none.
func (s *Store) hostStats(org, name string, now time.Time) *api.HostStats {
	s.mu.Lock()
	h, ok := s.host[org][name]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	h.Stale = now.Sub(h.SampledAt) >= api.HostStatsStale
	return &h
}

// hostMem is, per machine of the org with a fresh sample that knows it, the memory its host has
// available (what the scheduler's HostMem takes), and the earliest time one of them goes stale.
func (s *Store) hostMem(org string, now time.Time) (map[string]int64, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int64{}
	var stale time.Time
	for name, h := range s.host[org] {
		if now.Sub(h.SampledAt) >= api.HostStatsStale {
			continue
		}
		if avail, ok := h.MemAvailable(); ok {
			out[name] = avail
			stale = earliest(stale, h.SampledAt.Add(api.HostStatsStale))
		}
	}
	return out, stale
}

// ownerAway is the machines whose owner does not let them take jobs now, as their fresh samples
// say: the scheduler counts them offline, so they hold no reservation and nothing waits for them.
func (s *Store) ownerAway(org string, now time.Time) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out map[string]bool
	for name, h := range s.host[org] {
		if h.Availability != nil && now.Sub(h.SampledAt) < api.HostStatsStale {
			if out == nil {
				out = map[string]bool{}
			}
			out[name] = true
		}
	}
	return out
}

// forgetHost drops a removed machine's sample.
func (s *Store) forgetHost(org, name string) {
	s.mu.Lock()
	delete(s.host[org], name)
	s.mu.Unlock()
}
