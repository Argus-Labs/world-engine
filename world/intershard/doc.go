// Package intershard carries messages between shards: what game code posts with
// [world.Outbox.PostDurable] in one shard arrives as a command or input in another, exactly once
// in effect, across crashes of either shard and restarts of the broker. What game code sends with
// [world.Outbox.SendLive] arrives at most once, immediately on commit, completely isolated from
// durable IDs and receiver marks. The receiver takes a sender's durable messages in the order they
// were posted; game code runs them in that order within each message type, and across types in the
// order of the receiver's own Update(ctx) (see Order, below). DESIGN.md, beside this file, gives
// the argument for that claim, crash window by crash window, and the assumptions it rests on.
//
// # Use
//
// Both shards register [NewState] in their factory and call [State.Process] inside Update(ctx).
// The sender registers the message type as an outbox and the receiver registers the same type as
// a command or input that accepts shards, under the same explicit wire name:
//
//	// in the sending shard's factory
//	isc := intershard.NewState(reg)
//	offers := world.NewOutbox[Offer](reg, "trade.Offer")
//
//	// in the receiving shard's factory
//	isc := intershard.NewState(reg)
//	offers := world.NewCommand[Offer](reg, "trade.Offer", world.From(world.Shards))
//	// or: world.NewInput[Offer](reg, "trade.Offer", world.From(world.Shards))
//
// One shard cannot register one Go type twice in one schema, so an exchange in two directions uses
// a type for each. The receiver sees the sender as a shard identity and can post an answer to
// Sender.Address().
//
// The host builds a [Link] for the shard and calls it from the tick loop:
//
//	link, err := intershard.New(intershard.Options{Address: addr, Conn: nc, Catalog: catalog})
//	err = link.Recovered(sim, history, snapTick, poisoned) // after snapshot restore + OnRestore
//	for {
//		inputs, msgIDs = link.Admit(inputs[:0])
//		res, err := sim.Tick(inputs...)
//		// on panic halt: record msgIDs in halt.json and exit
//		acked := link.Committed(&res, res.Replies[hostLen:])
//		if len(acked) > 0 {
//			sim.AckOutbox(acked...)
//		}
//		// snapshot if res.SnapshotNeeded || periodicDue; notify link.Durable(through) when fsynced
//	}
//	// on graceful shutdown: fsync final snapshot, then:
//	link.Durable(finalTick)
//	err = link.Flush(flushCtx)
//	err = link.Close(closeCtx)
//
// No tick-loop call waits for the broker: publishing, reading and acknowledging happen on the
// link's own goroutines. history is the random non-zero number the host drew when it started the
// shard's snapshot directory from nothing and has kept in host.json since. The inputs Admit
// appends are for the tick that follows: their bodies point at values the link owns until the
// next Admit.
//
// # What happens to a message
//
// A durable message ([world.Outbox.PostDurable]) is state of the sending shard until the host
// calls [world.World.AckOutbox]. The link publishes it to the receiver's inbox stream once a
// snapshot covering the tick that posted it is fsynced on disk, under the broker ID
// "<address>/<history>/<epoch>/<tick>/<seq>", and returns the ID from [Link.Committed] once the
// broker has accepted it. A crash in between publishes the same ID again after recovery; ticks
// run again after a rollback run in a higher stream epoch and mint strictly higher IDs.
//
// The receiving link reads its inbox stream in order and admits each durable message as a command
// or input sent by the sender's Address.Identity(), together with the input [Arrived], both with
// InputItem.Durable set so the tick triggers a snapshot. [State.Process] records the message in
// the per-world var [Inbox] in the same tick, so the mark commits and snapshots with the
// application. A durable message at or below its sender's mark in Inbox is a repeat and is not
// admitted. The link acknowledges a delivery to JetStream only after [Link.Durable] covers the
// tick that settled it.
//
// A live message ([world.Outbox.SendLive]) is published immediately by [Link.Committed] over core
// NATS without waiting for a snapshot. It carries no durable ID, is admitted with
// InputItem.Durable false, is omitted from Admit's msgIDs, and never touches [Inbox].
//
// # What is not delivered
//
// A durable message that cannot be given to game code is published to the receiving shard's
// dead-letter stream with the reason in its headers ([DeadReason]), the record moves past it, and
// it is not delivered again. That covers a type the receiver does not have, a type that is neither
// a command nor an input, a command or input that does not accept shards, a body that does not
// decode, and a broker ID passed in poisoned to [Link.Recovered] after a panic halt
// ([DeadPanicked]).
//
// A body that does not decode includes one from a newer build. Widening an integer field is
// compatible for the lock, but a receiver still on a build from before the change refuses a value
// too wide for its type: during a rolling deploy, it dead-letters every message that carries one.
// Deploy the receivers before the senders.
//
// A reply to an inbound command goes nowhere in this version. The link logs every reply that is
// not ok and counts it; the sending shard is not told. A shard that wants an answer posts one.
//
// # Order
//
// For the durable messages one shard posts to another, a later message never runs before an
// earlier one of the same type, nor in an earlier tick. Across message types there is no order
// within a tick: several messages may be taken in one tick, each type goes to its own queue, and
// the receiver's Update(ctx) runs the queues in its own phase order. Messages whose effects depend
// on one another therefore go as one message type, with a field that says which operation each is:
//
//	type BankOp struct {
//		Kind  uint8  // credit or spend
//		Units int64
//		Ref   uint64 // the sender's number for the operation, for an answer to name
//	}
//
// The receiver's one loop over BankOp then sees a credit before the spend that needs it, however
// the deliveries fell into ticks.
//
// A receiver answers by posting: an outbox type of its own, posted to Sender.Address(), which
// the sender registers as a command or input from shards. Validate before mutating or posting,
// since Reject does not undo writes. The answer names the operation by a reference in the body,
// since game code does not see a message's ID.
//
// # Back-pressure
//
// A destination that cannot be reached holds its durable messages in the sender's outbox, holds up
// no other destination, and never stalls [world.Outbox.SendLive]. [Stats] and the link's metrics
// report how many durable messages the outbox holds and how old the oldest is. The outbox is
// bounded per destination when the shard sets [world.Options.Outbox]: with
// [MaxMessageBytes] at the broker's max_payload ([DefaultMaxPayload] by default), PostDurable
// refuses, in the tick that posts it, a message the broker would refuse, and a post to a
// destination that holds its budget.
//
// A durable message the broker refuses for good all the same, larger than it takes, parks its
// destination: nothing more goes there, the messages stay in the outbox in order, and the shard's
// [Outbound] records why. An operator calls [Link.Retry] once the broker takes the message, or
// [Link.Drop] to dead-letter it and go on; [Link.Parked] lists what waits. A Link implements
// server.OperableLink: a host serves the three, as the protocol's LinkService, on its management
// listener.
package intershard
