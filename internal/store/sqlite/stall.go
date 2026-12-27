package sqlite

import (
	"slices"
	"sync"
	"time"
)

// stallWatch measures, by the wall clock, how long the server itself could not take requests:
// the longest wait for the database's only connection, and the gap between reaper passes. The
// reaper must not expire leases for heartbeats the server could not take (Reap).
type stallWatch struct {
	wall func() time.Time // nil: time.Now; tests inject a fake one

	mu       sync.Mutex
	lastReap time.Time     // when the previous reaper pass asked for the database
	worst    time.Duration // the longest wait for the database since that pass
	// extended is job -> the lease expiry the reaper last set after a stall and how many times
	// in a row it did with no heartbeat in between (a heartbeat moves the expiry).
	extended map[string]extension
}

type extension struct {
	until int64 // ms
	n     int
}

// maxExtensions is how many fresh TTLs in a row a lease gets after stalls with no heartbeat in
// between.
const maxExtensions = 3

func (w *stallWatch) now() time.Time {
	if w.wall != nil {
		return w.wall()
	}
	return time.Now()
}

// waited records that a transaction waited d for the database.
func (w *stallWatch) waited(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.worst = max(w.worst, d)
}

// pass starts a reaper pass that asked for the database at asked and got it now. It returns how
// long the server stalled since the previous pass: the longest of this pass's own wait, any
// transaction's wait, and the gap between the passes beyond the reaper's tick. The first pass
// after a start knows no gap.
func (w *stallWatch) pass(asked time.Time, tick time.Duration) time.Duration {
	got := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	stall := max(w.worst, got.Sub(asked))
	if !w.lastReap.IsZero() {
		stall = max(stall, asked.Sub(w.lastReap)-tick)
	}
	w.lastReap, w.worst = asked, 0
	return stall
}

// extend picks, of the running leases (job -> expiry, ms) about to get the expiry until after a
// stall, the ones that may: not those extended maxExtensions times in a row with no heartbeat
// since. It records the ones it picks, and forgets the jobs not among leases (ended, or a
// heartbeat moved their expiry past until). The ids come sorted.
func (w *stallWatch) extend(leases map[string]int64, until int64) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	next := map[string]extension{}
	var ids []string
	for id, expires := range leases {
		e, ok := w.extended[id]
		if !ok || e.until != expires { // a heartbeat came since (or none was extended yet)
			e = extension{}
		}
		if e.n >= maxExtensions {
			next[id] = e
			continue
		}
		next[id] = extension{until: until, n: e.n + 1}
		ids = append(ids, id)
	}
	w.extended = next
	slices.Sort(ids)
	return ids
}

// stallAfter is how long the server may stall before the reaper gives every lease a fresh TTL:
// a quarter of the TTL, at least 2 s. Heartbeats come every HeartbeatInterval (a sixth of the
// TTL at most), so a shorter stall delays one by less than the TTL has to spare.
func stallAfter(ttl time.Duration) time.Duration {
	return max(2*time.Second, ttl/4)
}

// reapTick is how often the server runs Reap (server.Run).
const reapTick = time.Second
