package world

import "reflect"

// Reset ends the current run so the same world can run another match.
//
// A reset clears all entities and rows. It also clears singletons and queues
// unless they were declared with [PerWorld]. Outboxes keep pending messages
// so the host can deliver them even after the run ends.
type Reset struct {
	tx *txState
}

// Request asks for the run to be reset when this tick commits. The rest of the tick runs as
// usual, and its events, replies and posted messages go out. Then, instead of the tick's changes,
// the commit leaves the state a new world has before its Init systems run: no entities, with
// entity IDs starting again from the first; empty tables; every singleton and queue that is not
// PerWorld zero and empty. The outboxes keep every message not yet acknowledged, the ones this
// tick posted included. Derived resources are invalidated. The Init systems run at the start of
// the next tick.
//
// Entity IDs start again, so an Entity kept from before the reset, in PerWorld state or by a
// client, may name a new entity afterwards: do not keep one across a reset.
//
// A request made by a command that is rejected is withdrawn with the command's other effects,
// and a tick that aborts resets nothing.
func (r Reset) Request() {
	r.tx.reset = true
}

func (Reset) bindField(b *systemBinder, field reflect.Value) error {
	if err := b.checkNotInit("Reset"); err != nil {
		return err
	}

	b.access.reset = true
	field.Set(reflect.ValueOf(Reset{tx: b.world.tx}))

	return nil
}
