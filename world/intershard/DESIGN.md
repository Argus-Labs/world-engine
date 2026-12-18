# Why an inter-shard message is applied exactly once

This file is the argument the package is built on. It was written before the code, and the
tests in this directory are named after its sections. If you change the link, change the
argument first.

## 1. The claim

An outbox (`world.Outbox[T]`) sends two classes of messages to another shard:

1. **Durable (`PostDurable`)**: a message game code posts with `PostDurable(ctx, addr, v)` in a
   tick whose state reaches a durable snapshot is applied by the shard at `addr` **exactly once**,
   whatever crashes on either side and however often the broker restarts, and the shard **takes** a
   sender's durable messages **in the order the sender posted them to it**: the record of what it
   has taken moves one message at a time, in posting order `(Epoch, Tick, Seq)`. In what order the
   *effects* of those messages run is section 1.1. "Applied" means one of:

   - the receiver's `Update(ctx)` ran the command or input in one committed tick, and a snapshot
     covering that tick survived; or
   - the message could not be given to game code (unknown type, undecodable body, sender not
     allowed, or poisoned by a panic halt recorded in `halt.json`) and was dead-lettered; it is
     then never offered to game code again.

   One durable message is outside the claim by an operator's decision: one the broker refuses for
   good, which an operator drops with `Link.Drop` (section 8.1). It is dead-lettered at the sender
   and never reaches the receiver.

2. **Live (`SendLive`)**: a message game code sends with `SendLive(ctx, addr, v)` is **at most
   once** and best-effort. It is published immediately when its tick commits, without waiting for
   a snapshot, carries no durable ID, never enters the outbox or snapshots, never triggers a
   snapshot on the receiver (`InputItem.Durable = false`), never appears in `Admit`'s `msgIDs`,
   and never touches `Inbox.Marks` or `Inbox.Owed`. Because live traffic is completely isolated
   from durable IDs and receiver marks, an immediate live message can never advance a receiver's
   mark past an unreleased durable post.

The durable claim holds under five assumptions. Each is checked against the code or the broker in
section 7, and each names what breaks without it.

| | Assumption |
|---|---|
| A1 | Snapshots are fsynced atomically (write temp, fsync file, rename, fsync dir) before `Durable(through)` fires. |
| A2 | One process at a time runs a given shard address. |
| A3 | The broker keeps what it acknowledged: a PubAck'ed message stays in its stream until the stream's consumer acknowledges it. |
| A4 | `history` is constant across every recovery of one shard directory, fresh when started from nothing, and never zero; `stream_epoch` strictly increases on every recovery from a snapshot. |
| A5 | Both shards declare the message type under the same wire name, with field numbers that agree. |

**Which property needs which assumption.** The claim is several properties, and each rests on a
different part of the list. A deployment that gives up an assumption gives up the properties in
its row, and keeps the others.

| Assumption | Properties that need it | Without it |
|---|---|---|
| Atomic fsynced snapshots on both shards (A1) | No phantom: a published durable message is one a surviving snapshot holds (S1, S2). No loss at the receiver: a delivery is acknowledged only after a snapshot that holds its effects and mark is on disk (R3). | Without fsync, a machine crash can lose a snapshot after its outbound posts were published or after its inbound deliveries were acknowledged, losing applied messages. Process crashes keep every property once files are renamed. |
| A single active process per address (A2) | At most once and in order at the receiver: one reader, one session, one state holding the marks (R1, R2). One publisher per destination per sender life (S3). | Two processes on one address read one inbox and delete each other's consumer: a message can be taken into a state that is later abandoned, or into both. |
| Consistent wire locks (A5) | The receiver applies the fields the sender meant. | Nothing checks field numbers per message. A type the receiver lacks, or a body it cannot decode, is dead-lettered; same-shaped fields numbered differently are applied silently, swapped. |
| Durable broker storage (A3) | At least once after a PubAck: the sender removes a message from its outbox once the broker has it. | A broker that loses acknowledged messages (one node under the default two-minute fsync, a wiped store) loses them for good. Nothing is duplicated or reordered: marks stay valid and later messages flow (W5). Run JetStream with `sync_interval: always` or three replicas. |
| Fresh `history` per storage life and monotonic `stream_epoch` on recovery (A4) | A new storage life is a new sender to every receiver; ticks re-run after a rollback to an earlier snapshot mint strictly higher IDs than any prior run (S2). | Reusing `history` puts the new life's IDs under old marks, and receivers drop them as repeats. Failing to bump `stream_epoch` after a rollback lets re-run ticks collide with previously published IDs or fall below a receiver's mark. |

