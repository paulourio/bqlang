package catalog

// StoreStats reports cumulative Store lookup counters. Callers use it to
// measure how much catalog work an operation causes, for example the number
// of disk cache queries per editor change.
type StoreStats struct {
	// GetTableCalls counts calls to GetTable.
	GetTableCalls uint64
	// DiskTableQueries counts single-table SQLite lookups issued against the
	// persistent disk cache, including those made while matching wildcards.
	DiskTableQueries uint64
}

// Stats returns a snapshot of the Store's cumulative lookup counters.
func (s *Store) Stats() StoreStats {
	st := StoreStats{GetTableCalls: s.getTableCalls.Load()}
	if s.disk != nil {
		st.DiskTableQueries = s.disk.tableQueries.Load()
	}

	return st
}
