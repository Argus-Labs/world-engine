package world

import (
	"fmt"
	"unsafe"
)

// EntitySlot is one slot of the entity store, as View exposes it and Load takes it.
type EntitySlot struct {
	// Generation is the generation of the entity holding the slot, or of the next one to take it.
	Generation uint32
	// Alive is set when the slot holds a live entity.
	Alive bool
	// Retired is set for a slot whose generation is exhausted. It is never on the free list.
	Retired bool
	// Owner is the live entity's owner.
	Owner Identity
	// Parent is the entity the live entity was spawned as a child of, or zero for a root. A parent
	// is alive, was spawned before its child and has the same owner.
	Parent Entity
	// Seq is the live entity's number in spawn order: the world numbers its spawns from 1, and no
	// two live entities share a number. Children and OwnedBy visit entities in ascending Seq.
	Seq uint64
}

// StateView is read-only, type-erased access to a world's whole state, for encoders: snapshots,
// replication baselines, debuggers. Reading through it allocates nothing.
//
// A view reads the world directly. It is valid between ticks, and what it returns is valid until
// the world is next ticked, edited or loaded.
type StateView struct {
	s *World
}

// View returns a view of the world's state.
func (s *World) View() StateView {
	s.ready()
	return StateView{s: s}
}

// source returns the world for one of the calls Load makes on a StateSource. It panics while the
// world itself is being loaded: a source that is a view of the world it is loaded into, or passes
// Load's calls on to one, would read state that is being replaced. Load turns the panic into its
// error.
func (v StateView) source() *World {
	if v.s.loading {
		panic("world: a view of the world was read while the world was being loaded")
	}

	return v.s
}

// Tick returns the number of the last committed tick.
func (v StateView) Tick() TickNum {
	return v.source().tickNum
}

// InitPending reports whether the last committed tick reset the run, so that the next tick starts
// by running the Init systems.
func (v StateView) InitPending() bool {
	return v.source().initPending
}

// SpawnSeq returns how many spawn numbers the world has issued. The next entity spawned gets
// SpawnSeq()+1 as its EntitySlot.Seq.
func (v StateView) SpawnSeq() uint64 {
	return v.source().ents.seq
}

// EntitySlots returns the number of entity slots.
func (v StateView) EntitySlots() int {
	return len(v.source().ents.slots)
}

// EntitySlot returns slot i. The entity in a live slot is index i, generation Generation.
func (v StateView) EntitySlot(i int) EntitySlot {
	es := v.source().ents
	slot := &es.slots[i]
	out := EntitySlot{
		Generation: slot.gen,
		Alive:      slot.state == slotAlive,
		Retired:    slot.state == slotRetired,
		Owner:      slot.owner,
		Seq:        slot.seq,
	}

	if slot.parent != 0 {
		out.Parent = makeEntity(slot.parent-1, es.slots[slot.parent-1].gen)
	}

	return out
}

// FreeList returns the free slot indexes, in order. The last one is the next to be reused. The
// order is state. The slice aliases the world's: do not write to it.
func (v StateView) FreeList() []uint32 {
	return v.source().ents.free
}

// Tables returns the number of component tables.
func (v StateView) Tables() int {
	return len(v.s.tables)
}

// Table returns table i, in schema order.
func (v StateView) Table(i int) TableView {
	return TableView{t: v.s.tables[i].base()}
}

// TableByName returns the table with the given wire name.
func (v StateView) TableByName(name string) (TableView, bool) {
	for _, tbl := range v.s.tables {
		if base := tbl.base(); base.entry.Name == name {
			return TableView{t: base}, true
		}
	}

	return TableView{}, false
}

// Singletons returns the number of singletons.
func (v StateView) Singletons() int {
	return len(v.s.singletons)
}

// Singleton returns singleton i, in schema order: its schema entry and a pointer to its value.
func (v StateView) Singleton(i int) (*SchemaEntry, unsafe.Pointer) {
	base := v.s.singletons[i].base()
	return base.entry, base.ptr
}

// Queues returns the number of queues.
func (v StateView) Queues() int {
	return len(v.s.queues)
}

// Queue returns queue i, in schema order.
func (v StateView) Queue(i int) QueueView {
	return QueueView{q: v.s.queues[i]}
}

// QueueByName returns the queue with the given wire name.
func (v StateView) QueueByName(name string) (QueueView, bool) {
	for _, q := range v.s.queues {
		if q.base().entry.Name == name {
			return QueueView{q: q}, true
		}
	}

	return QueueView{}, false
}

// Outboxes returns the number of outboxes.
func (v StateView) Outboxes() int {
	return len(v.s.outboxes)
}

