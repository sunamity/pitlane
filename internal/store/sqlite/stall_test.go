package sqlite

import (
	"testing"
	"time"
)

// What counts as the server stalling: any transaction's wait for the database, the reaper's own
// wait, and a late pass. Each pass starts the count again.
func TestStallWatch(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	w := &stallWatch{wall: func() time.Time { return now }}
	if got := w.pass(now, reapTick); got != 0 {
		t.Fatalf("first pass: %s", got)
	}
	now = now.Add(reapTick)
	w.waited(9 * time.Second) // a heartbeat waited 9 s for the database
	if got := w.pass(now, reapTick); got != 9*time.Second {
		t.Fatalf("a transaction's wait: %s", got)
	}
	now = now.Add(reapTick)
	if got := w.pass(now, reapTick); got != 0 {
		t.Fatalf("counted again: %s", got)
	}
	asked := now.Add(reapTick)
	now = asked.Add(48 * time.Second) // the reaper itself waited 48 s
	if got := w.pass(asked, reapTick); got != 48*time.Second {
		t.Fatalf("the reaper's own wait: %s", got)
	}
	now = asked.Add(20 * time.Second) // the next pass comes 20 s after that one asked
	if got := w.pass(now, reapTick); got != 19*time.Second {
		t.Fatalf("a late pass: %s", got)
	}
	if stallAfter(30*time.Second) != 7500*time.Millisecond || stallAfter(time.Second) != 2*time.Second {
		t.Fatal("stallAfter")
	}
}

// After stalls, a lease gets maxExtensions fresh TTLs in a row with no heartbeat; a heartbeat
// (its expiry moved) starts the count again, and jobs no longer running are forgotten.
func TestStallExtendBound(t *testing.T) {
	w := &stallWatch{}
	until := int64(1000)
	expires := map[string]int64{"a": 900, "b": 900}
	for i := 1; i <= maxExtensions; i++ {
		if got := w.extend(expires, until); len(got) != 2 || got[0] != "a" || got[1] != "b" {
			t.Fatalf("extension %d: %v", i, got)
		}
		expires = map[string]int64{"a": until, "b": until}
		if i == 2 {
			expires["b"] = until + 5 // b heartbeats
		}
		until += 1000
	}
	got := w.extend(expires, until)
	if len(got) != 1 || got[0] != "b" {
		t.Fatalf("a has had %d with no heartbeat, b heartbeated: %v", maxExtensions, got)
	}
	w.extend(map[string]int64{}, until+1000)
	if len(w.extended) != 0 {
		t.Fatalf("not forgotten: %v", w.extended)
	}
}
