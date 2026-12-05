package cardinal

// Input is one admitted input: a command, a value of an External signal, or an [OutboxAck].
type Input struct {
	// Sender is the verified identity the input came from.
	Sender Identity
	// Seq is the sender's sequence number. The core copies it into the Reply and gives it no
	// other meaning.
	Seq uint64
	// Body is a value of a registered command type, of an External signal type or an OutboxAck, or
	// a pointer to one. Tick copies what a pointer points at before any system runs and does not
	// keep the pointer, so a host can decode inputs into pooled values, pass their addresses
	// without boxing each one, and reuse them once Tick returns. A nil pointer is refused like an
	// unknown type.
	Body any
}

// TickInput is everything a tick is told. Inputs are the only way information enters a tick.
type TickInput struct {
	Inputs []Input
}

// TickResult is what a committed tick produced. Its slices, and the pointers inside them, are
// reused by the next call to Tick, whether or not that call commits: a Tick that aborts has already
// overwritten the Replies and emptied the event buffers of the result before it. Copy what must
// outlive the next call.
type TickResult struct {
	Tick    TickNum
	Changes ChangeSet
	// Replies holds one Reply per input, in input order.
	Replies []Reply
	// Digest is the shard's state digest after this tick.
	Digest uint64
}

// ChangeSet is the difference a committed tick made. It is exact: a row or singleton is listed
// only if its value differs from its value when the tick started, and a command that was rejected
// leaves nothing in it.
type ChangeSet struct {
	Tick TickNum
	// Reset is set when the tick committed a reset of the run. The lists below then describe the
	// wipe: every entity that was alive when the tick started is in Destroyed, every row that
	// existed then is in its table's Deleted, every singleton and queue that is not PerShard and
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
	// order they were posted: message i has the ID (Tick, i). They are now in the shard's
	// outboxes, where they stay until acknowledged. The host publishes them once the tick is
	// durable; they are never sent to clients.
	Outbox []OutboxMessage
	// OutboxAcked lists, in ID order, the messages this tick's acknowledgements removed from the
	// outboxes. An [OutboxAck] that named nothing the outboxes held is not in it.
	OutboxAcked []OutboxID
	// Spawned lists the entities that are alive now and were not when the tick started. An
	// entity's owner, parent and spawn number are in the shard's View until the next tick.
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
