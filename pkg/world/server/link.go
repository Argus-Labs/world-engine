package server

import (
	"context"
	"time"

	"github.com/argus-labs/world-engine/pkg/world"
)

// Link connects the tick loop to something outside the shard that feeds inputs in and consumes
// what ticks post; the inter-shard package implements it. The host calls every method from the
// tick loop's goroutine, never concurrently. For each tick: Admit, the tick, Committed; Durable
// whenever the journal's synced watermark has moved, at least once per tick boundary.
type Link interface {
	// Recovered is called once, after journal recovery and before the first Admit, with the
	// world between ticks. The link reads what it needs from it (messages still in the
	// outboxes, its own tables). history names the shard's durable history: it is the same
	// on every restart and recovery of one journal, and another number for a journal started
	// afresh (the host draws it at random when it starts a journal from nothing, and keeps it
	// beside the journal). durable is the last tick known synced.
	Recovered(sim *world.World, history uint64, durable world.TickNum) error
	// Admit appends the inputs the link wants in the next tick to dst and returns it. They are
	// logged with the tick like every other input.
	Admit(dst []world.Input) []world.Input
	// Committed reports the result of the tick that ran the inputs of the last Admit. res is
	// valid only during the call. replies are the link's own inputs' replies, in Admit order.
	Committed(res *world.TickResult, replies []world.Reply)
	// Durable reports that every tick up to and including through is synced to the journal's
	// storage: a crash from now on cannot lose it. "Appended" is not enough, and the host does not
	// run links on a journal that does not sync, unless Options.UnsyncedEffects says to: then it is
	// "written", which a crash of the process cannot take back and a crash of the machine can.
	Durable(through world.TickNum)
	// Close stops the link. Called once at shutdown, after the last Durable.
	Close(ctx context.Context) error
}

// OperableLink is a Link that offers operators the means to act on what it waits on them for:
// destinations it has parked, because the broker refuses their oldest message for good. The host
// serves its operations as the protocol's LinkService, on the management listener, when a link
// in Options.Links implements it; the inter-shard link (package intershard) does. The three methods may
// be called from any goroutine, beside the tick loop's calls.
type OperableLink interface {
	Link
	// Parked lists the destinations the link has parked, in address order.
	Parked() []ParkedDestination
	// Retry makes the link send to a parked destination again, beginning with the message the
	// broker refused. It returns an error for a destination that is not parked.
	Retry(to world.Address) error
	// Drop gives up on the message the broker refused for a parked destination, as a dead letter,
	// and goes on with the messages behind it. It returns an error for a destination that is not
	// parked.
	Drop(to world.Address) error
}

// ParkedDestination is a destination a link has stopped sending to, as OperableLink.Parked lists
// it.
//
// It is an alias of an unnamed struct type, which package intershard names as well
// (intershard.ParkedDestination): an intershard.Link is then an OperableLink without either package importing
// the other. The two must stay the same type; intershard's tests assert that intershard.Link implements
// OperableLink.
type ParkedDestination = struct {
	// To is the destination's address.
	To world.Address
	// Refused is the outbox ID of the message the broker refused, the oldest waiting, and Reason
	// what the broker said.
	Refused world.OutboxID
	Reason  string
	// Since is when the link parked the destination, in this process: a restart tries the message
	// again and parks the destination anew.
	Since time.Time
	// Messages and Bytes are what waits for the destination, the refused message among it, as the
	// link publishes it. A message whose tick is not durable yet is not counted.
	Messages int
	Bytes    int
}

// operable returns the links of opts that offer operators their operations, in order.
func (o *Options) operable() []OperableLink {
	var out []OperableLink

	for _, link := range o.Links {
		if op, ok := link.(OperableLink); ok {
			out = append(out, op)
		}
	}

	return out
}
