package cardinal

// Internals exposed to the external test package.

// RowImages returns how many row values the shard's savepoints have saved so far.
func RowImages(s *Shard) uint64 { return s.tx.rowImages }
