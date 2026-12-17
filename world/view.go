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
		out.Parent = EntityFromSlot(slot.parent-1, es.slots[slot.parent-1].gen)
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
	return len(v.source().tables)
}

// Table returns table i, in schema order.
func (v StateView) Table(i int) TableView {
	return TableView{t: v.source().tables[i].base()}
}

// TableByName returns the table with the given wire name.
func (v StateView) TableByName(name string) (TableView, bool) {
	s := v.source()

	entry, ok := s.byName[name]
	if !ok {
		return TableView{}, false
	}

	tbl, ok := s.tablesByType[entry.Type]
	if !ok {
		return TableView{}, false
	}

	return TableView{t: tbl.base()}, true
}

// Singletons returns the number of singletons.
func (v StateView) Singletons() int {
	return len(v.source().singletons)
}

// Singleton returns singleton i, in schema order: its schema entry and a pointer to its value.
func (v StateView) Singleton(i int) (*SchemaEntry, unsafe.Pointer) {
	base := v.source().singletons[i].base()
	return base.entry, base.ptr
}

// Queues returns the number of queues.
func (v StateView) Queues() int {
	return len(v.source().queues)
}

// Queue returns queue i, in schema order.
func (v StateView) Queue(i int) QueueView {
	return QueueView{q: v.source().queues[i]}
}

// QueueByName returns the queue with the given wire name.
func (v StateView) QueueByName(name string) (QueueView, bool) {
	s := v.source()

	entry, ok := s.byName[name]
	if !ok {
		return QueueView{}, false
	}

	q, ok := s.queuesByType[entry.Type]
	if !ok {
		return QueueView{}, false
	}

	return QueueView{q: q}, true
}

// Outboxes returns the number of outboxes.
func (v StateView) Outboxes() int {
	return len(v.source().outboxes)
}

// Outbox returns outbox i, in schema order.
func (v StateView) Outbox(i int) OutboxView {
	return OutboxView{box: v.source().outboxes[i]}
}

// OutboxByName returns the outbox with the given wire name.
func (v StateView) OutboxByName(name string) (OutboxView, bool) {
	s := v.source()

	entry, ok := s.byName[name]
	if !ok {
		return OutboxView{}, false
	}

	box, ok := s.outboxesByType[entry.Type]
	if !ok {
		return OutboxView{}, false
	}

	return OutboxView{box: box}, true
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
	s := v.source()

	srcEntry, ok := s.byName[entry.Name]
	if !ok {
		return nil
	}

	cell, ok := s.singletonsByType[srcEntry.Type]
	if !ok {
		return nil
	}

	if srcEntry.Type != entry.Type {
		return fmt.Errorf("%w: singleton %s holds %s in the source",
			ErrInvalidState, entry.Name, srcEntry.Type.String())
	}

	into.Copy(cell.base().ptr)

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

// OutboxView is read-only access to one outbox.
type OutboxView struct {
	box anyOutbox
}

// Entry returns the outbox's schema entry. Entry().Type is the message type.
func (o OutboxView) Entry() *SchemaEntry {
	return o.box.base().entry
}

// Len returns the number of messages posted and not yet acknowledged.
func (o OutboxView) Len() int {
	return o.box.size()
}

// Message returns message i, oldest first: the messages are in ID order.
func (o OutboxView) Message(i int) OutboxMessage {
	if i < 0 || i >= o.box.size() {
		panic("world: OutboxView.Message: index out of range")
	}

	return o.box.message(i)
}
