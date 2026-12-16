package world

import (
	"fmt"
	"slices"
)

// Checkpoint is an in-memory copy of a world's whole state. State is value-closed, so the copy is
// a plain copy of every row: it shares nothing a later tick could write.
type Checkpoint struct {
	world       *World
	tick        TickNum
	digest      uint64
	initPending bool

	// The slots carry their parent, sibling and owner links, so the lists come back with them.
	slots  []entitySlot
	free   []uint32
	seq    uint64
	entAcc uint64

	tables     []tableCheckpoint
	singletons []singletonCheckpoint
	queues     []queueCheckpoint
	outboxes   []outboxCheckpoint
}

// Tick returns the tick the checkpoint was taken at.
func (c *Checkpoint) Tick() TickNum {
	return c.tick
}

// Digest returns the world's digest when the checkpoint was taken.
func (c *Checkpoint) Digest() uint64 {
	return c.digest
}

// Checkpoint copies the world's current state. Restore puts it back.
func (s *World) Checkpoint() *Checkpoint {
	s.enter()
	defer s.leave()

	return s.checkpoint()
}

// Restore replaces the world's state with a checkpoint taken from this same world. Afterwards the
// world is exactly as it was when the checkpoint was taken: same rows in the same order, same
// entity store, same queues and outboxes, same tick number and digest. Derived resources are not in a
// checkpoint: every one is invalidated. To move state between worlds, use View and Load.
func (s *World) Restore(c *Checkpoint) error {
	if c == nil || c.world != s {
		return fmt.Errorf("%w: the checkpoint was not taken from this world", ErrInvalidState)
	}

	s.enter()
	defer s.leave()

	s.restore(c)
	s.invalidateResources()

	return nil
}

func (s *World) checkpoint() *Checkpoint {
	c := &Checkpoint{
		world:       s,
		tick:        s.tickNum,
		digest:      s.digest,
		initPending: s.initPending,
		slots:       slices.Clone(s.ents.slots),
		free:        slices.Clone(s.ents.free),
		seq:         s.ents.seq,
		entAcc:      s.ents.acc,
		tables:      make([]tableCheckpoint, len(s.tables)),
		singletons:  make([]singletonCheckpoint, len(s.singletons)),
		queues:      make([]queueCheckpoint, len(s.queues)),
		outboxes:    make([]outboxCheckpoint, len(s.outboxes)),
	}

	for i, tbl := range s.tables {
		c.tables[i] = tbl.checkpoint()
	}

	for i, cell := range s.singletons {
		c.singletons[i] = cell.checkpoint()
	}

	for i, q := range s.queues {
		c.queues[i] = q.checkpoint()
	}

	for i, box := range s.outboxes {
		c.outboxes[i] = box.checkpoint()
	}

	return c
}

func (s *World) restore(c *Checkpoint) {
	es := s.ents
	clear(es.slots)
	es.slots = append(es.slots[:0], c.slots...)
	es.free = append(es.free[:0], c.free...)
	es.seq = c.seq
	es.acc = c.entAcc
	es.rebuildOwners()
	es.endTick()

	for i, tbl := range s.tables {
		c.tables[i].restore(tbl)
	}

	for i, cell := range s.singletons {
		c.singletons[i].restore(cell)
	}

	for i, q := range s.queues {
		c.queues[i].restore(q)
	}

	for i, box := range s.outboxes {
		c.outboxes[i].restore(box)
	}

	if s.limit != nil {
		s.limit.recount(s.outboxes)
	}

	s.tickNum = c.tick
	s.initPending = c.initPending
	s.digest = c.digest
}

// tableCheckpoint is a copy of one table's rows.
type tableCheckpoint interface {
	restore(tbl anyTable)
}

type tableCopy[T any] struct {
	dense   []Entity
	rows    []T
	rowHash []uint64
	acc     uint64
}

func (t *table[T]) checkpoint() tableCheckpoint {
	c := &tableCopy[T]{
		dense:   slices.Clone(t.dense),
		rows:    make([]T, len(t.dense)),
		rowHash: slices.Clone(t.rowHash),
		acc:     t.acc,
	}

	for i, page := range t.pages {
		start := i << pageShift
		if start >= len(c.rows) {
			break
		}

		copy(c.rows[start:], page[:])
	}

	return c
}

func (c *tableCopy[T]) restore(raw anyTable) {
	t, ok := raw.(*table[T])
	if !ok {
		panic("world: checkpoint does not match the world's tables")
	}

	t.clearRows()

	for d, e := range c.dense {
		*t.ptr(t.appendSlot(e)) = c.rows[d]
	}

	copy(t.rowHash, c.rowHash)
	t.acc = c.acc
	t.endTick()
}

// singletonCheckpoint is a copy of one singleton's value.
type singletonCheckpoint interface {
	restore(cell anySingleton)
}

type singletonCopy[T any] struct {
	val  T
	hash uint64
}

func (s *singleton[T]) checkpoint() singletonCheckpoint {
	return &singletonCopy[T]{val: s.val, hash: s.hash}
}

func (c *singletonCopy[T]) restore(raw anySingleton) {
	cell, ok := raw.(*singleton[T])
	if !ok {
		panic("world: checkpoint does not match the world's singletons")
	}

	cell.val = c.val
	cell.hash = c.hash
	cell.touched = false
}

// queueCheckpoint is a copy of one queue's items.
type queueCheckpoint interface {
	restore(q anyQueue)
}

type queueCopy[T any] struct {
	items     []T
	hash, pow uint64
}

func (q *queue[T]) checkpoint() queueCheckpoint {
	return &queueCopy[T]{items: slices.Clone(q.items[q.head:]), hash: q.hash, pow: q.pow}
}

func (c *queueCopy[T]) restore(raw anyQueue) {
	q, ok := raw.(*queue[T])
	if !ok {
		panic("world: checkpoint does not match the world's queues")
	}

	q.clearItems()
	q.items = append(q.items, c.items...)
	q.hash, q.pow = c.hash, c.pow
	q.endTick()
}

// outboxCheckpoint is a copy of one outbox's entries.
type outboxCheckpoint interface {
	restore(o anyOutbox)
}

type outboxCopy[T any] struct {
	items []outboxItem[T]
	acc   uint64
}

func (o *outbox[T]) checkpoint() outboxCheckpoint {
	return &outboxCopy[T]{items: slices.Clone(o.items), acc: o.acc}
}

func (c *outboxCopy[T]) restore(raw anyOutbox) {
	o, ok := raw.(*outbox[T])
	if !ok {
		panic("world: checkpoint does not match the world's outboxes")
	}

	o.clearItems()
	o.items = append(o.items, c.items...)
	o.len0, o.count, o.acc = len(o.items), len(o.items), c.acc
}
