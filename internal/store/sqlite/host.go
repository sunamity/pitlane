package sqlite

import (
	"context"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// Host samples (machine.stats) live in memory only: one per machine, the latest. They refill
// within a sample interval after a restart.

// hostWake is how much more memory a host must have available than in its previous sample for
// the new one to count as a scheduling change (it may let a held-back job start). Less room is
// never one: the next decision simply sees it.
const hostWake = 256 << 20

func hostKey(org, name string) string { return org + "/" + name }

func (s *Store) SetHostStats(ctx context.Context, org, name string, h api.HostStats) error {
	now := s.now()
	h.SampledAt, h.Stale = now.UTC(), false
	s.mu.Lock()
	prev, had := s.host[hostKey(org, name)]
	s.host[hostKey(org, name)] = h
	s.mu.Unlock()
	if had && moreRoom(prev, h, now) {
		s.schedNotify.Broadcast()
	}
	return nil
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
	h, ok := s.host[hostKey(org, name)]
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
	for k, h := range s.host {
		name, ok := strings.CutPrefix(k, org+"/")
		if !ok || now.Sub(h.SampledAt) >= api.HostStatsStale {
			continue
		}
		if avail, ok := h.MemAvailable(); ok {
			out[name] = avail
			stale = earliest(stale, h.SampledAt.Add(api.HostStatsStale))
		}
	}
	return out, stale
}

// forgetHost drops a removed machine's sample.
func (s *Store) forgetHost(org, name string) {
	s.mu.Lock()
	delete(s.host, hostKey(org, name))
	s.mu.Unlock()
}
