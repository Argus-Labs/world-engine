package replica

// Internals exposed to the external test package.

// GroupRecords returns how many groups b keeps a record for.
func GroupRecords(b *Builder) int {
	n := 0

	for _, id := range b.idents {
		if id.group {
			n++
		}
	}

	return n
}