## 1.1 The order of effects

Taking a durable message is not running it. The link admits a message as a `world.Command` or
`world.Input` in some tick, and the receiver's `Update(ctx)` runs that tick's commands and inputs
in its own order: the game's explicit phase order across types, and within one type the arrival
order yielded by `All(ctx)`. How deliveries fall into ticks depends on the broker, the reader and
`MaxInboundPerTick`, and nobody chooses it. So for the durable messages one sender posts to one
receiver:

- **Per message type: first in, first out.** Two durable messages of one type run in the order
  they were posted: in an earlier tick, or in one tick in queue order. A tick's queue holds its
  items in input order, the link admits in stream order, and `All(ctx)` yields in arrival order.
- **Across ticks: first in, first out.** A durable message taken in an earlier tick ran in that
  tick.
- **Across message types within one tick: no order.** `Update(ctx)` decides. A `Credit` and then a
  `Spend` taken in two ticks run credit first; taken in one tick by an `Update(ctx)` that loops
  over spends before credits, they run spend first, and the spend finds no funds.
  *Test: `TestEffectOrderAcrossTypesFollowsTheSchedule`.*

Messages from different senders have no order among them. Live messages have no ordering guarantee
with respect to durable messages or each other across reconnects/drops.

**Dependent messages go as one message type.** When one message's effect depends on another's,
the sender posts both as one type, an ordered operation envelope: a type with a field that says
which operation it is (`BankOp{Kind, Units, Ref}`). The receiver runs that type in one loop, and
the loop sees the operations in posting order however they were batched.
*Tests: `TestOneCommandTypeKeepsDependentOperationsInOrder`, and through two links and a broker,
`TestDependentOperationsInOneTickThroughTheBroker`.*

**A business answer is a message of its own.** The reply to an inbound command goes nowhere
(section 6). A receiver that must tell the sender something, such as a spend it did not carry out,
posts the answer: an outbox type of its own, posted to `cmd.Sender.Address()`, which the sender
declares as a command or input that accepts shards. In v3, `cmd.Reject` does not roll back store
writes — game code validates before mutating or posting, and names the operation by a reference
carried in the body.

## 2. The pieces

**Durable identity.** A durable message is `(sender address, history, epoch, tick, seq)`: the
shard that posted it, the life of that shard's storage (`history` in `host.json`), and the core's
epoch-scoped `world.OutboxID{Epoch, Tick, Seq}`. Its broker ID, sent as `Nats-Msg-Id`, is
`<address>/<history>/<epoch>/<tick>/<seq>`. IDs are ordered lexicographically by
`(Epoch, Tick, Seq)`.

**Live identity.** A live message (`SendLive`) travels in an envelope with `Live = true`, no
`History`, no `OutboxID`, and no `Nats-Msg-Id`. It travels over core NATS on `<to>.live.<from>`,
completely outside the JetStream work-queue inbox stream.

**Streams.** Every shard has one JetStream inbox stream for durable messages:
`ISC_<project>_<shard>`, subjects `<to>.inbox.>`, file storage, **work-queue retention**,
discard-new, no age limit. A sender publishes durable messages to `<to>.inbox.<from>`, so the
sender is in the subject, where a NATS permission can pin it (`*.*.inbox.<own address>`).
Work-queue retention means the stream holds precisely the durable messages its one consumer has
not acknowledged. Dead letters go to `ISC_DEAD_<project>_<shard>` on `<to>.dead.<from>`. Live
messages travel over core NATS on `<to>.live.<from>` (permissions `*.*.live.<own address>`).

