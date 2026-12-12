// Package cardinal is the deterministic core of a game shard: typed tables keyed by entity,
// singletons, queues, intra-tick signals, commands, events, messages to other shards, and the
// systems that run over them once per fixed tick.
//
// A game is a set of modules. A module's manifest names its state and message types and lists its
// systems. A system is a struct whose handle fields ([Read], [Write], [Cmds], [Emit], and so on)
// are its whole access to the shard; NewShard binds them once.
//
// The core does no I/O and starts no goroutines. A host drives it: every tick it hands
// [Shard.Tick] the admitted inputs and gets back the tick's [ChangeSet], the command replies and a
// state digest. The next state is a function of the previous state, the inputs and the manifest,
// so a host can log inputs, replay them, and compare digests. The core reads no clock either: a
// host that wants to time a tick's systems gives the shard an [Observer].
//
// # State rules
//
// State and message types are value-closed: no raw slices, maps, pointers, interfaces, channels or
// funcs at any depth, and no unexported fields, which a codec could not read. Lists and lookup
// tables use [List] and [Map]. Copying a value therefore copies everything it means, which is what
// makes shadows, savepoints and checkpoints plain copies.
//
// Two values are the same when their fields hold the same bits, with one exception: every NaN is
// the same value, whatever its sign and payload. CPU architectures compute different NaNs and a
// snapshot stores one, so a NaN's bits cannot be state. Negative zero and positive zero are
// different values. This one rule decides both what a tick reports as changed and what the digest
// covers. A type's own Equal method is never called.
//
// # Entities
//
// An entity has an owner and may have a parent ([Entities.SpawnChild]). Destroying an entity
// destroys everything under it. [Entities.Children], [Entities.OwnedBy] and [Read.Of] visit in the
// order the entities were spawned. Parents and spawn order are state.
//
// # Runs
//
// State belongs to the run unless its type is declared [PerShard]. [Reset.Request] ends the run
// when the tick commits: every entity, every row, and every singleton and queue of the run is
// gone, entity IDs start again, and the [Init] systems run at the start of the next tick. What is
// PerShard stays.
//
// A derived resource ([Resource], [Res]) is a cache built from state. It is not state. The shard
// tells it to forget what it holds on a Load, a Restore, an aborted tick and a reset, when a
// command it was first built inside of is rejected, and whenever the host asks
// ([Shard.InvalidateResources]); [Derived] says what that asks of an implementation.
//
// # Durable commands
//
// A command declared with [Durable] runs like any other: the mark is in no state, digest, snapshot
// or cardinal.lock, and the core does nothing with it. It tells the host that serves the shard's
// sessions to send the command's reply only once the tick that answered it is in the journal, so
// that no client holds a reply to it that a crash can take back; the journal keeps the reply with
// the tick, and a client that sends the command again after a crash is told the same. The state
// and the events of that tick are not held for it. The reply to any other command goes out with
// its tick's frame, and can be of a tick a crash takes back. Mark a command durable when its
// sender must be able to trust a reply it holds, such as a purchase; leave it unmarked when a fast
// reply matters more.
//
// # Other shards
//
// A message from another shard is a command like any other, declared with From(Shards): its
// sender is the shard's identity, "s:<project>.<shard>", and its reply goes back to the host with
// that sender on it.
//
// A message to another shard is posted through an outbox ([Outbox], [Post]). It is state until
// the host acknowledges it: the host publishes what a tick posted only once the tick is durable,
// and then feeds an [OutboxAck] back in as an input, which removes the message when its tick
// commits. Every message has an [OutboxID], the tick that posted it and its number among that
// tick's posts, which replaying the same inputs reproduces. A command that is rejected and a tick
// that aborts post nothing and use up no ID. A reset of the run leaves the outboxes alone.
// [ShardOptions].Outbox can bound how many messages, and how many bytes, the outboxes hold for
// each destination and how large one message may be: [Post.To] then refuses a post that would
// pass a limit, and the system sees the error in the same tick.
//
// # Tick semantics
//
//   - Systems run one after another, by stage, then module, then manifest order.
//   - A write is visible at once. Delete and Destroy hide the row or entity at once; rows are
//     physically removed, and entity slots freed with their generation bumped, only when the tick
//     commits, so an Entity is never reused inside a tick and a pointer from [Write.Mut] stays
//     valid until the system returns. [Removed] lists the rows deleted so far this tick.
//   - A row is reported changed only if its value at commit differs from its value when the tick
//     started.
//   - [Cmds.Each] runs each command in a savepoint. A returned error undoes everything the command
//     did and becomes its reply.
//   - A panic in a system aborts the tick: state, tick number and digest are exactly as before.
//     So does a panic raised inside Cmds.Each that the system itself recovers: the command did
//     not return, and a half-run command is never committed.
//   - A signal is visible to systems scheduled after its sender, once the sender has returned.
//   - A queue ([Push], [Drain]) carries work across ticks. Its one draining system may take what
//     was queued when it started; what it does not take stays queued, in order.
//   - An input's body is a value of a registered type or a pointer to one. The shard copies what
//     it needs before Tick returns, so a host may reuse the memory.
//
// # Writing rows
//
// [Write.Set] stores a row, [Write.Update] edits one in place through a pointer that is good only
// while its callback runs, and [Write.Mut] returns a pointer that stays good until the system
// returns. In a system that holds no [Cmds] they cost the same. In one that does, they do not. A
// command's savepoint must be able to undo every write the command makes, including writes through
// a Mut pointer the system took before [Cmds.Each] or in an earlier command, so every savepoint
// saves a copy of each row the system holds through Mut. When each of n commands takes Mut on a row
// no earlier command took, the batch saves n(n+1)/2 rows: 524,800 for 1,024 commands. In a command
// loop, Get the row, edit the copy and Set it back, or use Update. Either saves each row once, when
// the command first writes it:
//
//	s.Cmds.Each(func(c cardinal.Cmd[Heal]) error {
//		if !s.Health.Update(c.Body.Target, func(hp *Health) { hp.Current += c.Body.Amount }) {
//			return cardinal.Reject("no such target")
//		}
//
//		return nil
//	})
package cardinal
