package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

// Host samples (machine.stats) live in memory only: one per machine, the latest. They refill
// within a sample interval after a restart. Only whether a machine's disk is low (its disk_low
// column, with machine.disk_low and machine.disk_ok) is stored, so a restart does not tell it
// again.

// hostWake is how much more memory a host must have available than in its previous sample for
// the new one to count as a scheduling change (it may let a held-back job start). Less room is
// never one: the next decision simply sees it.
const hostWake = 256 << 20

func (s *Store) SetHostStats(ctx context.Context, org, name string, h api.HostStats) error {
	set, err := settings(ctx, s.db, org)
	if err != nil {
		return err
	}
	floor := store.MinFreeDisk(set)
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
	// The owner paused or resumed it (no sample yet counts as available), or its disk fell below
	// the floor or rose above it.
	owner := (had && prev.Availability != nil) != (h.Availability != nil)
	disk := (had && diskShortOf(prev, floor, now) != nil) != (diskShortOf(h, floor, now) != nil)
	// Its container runtime stopped working or works again.
	sick := (had && sickOf(prev, now) != "") != (h.RuntimeError != "")
	wake := owner || disk || sick || had && moreRoom(prev, h, now) && s.queuedMayUse(org, h) ||
		quieter(set.QuietExtra, name, prev, had, h, now) && s.queuedHasClass(org, set.QuietExtra.Class)
	if owner || disk || sick {
		s.gen++ // a decision made from the old view (Preempt's idle mark) does not stand
	}
	was, known := s.low[org][name]
	wasSick, knownSick := s.sick[org][name]
	s.mu.Unlock()
	if wake {
		s.schedNotify.Broadcast()
	}
	if h.RuntimeError != "" {
		if err := s.reported(ctx, org, name); err != nil {
			return err
		}
	}
	if err := s.latchDisk(ctx, org, name, h, floor, was, known); err != nil {
		return err
	}
	return s.latchHealth(ctx, org, name, h, wasSick, knownSick)
}

// reported counts a report of an unhealthy machine as a call from it: its agent asks for no
// jobs while its runtime is down, but reports every HostStatsInterval, so it stays online, held
// back and shown as unhealthy, not gone. Only then: the server holds such a machine anyway, while
// a healthy one that reports but does not poll (its polls fail) must go offline for the
// scheduler. Back online is a scheduling change, as for a lease poll (TouchMachine).
func (s *Store) reported(ctx context.Context, org, name string) error {
	return s.tx(ctx, func(t *txn) error {
		var last int64
		err := t.QueryRowContext(ctx, `SELECT last_seen FROM machines WHERE org = ? AND name = ?`, org, name).Scan(&last)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // removed meanwhile
		}
		if err != nil {
			return err
		}
		t.sched = t.now.Sub(fromMs(last)) >= store.OnlineWindow
		return t.seen(ctx, org, name)
	})
}

// diskLatch is whether a machine's disk counts as low after a sample with free bytes free (nil:
// not measured), given whether it did before: it becomes low below the floor and has room again
// only DiskRecoverMargin above it, so a disk hovering at the floor gives no stream of events.
// Without a floor nothing is low.
func diskLatch(was bool, free *int64, floor int64) bool {
	switch {
	case floor <= 0:
		return false
	case free == nil:
		return was
	case was:
		return *free < floor+api.DiskRecoverMargin
	}
	return *free < floor
}

