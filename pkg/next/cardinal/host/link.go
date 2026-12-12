package host

import (
	"context"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Link connects the tick loop to something outside the shard that feeds inputs in and consumes
// what ticks post; the inter-shard package implements it. The host calls every method from the
// tick loop's goroutine, never concurrently. For each tick: Admit, the tick, Committed; Durable
// whenever the journal's synced watermark has moved, at least once per tick boundary.
type Link interface {
	// Recovered is called once, after journal recovery and before the first Admit, with the
	// shard between ticks. The link reads what it needs from it (messages still in the
	// outboxes, its own tables). history names the shard's durable history: it is the same
	// on every restart and recovery of one journal, and another number for a journal started
	// afresh (the host draws it at random when it starts a journal from nothing, and keeps it
	// beside the journal). durable is the last tick known synced.
	Recovered(shard *cardinal.Shard, history uint64, durable cardinal.TickNum) error
	// Admit appends the inputs the link wants in the next tick to dst and returns it. They are
	// logged with the tick like every other input.
	Admit(dst []cardinal.Input) []cardinal.Input
	// Committed reports the result of the tick that ran the inputs of the last Admit. res is
	// valid only during the call. replies are the link's own inputs' replies, in Admit order.
	Committed(res *cardinal.TickResult, replies []cardinal.Reply)
	// Durable reports that every tick up to and including through is synced to the journal's
	// storage: a crash from now on cannot lose it. "Appended" is not enough, and the host does not
	// run links on a journal that does not sync, unless Options.UnsyncedEffects says to: then it is
	// "written", which a crash of the process cannot take back and a crash of the machine can.
	Durable(through cardinal.TickNum)
	// Close stops the link. Called once at shutdown, after the last Durable.
	Close(ctx context.Context) error
}