// Outbox returns outbox i, in schema order.
func (v StateView) Outbox(i int) OutboxView {
	return OutboxView{box: v.s.outboxes[i]}
}

// OutboxByName returns the outbox with the given wire name.
func (v StateView) OutboxByName(name string) (OutboxView, bool) {
	for _, box := range v.s.outboxes {
		if box.base().entry.Name == name {
			return OutboxView{box: box}, true
		}
	}

	return OutboxView{}, false
}

// LoadOutbox implements OutboxSource: it copies the messages of the view's outbox of the same
// name, or nothing when the view has no such outbox.
func (v StateView) LoadOutbox(entry *SchemaEntry, into *OutboxLoader) error {
	v.source()

	src, ok := v.OutboxByName(entry.Name)
	if !ok {
		return nil
	}

	if src.Entry().Type != entry.Type {
		return fmt.Errorf("%w: outbox %s holds %s in the source",
			ErrInvalidState, entry.Name, src.Entry().Type.String())
	}

	for i := range src.Len() {
		msg := src.Message(i)
		into.AppendCopy(msg.ID, msg.To, msg.Body)
	}

	return nil
}

// LoadTable implements StateSource: it copies the rows of the view's table of the same name, or
// nothing when the view has no such table.
func (v StateView) LoadTable(entry *SchemaEntry, into *TableLoader) error {
	v.source()

	src, ok := v.TableByName(entry.Name)
	if !ok {
		return nil
	}

	if src.Entry().Type != entry.Type {
		return fmt.Errorf("%w: table %s holds %s in the source", ErrInvalidState, entry.Name, src.Entry().Type.String())
	}

	for i := range src.Len() {
		into.AppendCopy(src.Row(i))
	}

	return nil
}

// LoadSingleton implements StateSource: it copies the view's singleton of the same name, or
// leaves the zero value when the view has none.
func (v StateView) LoadSingleton(entry *SchemaEntry, into *SingletonLoader) error {
	v.source()

	for i := range v.Singletons() {
		srcEntry, ptr := v.Singleton(i)
		if srcEntry.Name != entry.Name {
			continue
		}

		if srcEntry.Type != entry.Type {
			return fmt.Errorf("%w: singleton %s holds %s in the source",
				ErrInvalidState, entry.Name, srcEntry.Type.String())
		}

		into.Copy(ptr)
	}

	return nil
}

// LoadQueue implements StateSource: it copies the items of the view's queue of the same name, or
// nothing when the view has no such queue.
func (v StateView) LoadQueue(entry *SchemaEntry, into *QueueLoader) error {
	v.source()

	src, ok := v.QueueByName(entry.Name)
	if !ok {
		return nil
	}

	if src.Entry().Type != entry.Type {
		return fmt.Errorf("%w: queue %s holds %s in the source", ErrInvalidState, entry.Name, src.Entry().Type.String())
	}

	for i := range src.Len() {
		into.AppendCopy(src.Item(i))
	}

	return nil
}

// TableView is read-only access to one component table.
type TableView struct {
	t *tableBase
}

// Entry returns the table's schema entry. Entry().Type is the row type.
func (t TableView) Entry() *SchemaEntry {
	return t.t.entry
}

// Len returns the number of rows.
func (t TableView) Len() int {
	return len(t.t.dense)
}

// Row returns row i in dense order: its entity and a pointer to its value. Dense order is the
// order systems iterate in, and is state.
func (t TableView) Row(i int) (Entity, unsafe.Pointer) {
	return t.t.dense[i], t.t.rowPtr(i)
}

// Entities returns every row's entity, in dense order. The slice aliases the table's.
func (t TableView) Entities() []Entity {
	return t.t.dense
}

// Lookup returns a pointer to e's row.
func (t TableView) Lookup(e Entity) (unsafe.Pointer, bool) {
	d := t.t.find(e)
	if d < 0 {
		return nil, false
	}

	return t.t.rowPtr(int(d)), true
}

// QueueView is read-only access to one queue.
type QueueView struct {
	q anyQueue
}

// Entry returns the queue's schema entry. Entry().Type is the item type.
func (q QueueView) Entry() *SchemaEntry {
	return q.q.base().entry
}

// Len returns the number of queued items.
func (q QueueView) Len() int {
	_, n := q.q.window()
	return n
}

// Item returns a pointer to item i, counted from the front: item 0 is the next to be drained.
func (q QueueView) Item(i int) unsafe.Pointer {
	first, n := q.q.window()
	if i < 0 || i >= n {
		panic("world: QueueView.Item: index out of range")
	}

	return unsafe.Add(first, uintptr(i)*q.q.base().plan.size)
}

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
