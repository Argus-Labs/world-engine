package world

// Digest returns the digest of the world's current state: the tick number, the entity store with
// its generations, owners, parents, spawn order and free-list order, every table's rows in dense
// order, every singleton, every queue's items in order, and every outbox's messages with their IDs
// and destinations. Derived resources are not state and are not in it. It is a function of the
// state alone, however the world got there, and is the same in every process on the 64-bit
// little-endian platforms the engine runs on (amd64, arm64). It is kept up to date as ticks
// commit, at a cost proportional to what changed.
func (s *World) Digest() uint64 {
	s.ready()
	return s.digest
}

// computeDigest combines the parts of the digest. Each part is kept up to date by its owner, so
// this costs one step per table and singleton, not per row. The parts are summed, each already
// keyed by its wire name, so the result does not depend on the order types were registered in.
func (s *World) computeDigest() uint64 {
	sum := s.ents.digest()

	for _, tbl := range s.tables {
		sum += tbl.base().digest()
	}

	for _, cell := range s.singletons {
		sum += cell.base().digest()
	}

	for _, q := range s.queues {
		sum += q.base().digest()
	}

	for _, box := range s.outboxes {
		sum += box.base().digest()
	}

	return finishDigest(s.tickNum, s.initPending, sum)
}

func finishDigest(tick TickNum, initPending bool, sum uint64) uint64 {
	head := mix(hashK0, uint64(tick))
	if initPending {
		head = mix(head, 1)
	}

	return fold(sum^fold(head, hashK1), hashK3)
}

// RecomputeDigest computes the digest from scratch, reading every row. It always equals Digest;
// tests and fuzzers call it to check that the incremental digest has not drifted.
func (s *World) RecomputeDigest() uint64 {
	s.ready()
	es := s.ents
	saved := es.acc
	es.acc = es.scratchAcc()
	sum := es.digest()
	es.acc = saved

	for _, tbl := range s.tables {
		base := tbl.base()
		kept := base.acc
		base.acc = base.scratchAcc()
		sum += base.digest()
		base.acc = kept
	}

	for _, cell := range s.singletons {
		base := cell.base()
		kept := base.hash
		base.hash = base.scratchHash()
		sum += base.digest()
		base.hash = kept
	}

	for _, q := range s.queues {
		base := q.base()
		keptHash, keptPow := base.hash, base.pow
		base.hash, base.pow = q.scratch()
		sum += base.digest()
		base.hash, base.pow = keptHash, keptPow
	}

	for _, box := range s.outboxes {
		base := box.base()
		kept := base.acc
		base.acc = box.scratchAcc()
		sum += base.digest()
		base.acc = kept
	}

	return finishDigest(s.tickNum, s.initPending, sum)
}
