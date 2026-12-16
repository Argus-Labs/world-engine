package world

import (
	"fmt"
	"slices"
	"unsafe"
)

// StateSource is a complete world state that Load can read: a decoded snapshot, or another world's
// View. Load asks it for the entity store first, then for each registered table, singleton and
// queue, and then, if the world has outboxes, for each of those through [OutboxSource].
type StateSource interface {
	Tick() TickNum
	// InitPending reports whether the state is the one a reset tick left: the next tick runs the
	// Init systems before anything else.
	InitPending() bool
	// SpawnSeq returns how many spawn numbers have been issued. It is at least every live
	// EntitySlot's Seq.
	SpawnSeq() uint64
	EntitySlots() int
	EntitySlot(i int) EntitySlot
	// FreeList returns the free slot indexes in order, the next to be reused last.
	FreeList() []uint32
	// LoadTable appends the table's rows to into, in dense order. A source with no rows for the
	// table appends nothing.
	LoadTable(entry *SchemaEntry, into *TableLoader) error
	// LoadSingleton fills in the singleton's value. A source with no value for it does nothing,
	// which leaves the zero value.
	LoadSingleton(entry *SchemaEntry, into *SingletonLoader) error
	// LoadQueue appends the queue's items to into, front first. A source with no items for the
	// queue appends nothing.
	LoadQueue(entry *SchemaEntry, into *QueueLoader) error
}

// OutboxSource is the part of a [StateSource] that holds outboxes. It is a separate interface so
// that a source written before outboxes existed still loads into a world that has none. A world
// that has an outbox loads only from a source that implements it: a source that could not say
// what the outboxes hold would silently drop messages the world still owes.
type OutboxSource interface {
	// LoadOutbox appends the outbox's messages to into, in ID order. A source with no messages
	// for the outbox appends nothing.
	LoadOutbox(entry *SchemaEntry, into *OutboxLoader) error
}

// Load replaces the world's whole state with src: tick number, entity store with its parent
// links, every table in the source's dense order, every singleton, every queue and every outbox.
// Afterwards the world behaves exactly as the world the state came from, and every derived
// resource has been invalidated. If src is not a valid state, Load returns an error wrapping
// ErrInvalidState and the world is unchanged. That holds for a nil source, for a source that
// panics part way, for a view of this same world, bare or wrapped in another source, which cannot
// be read while the world is being replaced, and for a source that is not an [OutboxSource] when
// the world has outboxes.
func (s *World) Load(src StateSource) (err error) {
	if err := s.initialize(); err != nil {
		return err
	}

	s.enter()
	defer s.leave()

	if src == nil {
		return fmt.Errorf("%w: nil source", ErrInvalidState)
	}

	if own, ok := src.(StateView); ok && own.s == s {
		return fmt.Errorf("%w: the source is a view of this world", ErrInvalidState)
	}

	undo := s.checkpoint()
	s.loading = true

	defer func() {
		s.loading = false

		if r := recover(); r != nil {
			s.restore(undo)

			err = fmt.Errorf("%w: the source panicked: %v", ErrInvalidState, r)
		}
	}()

	if err = s.load(src); err != nil {
		s.restore(undo)
		return err
	}

	s.invalidateResources()

	return nil
}

func (s *World) load(src StateSource) error {
	if err := s.ents.load(src); err != nil {
		return err
	}

	for _, tbl := range s.tables {
		tbl.clearRows()

		loader := TableLoader{tbl: tbl, ents: s.ents}
		if err := src.LoadTable(tbl.base().entry, &loader); err != nil {
			return err
		}

		if loader.err != nil {
			return loader.err
		}

		base := tbl.base()
		base.rehash()
		base.len0, base.live0 = len(base.dense), base.live
	}

	for _, cell := range s.singletons {
		cell.zero()

		if err := src.LoadSingleton(cell.base().entry, &SingletonLoader{cell: cell}); err != nil {
			return err
		}

		cell.base().hash = cell.base().scratchHash()
	}

	for _, q := range s.queues {
		q.clearItems()

		if err := src.LoadQueue(q.base().entry, &QueueLoader{q: q}); err != nil {
			return err
		}

		q.settle()
	}

	if err := s.loadOutboxes(src); err != nil {
		return err
	}

	s.tickNum = src.Tick()
	s.initPending = src.InitPending()
	s.digest = s.computeDigest()

	return nil
}

// TableLoader receives one table's rows during Load.
type TableLoader struct {
	tbl  anyTable
	ents *entityStore
	err  error
}

// Entry returns the schema entry of the table being loaded.
func (l *TableLoader) Entry() *SchemaEntry {
	return l.tbl.base().entry
}

// Append adds a row for e and returns a pointer to its zero value, of type Entry().Type, for the
// caller to fill in. The pointer is valid until the next call on the loader.
func (l *TableLoader) Append(e Entity) unsafe.Pointer {
	if !l.accept(e) {
		// A place to write that is thrown away; Load reports the error.
		return l.tbl.base().scratchRow()
	}

	return l.tbl.appendRow(e)
}

// AppendCopy adds a row for e copied from src, which must point at a value of type Entry().Type.
func (l *TableLoader) AppendCopy(e Entity, src unsafe.Pointer) {
	if l.accept(e) {
		l.tbl.appendCopy(e, src)
	}
}