**Sender.** For durable messages, the link keeps per destination a queue of released outbox
messages in `OutboxID` order `(Epoch, Tick, Seq)` and one publisher goroutine that sends the head,
waits for the JetStream PubAck, and only then takes the next. It never skips. When the PubAck
arrives, the link queues the `OutboxID` as confirmed; on the next `Committed`, the link returns
newly confirmed IDs (`acked []world.OutboxID`) so the host removes them directly via
`sim.AckOutbox(acked...)` before encoding that tick's snapshot. There is no `OutboxAck` tick
input.

For live messages (`res.Changes.LiveOutbox`), `Committed` publishes each immediately over core
NATS on `<to>.live.<from>` without waiting for a snapshot or blocking on any durable destination.

**Receiver.** For durable messages, the link reads `ISC_<project>_<shard>` through a *session*:
it deletes the consumer named `inbox`, creates it again and pulls. A work-queue consumer always
starts at the oldest message left, so a session starts at the oldest unacknowledged message and
reads forward in stream order. The link checks every delivery (`NumDelivered == 1`, consumer
sequence one above the last); a delivery that fails the check, a pull error or a reconnect ends
the session and starts another. Durable deliveries go to the tick loop through one FIFO queue,
tagged with their session; `Admit` drops any delivery whose session is over unless it already
admitted it. Every durable arrival sets `InputItem.Durable = true` (which sets
`TickResult.SnapshotNeeded = true`) and returns its broker ID in `Admit`'s `msgIDs`.

For live messages, the link subscribes on `<to>.live.<from>` and decodes valid messages into a
bounded non-blocking queue (dropping on overflow). `Admit` drains live arrivals with
`InputItem.Durable = false`, never adds them to `msgIDs`, and never touches `Inbox.Marks` or
`Inbox.Owed`.

**Applied record.** `intershard.NewState(reg)` registers on the game's registry:

- `world.Var[Inbox]` (`"isc.Inbox"`, `world.PerWorld`), holding native Go maps `Marks`
  (`<sender>/<history>` -> `Mark{Epoch, Tick, Seq}`) and `Owed` (broker ID -> `Debt`);
- `world.Var[Outbound]` (`"isc.Outbound"`, `world.PerWorld`), holding native Go map `Parked`
  (`<to>` -> `Parked{Epoch, Tick, Seq, Reason}`);
- host inputs `Arrived`, `Buried`, and `Parking` (`world.NewInput`).

There is no `Batch` command. The game calls `state.Process(ctx)` in `Update(ctx)`, which raises
marks in `Inbox.Marks`, forgets debts in `Inbox.Owed`, and updates `Outbound.Parked`. The link
admits `Arrived` in the same tick as the durable command or input, keeps a copy of the marks in
memory (loaded in `Recovered`, raised in `Committed`), and decides with it: a durable message
whose `OutboxID` is not above its sender's mark is a duplicate and is not admitted.

**Broker acknowledgement.** The link acknowledges a durable delivery to JetStream only after
`Durable(through)` covers the tick that settled it (after a snapshot at `>= through` is fsynced
on disk). A duplicate whose mark was already settled in a durable snapshot (or a malformed message
already dead-lettered by the reader) needs no new snapshot and is acknowledged once that earlier
mark tick is durable.

**Shutdown.** On graceful shutdown, the host stops the tick loop, synchronously encodes and fsyncs
a final snapshot at `finalTick`, calls `Link.Durable(finalTick)`, then calls `Link.Flush(ctx)` to
drain all released durable posts (excluding parked destinations) and all pending inbound
acknowledgements/dead letters until `ctx` expires, and finally calls `Link.Close(ctx)` to tear
down broker subscriptions and goroutines. Any messages not yet acknowledged out of the sender's
outbox before the final snapshot remain in that snapshot and are deduplicated by the broker or
receiver on the next boot.

## 3. What snapshots and epochs give

- **N1 (Snapshot atomicity).** A snapshot captures every durable store (`Table`, `Var`, `Timers`,
  `Outbox`, custom `Snapshotter`), `InitPending`, and `StreamEpoch` at one committed tick boundary.
  A durable command/input and its `Arrived` input commit in the same tick and appear together in
  every snapshot at or after that tick, or in none.
