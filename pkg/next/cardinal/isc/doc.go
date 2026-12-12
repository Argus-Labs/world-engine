// Package isc carries messages between shards: what a system posts with cardinal.Post in one
// shard arrives as a command in another, exactly once in effect, across crashes of either shard
// and restarts of the broker. The receiver takes a sender's messages in the order they were
// posted; its systems run them in that order within each command type, and across types in the
// order of the receiver's own schedule (see Order, below). DESIGN.md, beside this file, gives the
// argument for that claim, crash window by crash window, and the assumptions it rests on.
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
// A game served by package host does not write that loop: it puts the link in the host's options,
// with the outbox limits that keep a message the broker would refuse from being posted, and the
// host's meter provider for the link's metrics, in a function it registers with host.Configure
// before host.Main:
//
//	host.Configure(func(o *host.Options) {
//		// Measure a message as the link publishes it; the largest is the broker's max_payload
//		// unless CARDINAL_OUTBOX_MESSAGE_BYTES says otherwise.
//		o.Outbox.Size = isc.Sizer(addr, o.Lock, o.Codecs...)
//		if o.Outbox.MessageBytes == 0 {
//			o.Outbox.MessageBytes = isc.DefaultMaxPayload
//		}
//
//		provider := o.MeterProvider
//		if provider == nil {
//			provider = otel.GetMeterProvider() // the one host.Run installs
//		}
//
//		link, err := isc.New(isc.Options{
//			Address: addr, Conn: nc, Catalog: catalog, TickRate: o.TickRate,
//			Meter: provider.Meter(isc.MeterName),
//		})
//		if err != nil {
//			log.Fatal(err)
//		}
//
//		o.Links = append(o.Links, link)
//	})
//
// The limits apply in every mode of host.Main, the replay's too: they are part of the journal's
// config hash, and a replay under other limits checks nothing.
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
// is dead-lettered, the one that caused the panic and the others with it. That tick records the
// dead letters it owes in [Inbox], beside the marks it moves, and a crash before the broker has
// them publishes them in the next life.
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
// For the messages one shard posts to another, a later message never runs before an earlier
// one of the same command type, nor in an earlier tick. Across command types there is no order
// within a tick: several messages may be taken in one tick, each type goes to its own queue, and
// the receiver's systems run the queues in schedule order. Messages whose effects depend on one
// another therefore go as one command type, with a field that says which operation each is:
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
// A receiver answers by posting: an outbox type of its own, posted to cmd.Sender.Address(), which
// the sender declares as a command from shards. The command returns nil after posting it: an
// error, Reject included, undoes everything the command did, the post with it. The answer names
// the operation by a reference in the body, since a system does not see a message's ID.
//
// # Back-pressure
//
// A destination that cannot be reached holds its messages in the sender's outbox, and holds up
// no other destination. [Stats] and the link's metrics report how many messages the outbox holds
// and how old the oldest is. The outbox is bounded per destination when the shard sets
// cardinal.ShardOptions.Outbox: with [Sizer] measuring messages as the link publishes them and
// MessageBytes at the broker's max_payload, Post.To refuses, in the tick that posts it, a message
// the broker would refuse, and a post to a destination that holds its budget.
//
// A message the broker refuses for good all the same, larger than it takes, parks its
// destination: nothing more goes there, the messages stay in the outbox in order, and the shard's
// [Outbound] records why. An operator calls [Link.Retry] once the broker takes the message, or
// [Link.Drop] to dead-letter it and go on; [Link.Parked] lists what waits. A Link is a
// host.OperableLink: a host serves the three, as the protocol's LinkService, on its management
// listener.
package isc
