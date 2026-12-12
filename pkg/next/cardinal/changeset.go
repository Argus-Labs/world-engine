package cardinal

// Input is one admitted input: a command, or a value of an External signal.
type Input struct {
	// Sender is the verified identity the input came from.
	Sender Identity
	// Seq is the sender's sequence number. The core copies it into the Reply and gives it no
	// other meaning.
	Seq uint64
	// Body is a value of a registered command type or of an External signal type.
	Body any
}

// TickInput is everything a tick is told. Inputs are the only way information enters a tick.
type TickInput struct {
	Inputs []Input
}

// TickResult is what a committed tick produced. Its slices, and the pointers inside them, are
// reused by the next tick: copy what must outlive it.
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
	// Tables has an entry for each component table with something to report, in schema order.
	Tables []TableChange
	// Singletons lists the singletons whose value changed, in schema order.
	Singletons []SingletonChange
	// Events has a batch for each event type that was emitted, in schema order.
	Events []EventBatch
	// Spawned lists the entities that are alive now and were not when the tick started.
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
