// Package isc carries messages between shards: what a system posts with cardinal.Post in one
// shard arrives as a command in another, exactly once in effect and in the order it was posted,
// across crashes of either shard and restarts of the broker. DESIGN.md, beside this file, gives
// the argument for that claim, crash window by crash window, and the assumptions it rests on.
//
// # Use
//
// Both shards add [Module] to their manifests. The sender declares the message type as an
// outbox and the receiver declares the same type as a command that accepts shards, in modules of
// the same name, because the message travels under its wire name, "<module>.<TypeName>":
//
//	// in the sending shard
//	cardinal.Module("trade", cardinal.Outbox[Offer](), ...)
//	// in the receiving shard
//	cardinal.Module("trade", cardinal.Command[Offer](cardinal.From(cardinal.Shards)), ...)
//
// One shard cannot declare one type as both, so an exchange in two directions uses a type for
// each. The receiver's system sees the sender as cardinal.Cmd.Sender, a shard identity, and can
// post an answer to Sender.Address().
//
// The host builds a [Link] for the shard and calls it from the tick loop:
//
//	link, err := isc.New(isc.Options{Address: addr, Conn: nc, Catalog: catalog})
//	err = link.Recovered(shard, history, driver.Durable()) // after journal recovery
//	for {
//		inputs = link.Admit(inputs)
//		res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
//		link.Committed(&res, res.Replies[own:]) // the replies to the link's inputs
//		link.Durable(driver.Durable())
//	}
//	err = link.Close(ctx)
//
// No call waits for the broker: publishing, reading and acknowledging happen on the link's own
// goroutines. history is the number the host drew when it started the shard's journal from
// nothing and has kept beside it since. The inputs Admit appends are for the tick that follows:
// their bodies point at values the link uses again at the next Admit.
//
// # What happens to a message
//
// A posted message is state of the sending shard until it is acknowledged. The link publishes
// it to the receiver's inbox stream once the tick that posted it is durable, under the broker ID
// "<address>/<history>/<tick>/<seq>", and admits a cardinal.OutboxAck when the broker has
// accepted it. A crash in between publishes the same ID again after recovery.
//
// The receiving link reads its inbox stream in order and admits each message as a command sent
// by cardinal.ShardIdentity of the sender's address, together with the signal [Arrived]. The
// module's system records the message in the singleton [Inbox], in the same tick, so the record
// of what was applied commits with the application, is in every snapshot and is rebuilt by a
// replay. A message at or below its sender's mark in Inbox is a repeat and is not admitted. The
// link acknowledges a message to the broker only when the tick that dealt with it is durable.
//
// # What is not delivered
//
// A message that cannot be given to a system is published to the receiving shard's dead-letter
// stream with the reason in its headers ([DeadReason]), the record moves past it, and it is not
// delivered again. That covers a type the receiver does not have, a body that does not decode,
// a command that does not accept shards, and a message taken by a tick that panicked: the
// journal runs such a tick again without its commands, so every inbound message of that tick
// is dead-lettered, the one that caused the panic and the others with it.
//
// A body that does not decode includes one from a newer build. Widening an integer field is
// compatible for the lock, but a receiver still on a build from before the change refuses a value
// too wide for its type: during a rolling deploy, it dead-letters every message that carries one.
// Deploy the receivers before the senders.
//
// A reply to an inbound command goes nowhere in this version. The link logs every reply that is
// not ok and counts it; the sending shard is not told. A shard that wants an answer posts one.
//
// # Back-pressure
//
// The core's outbox is unbounded. A destination that cannot be reached holds its messages in
// the sender's outbox, and holds up no other destination. [Stats] and the link's metrics report
// how many messages the outbox holds and how old the oldest is.
package isc
