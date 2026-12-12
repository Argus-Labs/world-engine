package cardinal

// Internals exposed to the external test package.

// RowImages returns how many row values the shard's savepoints have saved so far.
func RowImages(s *Shard) uint64 { return s.tx.rowImages }

// OutboxUse returns what the shard's limiter counts for each destination: messages and bytes. It
// returns nil for a shard without limits.
func OutboxUse(s *Shard) map[Address][2]int {
	if s.limit == nil {
		return nil
	}

	out := make(map[Address][2]int, len(s.limit.use))
	for to, use := range s.limit.use {
		out[to] = [2]int{use.count, use.bytes}
	}

	return out
}