func (l *TableLoader) accept(e Entity) bool {
	base := l.tbl.base()

	switch {
	case l.err != nil:
		return false
	case !l.ents.alive(e):
		l.err = fmt.Errorf("%w: table %s has a row for %s, which is not alive", ErrInvalidState, base.entry.Name, e)
	case int(e.Index()) < len(base.slotToDense) && base.slotToDense[e.Index()] >= 0:
		l.err = fmt.Errorf("%w: table %s has two rows for %s", ErrInvalidState, base.entry.Name, e)
	}

	return l.err == nil
}

// SingletonLoader receives one singleton's value during Load.
type SingletonLoader struct {
	cell anySingleton
}

// Entry returns the schema entry of the singleton being loaded.
func (l *SingletonLoader) Entry() *SchemaEntry {
	return l.cell.base().entry
}

// Ptr returns a pointer to the singleton's value, of type Entry().Type, for the caller to fill in.
func (l *SingletonLoader) Ptr() unsafe.Pointer {
	return l.cell.base().ptr
}

// Copy sets the singleton's value from src, which must point at a value of type Entry().Type.
func (l *SingletonLoader) Copy(src unsafe.Pointer) {
	l.cell.copyFrom(src)
}

// QueueLoader receives one queue's items during Load, front first.
type QueueLoader struct {
	q anyQueue
}

// Entry returns the schema entry of the queue being loaded.
func (l *QueueLoader) Entry() *SchemaEntry {
	return l.q.base().entry
}

// Append adds an item at the back and returns a pointer to its zero value, of type Entry().Type,
// for the caller to fill in. The pointer is valid until the next call on the loader.
func (l *QueueLoader) Append() unsafe.Pointer {
	return l.q.appendItem()
}

// AppendCopy adds an item at the back copied from src, which must point at a value of type
// Entry().Type.
func (l *QueueLoader) AppendCopy(src unsafe.Pointer) {
	l.q.appendCopy(src)
}

// OutboxLoader receives one outbox's messages during Load, in ID order.
type OutboxLoader struct {
	box  anyOutbox
	tick TickNum
	last OutboxID
	err  error
}

// Entry returns the schema entry of the outbox being loaded.
func (l *OutboxLoader) Entry() *SchemaEntry {
	return l.box.base().entry
}

// Append adds a message with the given ID and destination and returns a pointer to its zero body,
// of type Entry().Type, for the caller to fill in. The pointer is valid until the next call on the
// loader.
func (l *OutboxLoader) Append(id OutboxID, to Address) unsafe.Pointer {
	l.check(id)

	return l.box.appendItem(id, to)
}

// AppendCopy adds a message whose body is copied from src, which must point at a value of type
// Entry().Type.
func (l *OutboxLoader) AppendCopy(id OutboxID, to Address, src unsafe.Pointer) {
	l.check(id)
	l.box.appendCopy(id, to, src)
}

// check notes the first ID that cannot be the next entry of a valid outbox. Load reports it.
func (l *OutboxLoader) check(id OutboxID) {
	name := l.box.base().entry.Name

	switch {
	case l.err != nil:
	case id.Tick == 0 || id.Tick > l.tick:
		l.err = fmt.Errorf("%w: outbox %s holds message %s, which no tick up to %d can have posted",
			ErrInvalidState, name, id, l.tick)
	case l.box.size() > 0 && id.Compare(l.last) <= 0:
		l.err = fmt.Errorf("%w: outbox %s holds message %s after message %s", ErrInvalidState, name, id, l.last)
	}

	l.last = id
}

// loadOutboxes replaces what every outbox holds with what src holds for it.
func (s *World) loadOutboxes(src StateSource) error {
	if len(s.outboxes) == 0 {
		return nil
	}

	from, ok := src.(OutboxSource)
	if !ok {
		return fmt.Errorf("%w: the world has outboxes and the source, a %T, is not an OutboxSource",
			ErrInvalidState, src)
	}

	total := 0

	for _, box := range s.outboxes {
		box.clearItems()

		loader := OutboxLoader{box: box, tick: src.Tick()}
		if err := from.LoadOutbox(box.base().entry, &loader); err != nil {
			return err
		}

		if loader.err != nil {
			return loader.err
		}

		box.settle()

		total += box.size()
	}

	if err := s.checkOutboxIDs(total); err != nil {
		return err
	}

	if s.limit != nil {
		s.limit.recount(s.outboxes)
	}

	return nil
}

// checkOutboxIDs reports an ID two outboxes both hold. An ID is the world's, not the outbox's: an
// acknowledgement names a message by it alone.
func (s *World) checkOutboxIDs(total int) error {
	if len(s.outboxes) < 2 {
		return nil
	}

	ids := make([]OutboxID, 0, total)

	for _, box := range s.outboxes {
		for i := range box.size() {
			ids = append(ids, box.message(i).ID)
		}
	}

	slices.SortFunc(ids, OutboxID.Compare)

	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			return fmt.Errorf("%w: two outboxes hold a message with ID %s", ErrInvalidState, ids[i])
		}
	}

	return nil
}
