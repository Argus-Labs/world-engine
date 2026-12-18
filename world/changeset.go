package world

import "unsafe"

// ChangeSet is what a committed tick changed and produced, for replication and the host's links.
// Its slices, and the pointers inside them, are reused by the next Tick, Do or Load: copy what
// must outlive that.
type ChangeSet struct {
	Tick TickNum
	// Reset is set when the tick committed a reset of the run. Destroyed then lists every entity
	// that was alive when the tick started, and every replicated table lists every row that existed
	// then as deleted; nothing the tick spawned or inserted is left. Events and outbox lists mean
	// what they mean in any tick.
	Reset bool
	// Spawned lists the entities that are alive now and were not when the tick started.
	Spawned []Entity
	// Destroyed lists the entities that were alive when the tick started and are not now.
	Destroyed []Entity
	// Tables has an entry for each Public or Owner table with something to report, in
	// registration order. Private tables are never listed.
	Tables []TableChange
	// Vars lists the Public vars that changed, in registration order.
	Vars []VarChange
	// Events lists every event the tick emitted, in emission order.
	Events []EmittedEvent
	// LiveOutbox lists the live messages the tick sent, in sending order.
	LiveOutbox []LiveMessage
	// DurableOutbox lists the durable messages the tick posted, in posting order. They are in the
	// world's outboxes until acknowledged.
	DurableOutbox []OutboxMessage
	// OutboxAcked lists, in ID order, the durable messages [World.AckOutbox] removed since the
	// previous tick.
	OutboxAcked []OutboxID
}

// TableChange is what changed in one replicated table during a tick. No entity is in more than
// one of Inserted, Updated and Deleted.
type TableChange struct {
	Name       string
	Visibility Visibility
	Entry      *SchemaEntry
	// Inserted are rows that exist now and did not when the tick started.
	Inserted []Row
	// Updated are rows that existed when the tick started and were written, or, for a type that
	// holds a slice or a map, encode differently now.
	Updated []Row
	// Deleted are the entities whose row existed when the tick started and is gone now.
	Deleted []Entity
}

// Row is one row of a table: its entity and a pointer to its value, whose type is the table's
// SchemaEntry.Type. The pointer is for reading only.
type Row struct {
	Entity Entity
	Ptr    unsafe.Pointer
}

// VarChange is one Public var whose value changed during a tick.
type VarChange struct {
	Name  string
	Entry *SchemaEntry
	// Ptr points at the var's value, of type Entry.Type. It is for reading only.
	Ptr unsafe.Pointer
}
