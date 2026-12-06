package cardinal

import "reflect"

// Reset ends the run a shard is hosting and makes the shard ready for the next one, without a new
// process: a match is over and the shard goes back to the pool.
//
// State has one of two scopes. Everything belongs to the run unless it is declared PerShard:
// every entity and row, and every singleton and queue without that option. A reset wipes the
// run's state and keeps the shard's. Outboxes are the shard's: a message a run posted is still
// owed to its destination when the run is over.
type Reset struct {
	tx *txState
}

// Request asks for the run to be reset when this tick commits. The rest of the tick runs as
// usual, and its events, replies and posted messages go out. Then, instead of the tick's changes,
// the commit leaves the state a new shard has before its Init systems run: no entities, with
// entity IDs starting again from the first; empty tables; every singleton and queue that is not
// PerShard zero and empty. The outboxes keep every message not yet acknowledged, the ones this
// tick posted included. Derived resources are invalidated. The Init systems run at the start of
// the next tick.
//
// Entity IDs start again, so an Entity kept from before the reset, in PerShard state or by a
// client, may name a new entity afterwards: do not keep one across a reset.
//
// A request made by a command that is rejected is withdrawn with the command's other effects,
// and a tick that aborts resets nothing.
func (r Reset) Request() {
	r.tx.reset = true
}

//nolint:unparam // Implements fieldBinder.
func (Reset) bindField(b *systemBinder, field reflect.Value) error {
	b.access.reset = true
	field.Set(reflect.ValueOf(Reset{tx: b.shard.tx}))

	return nil
}