- **N2 (Monotonic durability).** `Durable(through)` fires monotonically only after a snapshot at
  tick `>= through` is fsynced on disk. On crash, the shard recovers from some snapshot at tick
  `S >= last Durable` (or falls back to an older retained snapshot if the newest is corrupt).
  Ticks after `S` are lost whole; there is no tick replay.
- **N3 (Epoch bump on recovery).** Restored pending outbox entries keep the exact
  `OutboxID{Epoch, Tick, Seq}` they were originally posted under. On every recovery from a
  snapshot, the host bumps `StreamEpoch` strictly above any previous epoch (persisted in
  `host.json`) before ticking again. Any tick run again after a crash or rollback therefore mints
  strictly higher `(Epoch2, Tick, Seq)` IDs that can never collide with previously posted IDs or
  fall below a receiver's mark.
- **N4 (Crash-only panic halt & `halt.json`).** A panic inside `World.Tick` halts the world
  without committing the tick or writing a snapshot for it. The host fsyncs `halt.json` recording
  the snapshot tick and the `msgIDs` returned by `Admit`, then exits. On restart from that
  snapshot, the host passes `halt.LinkMsgIDs` as `poisoned` to `Link.Recovered` (and stays down
  after `MaxHaltsPerSnapshot` halts from the same snapshot). The snapshot writer clears
  `halt.json` only once a snapshot strictly newer than `halt.SnapshotTick` is fsynced on disk.

## 4. Invariants

**S1. Nothing durable is published before its tick is durable.** A durable message enters a
publisher's queue only in `Durable(through)` with `through >= its tick`, or in `Recovered` when
its tick is at most `durable`.

**S2. A durable broker ID names one content, for ever.** By S1, only messages present in a durable
snapshot get a broker ID outside the process. Restored pending messages keep their original
`OutboxID` (N3). Any tick that is lost and run again after a crash or snapshot fallback runs under
a strictly higher `StreamEpoch` (N3), and a fresh storage directory gets a fresh `history` (A4).
So two distinct durable posts never share a broker ID, and no post after a rollback can fall below
a receiver's mark from an earlier epoch.

