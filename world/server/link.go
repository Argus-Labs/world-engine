package server

import (
	"context"
	"time"

	"github.com/argus-labs/world-engine/world"
)

// Link connects the tick loop to something outside the shard that feeds inputs in and consumes
// what ticks post; the inter-shard package implements it. The host calls every method from the
// tick loop's goroutine (and sequentially after the loop stops during shutdown), never
// concurrently. For each tick: Admit, the tick, Committed; Durable whenever a snapshot >= through
// is fsynced on disk.
type Link interface {
	// Recovered is called once after snapshot load and before the first Admit, with the world
	// between ticks. history names the shard's durable history (preserved across restarts of the
	// same snapshot directory, fresh on a wiped directory). durable is the restored snapshot tick
	// (0 on a fresh shard). poisoned lists broker message IDs from halt.json whose tick panicked;
	// the link dead-letters and acknowledges them so they cannot crash-loop the shard.
	Recovered(sim *world.World, history uint64, durable world.TickNum, poisoned []string) error

	// Admit appends inbound host/shard inputs for the next tick to dst.
	// Durable arrivals MUST set InputItem.Durable = true so World.Tick sets
	// TickResult.SnapshotNeeded. msgIDs lists the broker message IDs of admitted durable messages
	// for halt.json recording on panic.
	Admit(dst []world.InputItem) (out []world.InputItem, msgIDs []string)

	// Committed runs right after tick commit, before snapshot encode for that tick.
	// res is valid only during the call; replies are for this link's admitted inputs in Admit
	// order. Returns broker-confirmed durable OutboxIDs for the host to pass to
	// sim.AckOutbox(acked...).
	Committed(res *world.TickResult, replies []world.Reply) (acked []world.OutboxID)

	// Durable fires monotonically once a snapshot >= through is fsynced on disk.
	// Releases pending durable outbox posts <= through and acks inbound broker messages <= through.
	Durable(through world.TickNum)

	// Flush drains released durable posts and inbound acks during graceful shutdown until ctx
	// expires.
	Flush(ctx context.Context) error

	// Close tears down broker connections after Flush.
	Close(ctx context.Context) error
}

// OperableLink is a Link that offers operators the means to act on what it waits on them for:
// destinations it has parked, because the broker refuses their oldest message for good. The host
// serves its operations as the protocol's LinkService, on the management listener, when a link
// in Options.Links implements it; the inter-shard link (package intershard) does. The three
// methods may be called from any goroutine, beside the tick loop's calls.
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
// (intershard.ParkedDestination): an intershard.Link is then an OperableLink without either
// package importing the other. The two must stay the same type; intershard's tests assert that
// intershard.Link implements OperableLink.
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
