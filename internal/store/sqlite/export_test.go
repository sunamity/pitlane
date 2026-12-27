package sqlite

import "time"

// WriteTransactions counts the write transactions begun so far.
func (s *Store) WriteTransactions() int64 { return s.writes.Load() }

// SetWallClock sets the clock the store measures its own stalls by (storetest's StallKeepsLeases).
func (s *Store) SetWallClock(now func() time.Time) { s.stall.wall = now }