// latchDisk records a machine's disk going low or having room again (diskLatch) in its
// disk_low column, with its event. was is the column as last read (known: read at all).
func (s *Store) latchDisk(ctx context.Context, org, name string, h api.HostStats, floor int64, was, known bool) error {
	if !known {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT disk_low FROM machines WHERE org = ? AND name = ?`, org, name).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // removed meanwhile
		}
		if err != nil {
			return err
		}
		was = n == 1
		s.rememberLow(org, name, was)
	}
	low := diskLatch(was, h.DiskFree, floor)
	if low == was {
		return nil
	}
	err := s.tx(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, `UPDATE machines SET disk_low = ? WHERE org = ? AND name = ? AND disk_low = ?`,
			boolInt(low), org, name, boolInt(was))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil // removed, or another sample recorded it
		}
		typ, data := api.EvMachineDiskOK, map[string]any{"min_free_disk": floor}
		if low {
			typ = api.EvMachineDiskLow
		}
		if h.DiskFree != nil {
			data["disk_free"] = *h.DiskFree
		}
		if h.DiskTotal > 0 {
			data["disk_total"] = h.DiskTotal
		}
		return t.emit(ctx, api.Event{Org: org, Type: typ, Machine: name, Data: data})
	})
	if err == nil {
		s.rememberLow(org, name, low)
	}
	return err
}

func (s *Store) rememberLow(org, name string, low bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.low[org] == nil {
		s.low[org] = map[string]bool{}
	}
	s.low[org][name] = low
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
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

// quieter reports whether next may let a quiet extra start on machine name that prev held back:
// q names the machine, next is quiet (load1 below the threshold, memory known), and prev was
// not (missing, stale, loaded or without memory) or next has hostWake more available.
func quieter(q *api.QuietExtra, name string, prev api.HostStats, had bool, next api.HostStats, now time.Time) bool {
	if q == nil || !slices.Contains(q.Machines, name) || !quiet(q, next, now) {
		return false
	}
	return !had || !quiet(q, prev, now) || moreRoom(prev, next, now)
}

// quiet is whether h is a fresh sample with the host's memory and its load1 below q's threshold.
func quiet(q *api.QuietExtra, h api.HostStats, now time.Time) bool {
	_, mem := h.MemAvailable()
	return mem && h.Load1 != nil && *h.Load1 < q.Load1Below && now.Sub(h.SampledAt) < api.HostStatsStale
}

// queuedHasClass reports whether the org's queue may hold a job of class, as far as the cached
// scheduler inputs tell (without them, it may). Hold s.mu.
func (s *Store) queuedHasClass(org, class string) bool {
	c := s.cache[org]
	return c == nil || c.base == nil || slices.ContainsFunc(c.base.queue, func(j sched.Job) bool { return j.Class == class })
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

// hostMem is what a fresh host sample that knows its memory gives the scheduler: the memory
// available (HostMem) and the load1, nil if the sample has none (HostLoad1).
type hostMem struct {
	avail int64
	load1 *float64
}

// hostMem is, per machine of the org with a fresh sample that knows its memory, what it gives the
// scheduler, and the earliest time one of them goes stale.
func (s *Store) hostMem(org string, now time.Time) (map[string]hostMem, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]hostMem{}
	var stale time.Time
	for name, h := range s.host[org] {
		if now.Sub(h.SampledAt) >= api.HostStatsStale {
			continue
		}
		if avail, ok := h.MemAvailable(); ok {
			out[name] = hostMem{avail, h.Load1}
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

// diskShortOf is a sample's free disk for jobs against the floor when a fresh sample shows less
// free than the floor, nil otherwise: a missing or stale measurement never holds a machine back.
func diskShortOf(h api.HostStats, floor int64, now time.Time) *sched.DiskShort {
	if floor <= 0 || h.DiskFree == nil || *h.DiskFree >= floor || now.Sub(h.SampledAt) >= api.HostStatsStale {
		return nil
	}
	return &sched.DiskShort{Free: *h.DiskFree, Floor: floor}
}

// diskShort is the machines of the org that take no new jobs for their disk (diskShortOf), and
// the earliest time one of their samples goes stale.
func (s *Store) diskShort(org string, now time.Time, floor int64) (map[string]sched.DiskShort, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out map[string]sched.DiskShort
	var stale time.Time
	for name, h := range s.host[org] {
		if d := diskShortOf(h, floor, now); d != nil {
			if out == nil {
				out = map[string]sched.DiskShort{}
			}
			out[name] = *d
			stale = earliest(stale, h.SampledAt.Add(api.HostStatsStale))
		}
	}
	return out, stale
}

// forgetHost drops a removed machine's sample.
func (s *Store) forgetHost(org, name string) {
	s.mu.Lock()
	delete(s.host[org], name)
	delete(s.low[org], name)
	delete(s.sick[org], name)
	s.mu.Unlock()
}