**S3. In a destination's inbox stream, a sender's durable messages first appear in `OutboxID`
order, with no gap** but the messages an operator dropped (section 8.1).
Let `m1 < m2 < ...` be the durable messages one sender storage life posted to one destination,
ordered by `(Epoch, Tick, Seq)`. Claim: when the broker first accepts `mk`, it has already
accepted every `mj` with `j < k`.
*Proof.* A publisher sends `mk` only when it is the head of the destination's queue. The queue is
built in `Recovered` from every message in the outboxes, sorted by `OutboxID.Compare`, and grows
only at its tail with strictly higher IDs (restored entries from earlier epochs precede new
entries in the bumped epoch, and within an epoch `Durable` releases in ascending tick and seq
order). So each `mj < mk` either was ahead of `mk` in this queue, leaving only on its PubAck, or
was already removed from the outboxes via `AckOutbox` before the recovered snapshot, which the
host only calls for IDs `Committed` returned after a PubAck (or after the dead-letter PubAck of
an operator `Drop`). ∎ A parked destination's queue does not move at all until `Retry` or `Drop`,
so parking skips nothing.
A repeat of a message (a republish after a crash, once the broker's duplicate window has passed)
can sit anywhere after its first appearance.

**R1. The tick loop is offered the inbox stream's messages in stream order, and none is passed
over while it is still in the stream.** Within a session this is enforced by the delivery metadata
check (`NumDelivered == 1` and contiguous consumer sequence). A new session recreates the
work-queue consumer and restarts at the oldest message left in the stream; everything queued by an
older session that the tick loop had not admitted is dropped and delivered again.

**R2. A durable message and its mark commit and snapshot together.** Command/input and `Arrived`
are inputs of one tick, both carry `InputItem.Durable = true` (forcing `SnapshotNeeded = true`),
and `Inbox.Marks` is durable `PerWorld` state (N1). A tick that panics commits neither (N4).

**R3. The broker is told only about durable ticks.** A durable delivery is acknowledged to
JetStream only after `Durable(through)` covers the tick whose `Committed` settled it: the tick
that took the message (raising its mark), or for a duplicate, the tick that set the mark it was
compared against. A delivery whose dead letter `Inbox.Owed` records as owed is acknowledged only
after a durable snapshot covers the tick that admitted `Buried` for it.

**L1. Live sends are isolated from durable state and ordering.** Live messages use `<to>.live.<from>`
over core NATS, carry `Envelope.Live = true` with no `OutboxID` or `History`, set
`InputItem.Durable = false`, are omitted from `Admit`'s `msgIDs`, and never read or write
`Inbox.Marks` or `Inbox.Owed`. A live envelope arriving on the durable inbox stream is rejected as
`DeadMalformed`.

### Exactly once, from the invariants

*At most once.* A durable message is taken only when its `OutboxID` is strictly above its sender's
mark, and taking it raises the mark to its `OutboxID` in the same tick (R2). `State.Process` only
ever raises a mark. Within one history of the receiver's snapshots a message is therefore taken at
most once. A crash can only roll back to an earlier snapshot (N2), which takes both the message's
effects and its mark back together (N1).

*In order, and nothing skipped.* Suppose the link is offered `mk` from a sender, above the mark.
By S3 the first appearance of every `mj < mk` is before this one in the stream. Each of those
either has left the stream (which by R3 happens only after a snapshot that settled it was fsynced),
or is still in it, and then by R1 was offered before `mk` in this same session. Offered means:
found a duplicate, or admitted with `Arrived` in a tick no later than `mk`'s. Either way the mark
is at least `mj` when `mk` is admitted. So the mark advances one message at a time, in posting
order.

*At least once.* A durable message stays in the sender's outbox until `AckOutbox` removes it and a
later snapshot reflects that removal; the publisher retries until the broker accepts it; the
stream keeps it until the receiver acknowledges it (A3); and the receiver acknowledges it only
after a snapshot covering its applying tick is durable (R3). If the applying tick is lost in a
crash before its snapshot, both effects and mark are lost together (N1) and the message remains in
the stream.

## 5. The crash windows

**W1. Sender crashes before the publish.**
Either the snapshot containing the tick that posted `m` was fsynced or it was not (N2). If it was
not, `m` never existed in the surviving snapshot and, by S1, never left the process; when the
sender restarts from an earlier snapshot, `StreamEpoch` bumps (N3) so new posts get strictly
higher IDs. If the snapshot did survive, `m` is in the recovered outboxes under its original
`OutboxID` (N3): `Recovered` queues and releases it, the publisher sends it, and section 4
applies. *Tests: `TestSenderCrashBeforePublish`, `TestEpochBumpAfterRollback`.*

**W2. Sender crashes after the publish, before a snapshot reflects `AckOutbox`.**
The broker has `m`. In the recovered snapshot `m` is still in the outbox (either `AckOutbox` had
not run yet, or no snapshot was fsynced after `AckOutbox`), so the new process publishes `m` again
under its original `(epoch, tick, seq)` broker ID with the same bytes (S2, N3). Inside the
broker's duplicate window the broker answers `duplicate` and stores nothing. Outside it the stream
holds a repeat; the receiver's mark is at or above `m`, and the repeat is dropped as a duplicate
and acknowledged once that mark is durable. If a snapshot after `AckOutbox` survived, `m` is gone
from the outbox and nothing is sent again.
*Tests: `TestSenderCrashAfterPublish`, `TestRepublishOutsideTheDuplicateWindow`.*

**W3. Receiver crashes before the applying tick's snapshot is durable.**
Tick N took `m` (`InputItem.Durable = true`, setting `SnapshotNeeded = true`). The link has not
acknowledged the delivery to NATS (R3). If snapshot N did not reach disk before the crash, the
recovered snapshot has neither `m`'s effects nor its mark (N1), the message is still in the stream,
the next session delivers it, and it is applied once in the surviving history. If snapshot N did
reach disk, effects and mark are both present and the redelivery is recognized as a duplicate.
*Tests: `TestReceiverCrashBeforeDurable`, `TestInboundAckWaitsForDurable`.*

**W4. Receiver crashes after the applying tick's snapshot is durable, before the broker
acknowledgement.**
Effects and mark are in the durable snapshot; the message is still in the stream. On restart it is
redelivered and found at or below the mark loaded from `Inbox.Marks`. Because the mark was already
durable at recovery (`markTick <= durable`), the link acknowledges the duplicate without forcing a
new snapshot. This does not depend on the broker's duplicate window.
*Test: `TestReceiverCrashAfterDurableBeforeAck`.*

**W5. The broker restarts.**
*Stopped cleanly or killed.* The stream, the PubAck'ed messages in it, the consumer and the
duplicate window survive. What was in flight is lost and reduces to the cases above: a lost PubAck
makes the publisher send the same message again (W2 without the crash); a lost delivery ends the
session, and the next starts at the oldest unacknowledged message (R1); a lost acknowledgement
leaves the message in the stream to be redelivered and found a duplicate.
*The broker loses acknowledged data* (breaks A3): a PubAck'ed message that is gone is lost because
its sender has already removed it. Nothing is duplicated or reordered: marks stay valid and later
messages flow. Run JetStream with `sync_interval: always` or three replicas.
*Test: `TestBrokerRestart`.*

**W6. A tick that takes durable inbound messages panics.**
The tick panics and halts `world.World` without committing (N4): no state changes, no marks move,
no snapshot is written, and no NATS acks are sent. The host records the `msgIDs` returned from
`Admit` in `halt.json` and exits. On restart from the last snapshot, the host passes those IDs as
`poisoned` to `Link.Recovered`. When any poisoned broker ID arrives from JetStream, the reader
dead-letters it with reason `DeadPanicked` (`"tick panicked"`) before admitting
`Arrived{..., Command: false}` (`Durable: true`) without the fatal command. That recovery tick
commits, moves `Inbox.Marks` past the poisoned messages, snapshots (which also clears `halt.json`),
and acknowledges them to JetStream. Every durable message in the poisoned tick is dead-lettered —
the one that panicked and any innocent ones beside it, because a panic cannot isolate which input
triggered it — and none is ever re-offered to game code. Messages queued behind them flow normally.
If the shard crashes again before that recovery snapshot reaches disk, `halt.json` remains on disk
and the next restart dead-letters them again (deduplicated by `dead/<brokerID>`), up to the host's
`MaxHaltsPerSnapshot` circuit breaker.
*Test: `TestPoisonMessage`.*

**W7. The link itself loses its place** (reconnect, pull error, a redelivery after `AckWait`).
It starts a new session. Deliveries of the old session that were not admitted are dropped and come
again from the stream; acknowledgements addressed to the old consumer go nowhere, which is safe,
and the messages they were for come again and are found duplicates.
*Tests: `TestReaderStartsOverWhenItsConsumerIsDeleted`, `TestRedeliveryMakesTheReaderStartOver`,
`TestStaleDeliveriesAreDropped`.*

**W8. A run is reset (`ctx.Reset()`).** Outboxes, `Inbox`, and `Outbound` are `world.PerWorld`:
a reset leaves them all intact.
*Test: `TestResetKeepsTheMarks`.*

**W9. A shard directory is started from nothing.**
*The sender's.* It has a new `history` number (A4), so its IDs start under marks of their own.
*The receiver's.* Its marks are empty. It takes what is still in its inbox stream, in order.
*Tests: `TestNewStorageOfTheSender`, `TestNewStorageOfTheReceiver`.*

**All of them at once.** `TestRandomCrashes` drives two shards that both post through a seeded
schedule of ticks, withheld snapshots, pauses, crashes on either side and broker restarts, and
checks the claim at the end; `TestRandomReceiverCrashes` does the same with only the receiver
crashing. `ISC_SEEDS` sets how many seeds they run.

## 6. What happens to a durable message that cannot be applied

| Case | Found | Mark moves | Dead letter published |
|---|---|---|---|
| Envelope does not decode; live envelope on durable stream; subject's sender is not the envelope's; not addressed to this shard | reader | no (no trustworthy sender or ID) | before the acknowledgement |
| Receiver has no such type; type is neither a command nor an input; type does not accept `Shards`; body does not decode | reader | yes, `Arrived{Command: false}` alone (`Durable: true`) | **before** `Arrived` is admitted |
| Broker ID listed in `Recovered(..., poisoned)` after a panic halt (W6) | reader | yes, `Arrived{Command: false}` alone (`Durable: true`) | **before** `Arrived` is admitted (`DeadPanicked`) |
| Core answered `unhandled`, `forbidden` or `unknown` | `Committed` | yes, it already has | after snapshot durability (`Durable`); broker ack waits for it |
| A posted durable message's address is not `<project>.<shard>` | sender | n/a | to the sender's own dead-letter stream, then ID returned for `AckOutbox` |

Dead letters go to `ISC_DEAD_<project>_<shard>` on `<to>.dead.<from>`, with the original bytes
and headers naming the reason (`Isc-Dead-Reason`, `Isc-Dead-Detail`, `Isc-Dead-Subject`). The
order "publish the dead letter, then move the mark" in rows 2 and 3 makes them lossless: once the
mark has moved in a durable snapshot, a redelivery is a duplicate and is dropped without a second
look. The duplicate check runs before validation and before the `poisoned` check, so a redelivered
dead letter is not published twice.

If `Inbox.Owed` holds any owed dead-letter debts loaded from state, the link publishes each debt's
dead letter under `dead/<brokerID>`, admits `Buried` (`Durable: true`) to forget the debt, and
acknowledges the delivery to JetStream only after `Durable` covers the tick with `Buried`.

The fourth row (`unhandled` — a command that no typed `Command[T].All(ctx)` visited — and
`forbidden` or `unknown`, which the reader's own checks make unreachable) learns the verdict only
from `TickResult.Replies` after commit, so a crash between that tick's snapshot and the dead
letter's PubAck loses the dead letter.

A live message (`SendLive`) that cannot be decoded, is malformed, is addressed to an unroutable
destination, or overflows the live queue is logged and dropped; it is never dead-lettered to
JetStream.

A reply to an inbound command goes nowhere in this layer. A reply that is not `ok` is logged and
counted (`RepliesNotOK`); a command rejection (`CodeRejected`) or failure (`CodeInternal`) is
game-level and does not dead-letter the message. A receiver that owes the sender an answer posts
one (section 1.1).

## 7. The assumptions, checked, and the holes found

**A1.** The snapshot writer writes a temp file, fsyncs it, renames it atomically, and fsyncs the
directory before calling `Durable(through)`. Without fsync, a machine crash can lose a snapshot
after `Durable` fired. A snapshot write failure halts the shard rather than continuing without
durability.

**A2.** Two processes on one address would both publish from the same outbox and both read the
inbox, each deleting the other's consumer. Nothing in the link prevents it; deployment must run
one active process per shard address.

**A3.** See W5. Also: the inbox stream must never drop a message for a limit, so it has no age
limit and discards *new* messages when a size limit is set; the publisher then retries, and the
message waits in the outbox, which is where back-pressure belongs. A full stream is not a refusal
for good: the link never parks a destination for it (section 8.1).

**A4.** `history` is a random non-zero number the host draws when it initializes a snapshot
directory from nothing, persists in `host.json`, and passes unchanged on every restart.
`Recovered` refuses `history == 0` (`ErrHistory`). `stream_epoch` is also persisted in `host.json`
and bumped strictly above every previous value whenever a shard recovers from a snapshot.

**A5.** The envelope names the type by explicit wire name, `"<prefix>.<TypeName>"`, so both shards
register the type under the same wire name: `world.NewOutbox[T]` on one, `world.NewCommand[T]` or
`world.NewInput[T]` with `world.From(world.Shards)` on the other. One shard cannot register one Go
type twice in one schema, so a two-way exchange uses one type per direction. Field numbers come
from each shard's own lock; the body is decoded by protobuf rules (unknown fields skipped, missing
fields zero). The envelope carries the sender's protocol epoch and schema hash for diagnostics.

## 8. Limits

- Effects follow posting order per message type, not across types (section 1.1).
- One durable message in flight per destination: throughput to one shard is one PubAck round trip
  per message (`BenchmarkThroughput`). A destination that cannot be reached holds up only its own
  queue and never stalls `SendLive`.
- Every durable external crossing (both outbound `PostDurable` and inbound durable arrival) sets
  `TickResult.SnapshotNeeded = true`, triggering an async snapshot encode and fsync. High-rate
  ephemeral traffic (movement updates, heartbeats) should use `SendLive`.
- `Inbox` keeps one mark per sender and history, for ever.
- A panic tick dead-letters every durable inbound message admitted in that tick (W6).
- The durable outbox is bounded per destination only when the shard sets `world.Options.Outbox`
  (section 8.1); the link reports its depth and the age of its oldest message either way.

### 8.1 Bounds, and a message the broker will never take

**Bounds at the post.** `world.Options.Outbox` (`world.OutboxLimits`) bounds, for each
destination, how many durable messages and payload bytes the outboxes may hold, and how large one
encoded payload may be (`MessageBytes`). `intershard.MaxMessageBytes(maxPayload)` subtracts the
envelope and `Nats-Msg-Id` header overhead (`EnvelopeOverhead`) from the broker's `max_payload`
(`DefaultMaxPayload` unless the server says otherwise): setting `OutboxLimits.MessageBytes` to
`MaxMessageBytes(maxPayload)` causes `PostDurable` to refuse an oversized message in the tick that
posts it (`world.ErrMessageTooLarge`), and a destination at its budget returns
`world.ErrOutboxFull`. Nothing is posted and no ID is taken, so the outbox and snapshots stay
bounded when a destination is away. Live sends (`SendLive`) are not limited by `OutboxLimits`.

**A message the broker refuses for good.** A limit that is not set, or set above what the broker
takes, lets through a durable message the broker refuses whatever the link does: larger than the
connection's `max_payload` (`nats.ErrMaxPayload`) or the stream's `max_msg_size` (error 10054).
Retrying it for ever would freeze its destination, and skipping it would break S3. The link
**parks** the destination instead:

- the publisher stops; the message and everything behind it stay in the outbox, in order;
- the link admits a `Parking` input (`Durable: true`), and `State.Process` records the
  destination, the message's `OutboxID{Epoch, Tick, Seq}` and the broker's answer in the
  per-world var `Outbound`: the record is state, in every snapshot, and survives the process;
- `Stats.Parked`, the gauge `world.isc.outbox.parked` and an error log say so.

A new process finds the record and tries the message once more; a broker that still refuses it
parks the destination again. An operator resolves it with one of two calls on the link:

- `Retry(to)`, after making the broker take the message (a larger `max_payload` or `max_msg_size`,
  and the connection reconnected): the link publishes from the refused message on, and the first
  message the broker takes clears the record;
- `Drop(to)`, when the message is not to be delivered: the link publishes a dead letter to the
  sender's own dead-letter stream with reason `rejected by the broker`, the broker's answer and no
  body, returns the ID for `AckOutbox`, clears the record and goes on. The drop is durable once a
  snapshot after `AckOutbox` reaches disk; a crash before it parks the destination again.

The host exposes `Parked`, `Retry`, and `Drop` to operators via `server.OperableLink`.
*Tests: `TestARefusedMessageParksItsDestination`, `TestAParkedDestinationOutlivesTheProcess`.*

A dead letter's diagnostic headers (`Isc-Dead-Detail`, `Isc-Dead-Subject`) are truncated to a
bounded length on a UTF-8 boundary, and an untrusted subject with no valid sender suffix falls back
to `unknown`. If the broker still refuses a dead letter for good (`nats.ErrMaxPayload`,
`max_msg_size` 10054, or header-size limit 10097), it goes again without its body, with the body's
size in `Isc-Dead-Bytes`: the reader does not wait for ever on it. If the broker refuses even the
bodyless dead letter for good, the link logs an explicit error and drops it without counting or
logging it as published so neither the inbox nor an operator `Drop` wedges permanently.
*Tests: `TestADeadLetterTooLargeForTheBrokerGoesWithoutItsBody`,
`TestOversizedDeadLetterDetailDoesNotFreezeInbox`,
`TestBodylessDeadLetterRefusedForGoodIsDroppedWithoutCountingAsPublished`.*
