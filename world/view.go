package world

import (
	"unsafe"
)

// EntitySlot is one slot of the entity store, as a [StateView] exposes it and Load takes it.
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
// replication baselines, debuggers. It implements [StateSource], so one world can load another's
// state directly.
//
// A view reads the world directly. It is valid between ticks, and what it returns is valid until
// the world next ticks, runs Do or loads.
type StateView struct {
	w *World
}

// View returns a view of the world's state.
func (w *World) View() StateView {
	return StateView{w: w}
}

// source returns the world for one of the calls Load makes on a StateSource. It panics while the
// world itself is being loaded, which Load turns into its error.
func (v StateView) source() *World {
	if v.w.loading {
		panic("world: a view of the world was read while the world was being loaded")
	}

	return v.w
}

// Schema returns every registered type, as [World.Schema] does.
func (v StateView) Schema() []SchemaEntry { return v.source().Schema() }

// Tick returns the number of the last committed tick.
func (v StateView) Tick() TickNum { return v.source().tick }

// InitPending reports whether the next tick runs Init first.
func (v StateView) InitPending() bool { return v.source().initPending }

// StreamEpoch returns the epoch durable messages are posted in.
func (v StateView) StreamEpoch() uint64 { return v.source().streamEpoch }

// SpawnSeq returns how many spawn numbers the world has issued.
func (v StateView) SpawnSeq() uint64 { return v.source().ents.seq }

// EntitySlots returns the number of entity slots.
func (v StateView) EntitySlots() int { return len(v.source().ents.slots) }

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

// FreeList returns the free slot indexes, the next to be reused last. The slice aliases the
// world's: do not write to it.
func (v StateView) FreeList() []uint32 { return v.source().ents.free }

// Tables returns the number of tables.
func (v StateView) Tables() int { return len(v.source().tables) }

// Table returns table i, in registration order.
func (v StateView) Table(i int) TableView { return TableView{t: v.source().tables[i]} }

// TableByName returns the table with the given wire name.
func (v StateView) TableByName(name string) (TableView, bool) {
	for _, t := range v.source().tables {
		if t.entryOf().Name == name {
			return TableView{t: t}, true
		}
	}

	return TableView{}, false
}

// Vars returns the number of vars.
func (v StateView) Vars() int { return len(v.source().vars) }

// Var returns var i, in registration order.
func (v StateView) Var(i int) VarView { return VarView{v: v.source().vars[i]} }

// VarByName returns the var with the given wire name.
func (v StateView) VarByName(name string) (VarView, bool) {
	for _, s := range v.source().vars {
		if s.entryOf().Name == name {
			return VarView{v: s}, true
		}
	}

	return VarView{}, false
}

// TimerStores returns the number of timer stores.
func (v StateView) TimerStores() int { return len(v.source().timers) }

// TimerStore returns timer store i, in registration order.
func (v StateView) TimerStore(i int) TimersView { return TimersView{s: v.source().timers[i]} }

// TimersByName returns the timer store with the given wire name.
func (v StateView) TimersByName(name string) (TimersView, bool) {
	for _, s := range v.source().timers {
		if s.entry.Name == name {
			return TimersView{s: s}, true
		}
	}

	return TimersView{}, false
}

// Outboxes returns the number of outboxes.
func (v StateView) Outboxes() int { return len(v.source().outboxes) }

// Outbox returns outbox i, in registration order.
func (v StateView) Outbox(i int) OutboxView { return OutboxView{s: v.source().outboxes[i]} }

// OutboxByName returns the outbox with the given wire name.
func (v StateView) OutboxByName(name string) (OutboxView, bool) {
	for _, s := range v.source().outboxes {
		if s.entry.Name == name {
			return OutboxView{s: s}, true
		}
	}

	return OutboxView{}, false
}

// Customs returns the number of snapshotters.
func (v StateView) Customs() int { return len(v.source().customs) }

// Custom returns snapshotter i, in registration order.
func (v StateView) Custom(i int) CustomView { return CustomView{c: v.source().customs[i]} }

// TableView is read-only access to one table.
type TableView struct {
	t anyTable
}

// Entry returns the table's schema entry. Entry().Type is the row type.
func (t TableView) Entry() *SchemaEntry { return t.t.entryOf() }

// Len returns the number of rows.
func (t TableView) Len() int { return t.t.length() }

// Row returns row i in dense order: its entity and a pointer to its value. Dense order is the
// order All iterates in, and is state.
func (t TableView) Row(i int) (Entity, unsafe.Pointer) { return t.t.row(i) }

// Lookup returns a pointer to e's row.
func (t TableView) Lookup(e Entity) (unsafe.Pointer, bool) { return t.t.lookup(e) }

// VarView is read-only access to one var.
type VarView struct {
	v anyVar
}

// Entry returns the var's schema entry. Entry().Type is the value type.
func (v VarView) Entry() *SchemaEntry { return v.v.entryOf() }

// Ptr returns a pointer to the var's value.
func (v VarView) Ptr() unsafe.Pointer { return v.v.ptr() }

// TimersView is read-only access to one timer store.
type TimersView struct {
	s *timerStore
}

// Entry returns the store's schema entry. Entry().Type is the message type.
func (t TimersView) Entry() *SchemaEntry { return t.s.entry }

// Len returns the number of queued messages.
func (t TimersView) Len() int { return len(t.s.items) }

// Item returns message i, in the order they come due. Its payload aliases the store's: do not
// write to it.
func (t TimersView) Item(i int) TimerItem { return t.s.items[i] }

// OutboxView is read-only access to one outbox.
type OutboxView struct {
	s *outboxStore
}

// Entry returns the outbox's schema entry. Entry().Type is the message type.
func (o OutboxView) Entry() *SchemaEntry { return o.s.entry }

// Len returns the number of durable messages posted and not yet acknowledged.
func (o OutboxView) Len() int { return len(o.s.items) }

// Message returns message i, oldest first: the messages are in ID order. Its payload aliases the
// outbox's: do not write to it.
func (o OutboxView) Message(i int) OutboxMessage { return o.s.message(i) }

// CustomView is access to one snapshotter.
type CustomView struct {
	c *customStore
}

// Name returns the snapshotter's name.
func (c CustomView) Name() string { return c.c.name }

// PerWorld reports whether the snapshotter survives a reset of the run.
func (c CustomView) PerWorld() bool { return c.c.perWorld }

// Save asks the snapshotter for its current state.
func (c CustomView) Save() (CustomSection, error) { return c.c.save() }
