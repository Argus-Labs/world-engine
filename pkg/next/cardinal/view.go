package cardinal

import (
	"fmt"
	"slices"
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
}

// StateView is read-only, type-erased access to a shard's whole state, for encoders: snapshots,
// replication baselines, debuggers. Reading through it allocates nothing.
//
// A view reads the shard directly. It is valid between ticks, and what it returns is valid until
// the shard is next ticked, edited or loaded.
type StateView struct {
	s *Shard
}

// View returns a view of the shard's state.
func (s *Shard) View() StateView {
	return StateView{s: s}
}

// Tick returns the number of the last committed tick.
func (v StateView) Tick() TickNum {
	return v.s.tickNum
}

// EntitySlots returns the number of entity slots.
func (v StateView) EntitySlots() int {
	return len(v.s.ents.slots)
}

// EntitySlot returns slot i. The entity in a live slot is index i, generation Generation.
func (v StateView) EntitySlot(i int) EntitySlot {
	slot := &v.s.ents.slots[i]

	return EntitySlot{
		Generation: slot.gen,
		Alive:      slot.state == slotAlive,
		Retired:    slot.state == slotRetired,
		Owner:      slot.owner,
	}
}

// FreeList returns the free slot indexes, in order. The last one is the next to be reused. The
// order is state. The slice aliases the shard's: do not write to it.
func (v StateView) FreeList() []uint32 {
	return v.s.ents.free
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

// LoadTable implements StateSource: it copies the rows of the view's table of the same name, or
// nothing when the view has no such table.
func (v StateView) LoadTable(entry *SchemaEntry, into *TableLoader) error {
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

// StateSource is a whole shard state that Load can read: a decoded snapshot, or another shard's
// View. Load asks it for the entity store first, then for each registered table and singleton.
type StateSource interface {
	Tick() TickNum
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

// Load replaces the shard's whole state with src: tick number, entity store, every table in the
// source's dense order, and every singleton. Afterwards the shard behaves exactly as the shard
// the state came from. If src is not a valid state, Load returns an error wrapping
// ErrInvalidState and the shard is unchanged.
func (s *Shard) Load(src StateSource) error {
	s.enter()
	defer s.leave()

	undo := s.checkpoint()

	if err := s.load(src); err != nil {
		s.restore(undo)
		return err
	}

	return nil
}

func (s *Shard) load(src StateSource) error {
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

	s.tickNum = src.Tick()
	s.digest = s.computeDigest()

	return nil
}

// load replaces the entity store with the source's, checking that the slots and the free list
// agree: the free list holds exactly the slots that are neither alive nor retired, each once.
func (es *entityStore) load(src StateSource) error {
	n := src.EntitySlots()
	es.slots = slices.Grow(es.slots[:0], n)[:n]
	freeSlots := 0

	for i := range n {
		in := src.EntitySlot(i)
		slot := entitySlot{gen: in.Generation}

		switch {
		case in.Generation == 0 || (in.Alive && in.Retired):
			return fmt.Errorf("%w: entity slot %d is malformed", ErrInvalidState, i)
		case in.Alive:
			slot.state, slot.owner = slotAlive, in.Owner
		case in.Retired:
			slot.state = slotRetired
		default:
			freeSlots++
		}

		es.slots[i] = slot
	}

	es.free = append(es.free[:0], src.FreeList()...)
	if len(es.free) != freeSlots {
		return fmt.Errorf("%w: free list has %d entries for %d free slots", ErrInvalidState, len(es.free), freeSlots)
	}

	// With the counts equal, every entry naming a distinct free slot means every free slot is named.
	for _, idx := range es.free {
		if int(idx) >= n || es.slots[idx].state != slotFree || es.slots[idx].fresh {
			return fmt.Errorf("%w: free list entry %d is not a free slot, or is repeated", ErrInvalidState, idx)
		}

		es.slots[idx].fresh = true
	}

	for _, idx := range es.free {
		es.slots[idx].fresh = false
	}

	es.acc = es.scratchAcc()
	es.endTick()

	return nil
}
