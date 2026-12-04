package sqlite

// WriteTransactions counts the write transactions begun so far.
func (s *Store) WriteTransactions() int64 { return s.writes.Load() }
