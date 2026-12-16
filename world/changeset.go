package world

import "unsafe"

// ChangeSet is the difference a committed tick made. It is exact: a row or singleton is listed
// only if its value differs from its value when the tick started, and a command that was rejected
// leaves nothing in it.
type ChangeSet struct {
	Tick TickNum
	// Reset is set when the tick committed a reset of the run. The lists below then describe the
	// wipe: every entity that was alive when the tick started is in Destroyed, every row that
	// existed then is in its table's Deleted, every singleton and queue that is not PerWorld and
	// was not already empty is listed as changed. Nothing the tick itself spawned or inserted is
	// listed, because none of it is left. What the lists cannot say, Reset does: the entity store
	// is back at its start, so entity IDs begin again from the first, and the next tick runs the
	// Init systems. A reset does not touch the outboxes: Outbox and OutboxAcked mean what they
	// mean in any tick.
	Reset bool
	// Tables has an entry for each component table with something to report, in schema order.
	Tables []TableChange
	// Singletons lists the singletons whose value changed, in schema order.
	Singletons []SingletonChange
	// Queues has an entry for each queue that lost or gained items, in schema order. It is for
	// snapshots and replicas of the whole state; queue contents are never sent to clients.
	Queues []QueueChange
	// Events has a batch for each event type that was emitted, in schema order.
	Events []EventBatch
	// Outbox lists the messages the tick posted to other shards, of every type together, in the
	// order they were posted: message i has the ID (Tick, i). They are now in the world's
	// outboxes, where they stay until acknowledged. The host publishes them once the tick is
	// durable; they are never sent to clients.
	Outbox []OutboxMessage
	// OutboxAcked lists, in ID order, the messages this tick's acknowledgements removed from the
	// outboxes. An [OutboxAck] that named nothing the outboxes held is not in it.
	OutboxAcked []OutboxID
	// Spawned lists the entities that are alive now and were not when the tick started. An
	// entity's owner, parent and spawn number are in the world's View until the next tick.
	Spawned []Entity
	// Destroyed lists the entities that were alive when the tick started and are not now.
	Destroyed []Entity
}

// TableChange is what changed in one component table during a tick. No entity is in more than
// one of Inserted, Updated and Deleted.
type TableChange struct {
	Name       string
	Visibility Visibility
	Entry      *SchemaEntry
	// Inserted are rows that exist now and did not when the tick started.
	Inserted []Row
	// Updated are rows that existed when the tick started and hold a different value now.
	Updated []Row
	// Deleted are the entities whose row existed when the tick started and is gone now.
	Deleted []Entity
	// Urgent are the entities whose row a system marked with Write.Urgent this tick and that still
	// have a row. A row can be urgent without having changed this tick.
	Urgent []Entity
}

// Row is one row of a table: its entity and a pointer to its value, whose type is the table's
// SchemaEntry.Type. The pointer is for reading only.
type Row struct {
	Entity Entity
	Ptr    unsafe.Pointer
}

// SingletonChange is one singleton whose value changed during a tick.
type SingletonChange struct {
	Name  string
	Entry *SchemaEntry
	// Ptr points at the singleton's value, of type Entry.Type. It is for reading only.
	Ptr unsafe.Pointer
}

// QueueChange is what a committed tick did to one queue. Applied to the queue as it was when the
// tick started (drop Popped items from the front, then append the pushed ones) it gives the queue
// as it is now. An item pushed and drained in the same tick is in neither count. Queue contents
// are state for snapshots and the digest; they are never sent to clients.
type QueueChange struct {
	Name  string
	Entry *SchemaEntry
	// Popped is how many of the items queued when the tick started were consumed, from the front.
	Popped int
	// Pushed is how many items the tick added at the back that are still queued.
	Pushed int

	first unsafe.Pointer
	size  uintptr
}

// At returns a pointer to pushed item i, whose type is Entry.Type, oldest first. It is for reading
// only, and is valid until the next tick.
func (c QueueChange) At(i int) unsafe.Pointer {
	if i < 0 || i >= c.Pushed {
		panic("world: QueueChange.At: index out of range")
	}

	return unsafe.Add(c.first, uintptr(i)*c.size)
}
