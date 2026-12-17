# Why an inter-shard message is applied exactly once

This file is the argument the package is built on. It was written before the code, and the
tests in this directory are named after its sections. If you change the link, change the
argument first.

## 1. The claim

A message a system posts with `Post[T].To(addr, v)` in a tick that becomes durable is applied by
the shard at `addr` **exactly once**, whatever crashes on either side and however often the broker
restarts, and the shard **takes** a sender's messages **in the order the sender posted them to
it**: the record of what it has taken moves one message at a time, in posting order. In what
order the *effects* of those messages run is section 1.1. "Applied" means one of:

- the receiver's system ran the command, in one committed tick, and that tick is in the
  receiver's surviving history; or
- the message could not be given to a system (unknown type, undecodable body, sender not
  allowed, a tick that panicked) and was dead-lettered; it is then never offered to a system
  again.

One message is outside the claim by an operator's decision: one the broker refuses for good, which
an operator drops with `Link.Drop` (section 8.1). It is dead-lettered at the sender and never
reaches the receiver.

The claim holds under five assumptions. Each is checked against the code or the broker in
section 7, and each names what breaks without it.

| | Assumption |
|---|---|
| A1 | The journal runs under `SyncBatch`, and a recovery runs the build that wrote the log. |
| A2 | One process at a time runs a given shard address. |
| A3 | The broker keeps what it acknowledged: a PubAck'ed message stays in its stream until the stream's consumer acknowledges it. |
| A4 | `history` is the same for every recovery of one journal, different for a journal started from nothing, and never zero. |
| A5 | Both shards declare the message type under the same wire name, with field numbers that agree. |

**Which property needs which assumption.** The claim is several properties, and each rests on a
different part of the list. A deployment that gives up an assumption gives up the properties in
its row, and keeps the others.

| Assumption | Properties that need it | Without it |
|---|---|---|
| `SyncBatch` on both shards (A1) | No phantom: a published message is one a surviving tick posted (S1, S2). No loss at the receiver: a delivery is acknowledged only after a tick that survives settled it (R3). The dead letters a panicking tick owes survive (D1). | Under `SyncNone` a machine crash can lose a tick after its posts were published, so that the same ID later names other content, or after its deliveries were acknowledged, so that they are gone. Process crashes keep every property. |
| The same build for every recovery of a journal (A1) | No phantom (S2): a durable tick is never run again with another outcome. D1: a replay of a panicking tick records the same debts. | A recovery under another build reruns durable, published ticks with its own logic: a message the receiver took can be replaced, under the same ID, by different content that the receiver drops as a repeat. The journal's `Options.Strict` refuses such a recovery; without it the ticks are replayed and counted as unverified. |
| A single active process per address (A2) | At most once and in order at the receiver: one reader, one session, one state holding the marks (R1, R2). One publisher per destination per sender life (S3). | Two processes on one address read one inbox and delete each other's consumer: a message can be taken into a state that is later abandoned, or into both. The journal's directory lock stops two processes on one directory; two directories with one address are not detected. |
| Consistent bridge locks (A5) | The receiver applies the fields the sender meant. | Nothing checks field numbers per message. A type the receiver lacks, or a body it cannot decode, is dead-lettered; same-shaped fields numbered differently are applied silently, swapped. |
| Durable broker storage (A3) | At least once after a PubAck: the sender forgets a message once the broker has it. | A broker that loses acknowledged messages (one node under the default two-minute fsync, a wiped store) loses them for good. Nothing is duplicated or reordered: marks stay valid and later messages flow (W5). Run JetStream with `sync_interval: always` or three replicas. |
| A fresh history per journal (A4) | A new life of a sender is a new sender to every receiver. | A reused history puts the new life's IDs under the old marks, and the receivers drop its messages as repeats. |

## 1.1 The order of effects

Taking a message is not running it. The link admits a message as a command in some tick, and the
receiver's systems run that tick's commands in the receiver's own order: the schedule's order
between systems, and within one command type the order of its queue. How deliveries fall into
ticks depends on the broker, the reader and `MaxInboundPerTick`, and nobody chooses it. So for the
messages one sender posts to one receiver:

- **Per command type: first in, first out.** Two messages of one type run in the order they were
  posted: in an earlier tick, or in one tick in queue order. A tick's queue of a command type
  holds its commands in input order, the link admits in stream order, and `Cmds.Each` runs a
  queue in order.
- **Across ticks: first in, first out.** A message taken in an earlier tick ran in that tick.
- **Across command types within one tick: no order.** The schedule decides. A `Credit` and then a
  `Spend` taken in two ticks run credit first; taken in one tick by a system that loops over
  spends before credits, they run spend first, and the spend finds no funds.
  *Test: `TestEffectOrderAcrossTypesFollowsTheSchedule`.*

Messages from different senders have no order among them.

**Dependent messages go as one command type.** When one message's effect depends on another's,
the sender posts both as one type, an ordered operation envelope: a type with a field that says
which operation it is (`BankOp{Kind, Units, Ref}`). The receiver runs that type in one loop, and
the loop sees the operations in posting order however they were batched.
*Tests: `TestOneCommandTypeKeepsDependentOperationsInOrder`, and through two links and a broker,
`TestDependentOperationsInOneTickThroughTheBroker`.*

It is a pattern, with no code in the link or the core, and it is the smallest of the ways to
the same end:

- A sequence of operations in one message body needs a collection in the body. A posted message
  is state until it is acknowledged, and state holds no raw slice, so the sequence would be a
  `world.List`, and one message would bound how many operations go together.
- An ordered drain, one loop over several command types in arrival order, needs the core to hand
  one system the queues of several types interleaved. The core gives each command type exactly
  one handler and one queue; the drain would be new core API for what one type already does.
- Admitting at most one message per sender per tick would keep order across types for everyone,
  and cost every sender a tick per message, dependent or not.

**A business answer is a message of its own.** The reply to an inbound command goes nowhere
(section 6). A receiver that must tell the sender something, such as a spend it did not carry out,
posts the answer: an outbox type of its own, posted to `cmd.Sender.Address()`, which the sender
declares as a command that accepts shards. Two rules come from the core:

- The command returns nil after posting the answer. `Reject`, like any error, undoes everything
  the command did, and the post is part of that. *Test:
  `TestOneCommandTypeKeepsDependentOperationsInOrder/a_rejection_takes_the_answer_back`.*
- The answer names the operation by a reference the sender put in the body. A receiving system
  sees the sender and the body (`world.Cmd`), not the message's ID.

Two things are not in this layer: a channel on which the link would carry a non-ok reply back by
itself, and the message's ID in `world.Cmd`. Neither is needed for the pattern above.

## 2. The pieces

**Identity.** A message is `(sender address, history, tick, seq)`: the shard that posted it, the
life of that shard's journal, and the core's `OutboxID`. Its broker ID, sent as `Nats-Msg-Id`,
is `<address>/<history>/<tick>/<seq>`.

**Stream.** Every shard has one JetStream stream, its inbox: `ISC_<project>_<shard>`, subjects
`<to>.inbox.>`, file storage, **work-queue retention**, discard-new, no age limit. A sender
publishes to `<to>.inbox.<from>`, so the sender is in the subject, where a NATS permission can
pin it (`*.*.inbox.<own address>`), exactly as `internal/micro` does for today's commands. Work-queue
retention means the stream holds precisely the messages its one consumer has not acknowledged.

**Sender.** The link keeps, per destination, a queue of the outbox's messages in ID order and
one publisher that sends the head, waits for the PubAck, and only then takes the next. It never
skips. When the PubAck arrives the link admits an `OutboxAck`.

**Receiver.** The link reads the stream through a *session*: it deletes the consumer named
`inbox`, creates it again and pulls. A work-queue consumer always starts at the oldest message
left, so a session starts at the oldest unacknowledged message and reads forward in stream order.
The link checks every delivery (`NumDelivered == 1`, consumer sequence one above the last); a
delivery that fails the check, a pull error or a reconnect ends the session and starts another.
Messages go to the tick loop through one FIFO queue, tagged with their session; the tick loop
drops a message whose session is over unless it already admitted it.

**Applied record.** `intershard.Module()` adds to the game: the singleton `Inbox` (per shard, so a reset
of the run keeps it), which maps `<sender address>/<history>` to the ID of the last message
taken from that sender, and holds the dead letters the shard owes (section 6); the External
signals `Arrived{Sender, History, ID, Command}` and `Buried{Sender, History, ID}`; the host
command `Batch`; and one system that raises the mark to the signal's ID. The link admits `Arrived` in the same tick as the command.
The link keeps a copy of the marks in memory, read from state in `Recovered` and raised in
`Committed`, and decides with it: a message whose ID is not above its sender's mark is a
duplicate and is not admitted.

**Broker acknowledgement.** The link acknowledges a delivery to the broker only after
`Durable(through)` has covered the tick that settled it.

**Shutdown.** `Close(ctx)` stops the reader and publishers immediately so no further tick admits
or acknowledges their work, then drains the acknowledger's already-settled dead letters and broker
acknowledgements as far as `ctx` allows. If `ctx` ends before the drain finishes, `Close` cancels
the acknowledger's in-flight work and returns `ctx.Err()` so a caller never mistakes an incomplete
dead-letter drain for a clean close. Unpublished messages stay in the outboxes and unacknowledged
deliveries stay in the inbox stream, though an incomplete drain before `ctx` ends leaves non-owed
dead letters (the fourth row of section 6) unpublished.

## 3. What the journal gives (read from its source, not only its docs)

- **J1.** `Driver.Durable() == N` only when every log entry about ticks up to N that existed at
  the call is synced: `advanceDurable` moves the mark to a tick when the entries appended before
  the *next* record are synced, and to the last committed tick only when everything appended is.
  A tick that aborted once has its abort marker appended before it commits, so the marker is
  covered. A recovery therefore reaches every tick up to N with the outcome the live run had: it
  replays a logged abort without running the attempt, and reruns the last record with the same
  inputs.
- **J2.** A tick is all or nothing in a recovered state: its inputs are one record. A command,
  the `Arrived` signal beside it and an `OutboxAck` in the same `Admit` are in the same record.
- **J3.** A tick whose first attempt panics is run again without its commands; External signals
  and `OutboxAck`s stay (`engine.strip` removes only registered commands). A tick whose second
  attempt panics commits nothing, so it posts nothing and takes no ID.
- **J4.** A recovered state is the live state at some tick T, with T at least the last value
  `Durable` returned. Ticks above T are gone whole.

## 4. Invariants

**S1. Nothing is published before its tick is durable.** A message enters a publisher's queue
only in `Durable(through)` with `through >= its tick`, or in `Recovered` when its tick is at most
`durable`.

**S2. A broker ID names one content, for ever.** By S1 only messages of durable ticks get a
broker ID outside the process. By J1 a durable tick is never run again with another outcome, and
by A4 the history number is not reused. A tick that was lost was never published.

**S3. In a destination's stream, a sender's messages first appear in ID order, with no gap** but
the messages an operator dropped (section 8.1).
Let `m1 < m2 < ...` be the messages one sender life posted to one destination. Claim: when the
broker first accepts `mk`, it has already accepted every `mj` with `j < k`.
*Proof.* A publisher sends `mk` only when it is the head of the destination's queue. The queue
is built in `Recovered` from every message in the outboxes, in ID order, and grows only at its
tail with later IDs (`ChangeSet.Outbox` is in ID order, and `Durable` releases in ID order). So
each `mj` below `mk` either was ahead of `mk` in this queue, and left it only on its PubAck; or
was not in the outboxes when this process started, which means an `OutboxAck` for it had
committed, and the link admits an `OutboxAck` only after the PubAck (in this process or an
earlier one, by induction), or after the PubAck of the dead letter of a message an operator
dropped. ∎ A parked destination's queue does not move at all until `Retry` or `Drop`, so parking
skips nothing.
A repeat of a message (a republish after a crash, once the broker's duplicate window has passed)
can sit anywhere after its first appearance.

**R1. The tick loop is offered the stream's messages in stream order, and none is passed over
while it is still in the stream.** Within a session this is the check on every delivery. A new
session starts again at the oldest message left in the stream; everything an older session
queued and the tick loop had not admitted is dropped, and comes again. The queue to the tick
loop is FIFO, and `Admit` leaves what it does not take in place.

**R2. A message and its mark commit together.** Command and `Arrived` are inputs of one tick
(J2), and the mark is state: it is in the digest, in snapshots and in a replay. A retried tick
keeps the signal and loses the command (J3): the mark moves and the message is not applied.

**R3. The broker is told only about durable ticks.** A delivery is acknowledged after
`Durable(through)` covers the tick whose `Committed` settled it: the tick that took the message,
or, for a duplicate, a tick no earlier than the one that set the mark it was compared with. A
message whose dead letter `Inbox` owes is acknowledged only after a durable tick has forgotten the
debt (D1, section 6).

### Exactly once, from the invariants

*At most once.* A message is taken only when its ID is above its sender's mark, and taking it
raises the mark to its ID in the same tick (R2). The system only ever raises a mark. So within
one history of the receiver's state a message is taken at most once. A crash can only cut
ticks off the end of that history (J4), and a tick that is cut off takes its mark with it.

*In order, and nothing skipped.* Suppose the link is offered `mk` from a sender, above the mark.
By S3 the first appearance of every `mj < mk` is before this one in the stream. Each of those
either has left the stream, which by R3 happens only after a tick that settled it became
durable, or is still in it, and then by R1 was offered before `mk` in this same session. Offered
means: found a duplicate, or admitted with its signal in a tick no later than `mk`'s. Either way
the mark is at least `mj` when `mk` is admitted. So the mark is exactly `m(k-1)` when `mk` is
taken: marks advance one message at a time, in posting order.

*At least once.* A message of a durable tick stays in the sender's outbox until an `OutboxAck`
commits, the publisher retries until the broker accepts it, the stream keeps it until the
receiver acknowledges it (A3), and the receiver acknowledges it only after a durable tick
settled it (R3). If the tick that took it is lost, the mark is lost with it (R2) and the message
is still in the stream.

The dedupe **does** assume in-order delivery per sender: a mark is a high-water mark, and a
message arriving after a later one from the same sender would be dropped. Three things enforce
the order, and each is needed: the one-at-a-time publisher (S3), the broker's sequence (stream
order is acceptance order), and the checked session (R1). A durable consumer used the ordinary
way is **not** enough: it redelivers an unacknowledged message after `AckWait`, behind newer
ones, and a receiver that had restarted in between would take the newer one first and then drop
the older as a duplicate.

## 5. The crash windows

**W1. Sender crashes before the publish.**
The tick that posted `m` either survives the crash or does not (J4). If it does not, `m` never
existed in the surviving history and, by S1, never left the process. If it does, `m` is in the
recovered outboxes: a message leaves an outbox only through an `OutboxAck`, and the link had
admitted none because it had no PubAck. `Recovered` queues it, the publisher sends it, and
section 4 applies. *Tests: `TestSenderCrashBeforePublish`, both crash kinds.*

**W2. Sender crashes after the publish, before the tick with the `OutboxAck` is durable.**
The broker has `m`. In the recovered state `m` is still in the outbox (the acknowledging tick was
lost, or was never admitted), so the new process publishes it again under the same broker ID
with the same bytes (S2). Inside the broker's duplicate window the broker answers
`duplicate` and stores nothing. Outside it the stream holds a repeat; the receiver has taken the
first, its mark is at or above `m`, and the repeat is dropped at `Admit` and acknowledged once
that is durable. If instead the acknowledging tick survived the crash, `m` is gone from the
outbox and nothing is sent again, which is right because the PubAck had arrived.
*Tests: `TestSenderCrashAfterPublish`, `TestRepublishOutsideTheDuplicateWindow`.*

**W3. Receiver crashes before the applying tick is durable.**
Tick N took `m`. The link has not acknowledged the delivery (R3). If N is lost, the recovered
state has neither `m`'s effects nor its mark (R2), the message is still in the stream, the next
session delivers it, and it is taken once in the history that survives. If N survived (the
process died, the operating system kept the log), effects and mark are both there and the
redelivery is a duplicate. *Tests: `TestReceiverCrashBeforeDurable`, both crash kinds.*

**W4. Receiver crashes after the tick is durable, before the broker acknowledgement.**
Effects and mark are durable, the message is still in the stream. It is redelivered and found
below the mark. This does not depend on the broker's duplicate window, which is about
publishes, nor on where recovery starts: the mark is in every snapshot taken after tick N, and
a replay from an earlier snapshot rebuilds it from the logged signal.
*Tests: `TestReceiverCrashAfterDurableBeforeAck`, with recovery from a later snapshot and with
the duplicate window expired.*

**W5. The broker restarts.**
*Stopped cleanly or killed.* The stream, the PubAck'ed messages in it, the consumer and the
duplicate window survive (measured on nats-server 2.15: 2,000 of 2,000 PubAck'ed messages
present after SIGKILL). What was in flight is lost and each loss is one of the cases above:
a lost PubAck makes the publisher send the same message again (W2 without the crash); a lost
delivery ends the session, and the next starts at the oldest unacknowledged message (R1); a lost
acknowledgement leaves the message in the stream, to be redelivered and found a duplicate.
*The broker loses acknowledged data* (machine crash under the default two-minute fsync interval
on one node; a wiped store). This breaks A3 and the claim: a PubAck'ed message that is gone is
lost, because its sender has already forgotten it. It is never duplicated and never reordered:
marks stay valid and later messages flow. Deployments that need the claim across a broker
machine crash run JetStream with `sync_interval: always` or three replicas.
*Test: `TestBrokerRestart`.*

**W6. A tick that takes inbound messages panics.**
The journal runs it again without its commands (J3). Every `Arrived` signal stays, so every
mark moves; every inbound command of that tick is answered `internal` with `ErrTickAborted`.
The `Batch` command the link admits beside them is gone too, so the module's system knows, in
the retried tick, that the commands of the messages it takes did not run, and records a dead
letter owed for each in `Inbox.Owed` (section 6). The link dead-letters each of them with reason
`tick aborted`: the one that caused the panic and the innocent ones beside it, because the
journal cannot tell them apart and neither can the link. None is redelivered to a system, ever.
If the retry panics as well the shard halts, nothing commits, and the messages stay in the stream
for the next start. The acknowledgements admitted with that tick removed nothing either: their
messages are still in the outbox, and the next start publishes them again (W2).
*Tests: `TestPoisonMessage`, `TestPoisonMessageIsNotRedeliveredForEver`,
`TestOwedDeadLettersAfterTheBrokerHasThem`.*

**W7. The link itself loses its place** (reconnect, pull error, a redelivery after `AckWait`).
It starts a new session. Deliveries of the old one that were not admitted are dropped and come
again from the stream; acknowledgements addressed to the old consumer go nowhere, which is safe,
and the messages they were for come again and are found duplicates.
*Tests: `TestReaderStartsOverWhenItsConsumerIsDeleted`, `TestRedeliveryMakesTheReaderStartOver`,
`TestStaleDeliveriesAreDropped`.*

**W8. A run is reset.** The outboxes and `Inbox` are per shard: a reset touches neither.
*Test: `TestResetKeepsTheMarks`.*

**W9. A journal is started from nothing.**
*The sender's.* It has a new history number (A4), so its IDs, which start again at tick 1, are
under marks of their own.
*The receiver's.* Its marks are empty. It takes what is still in its stream, in order. A
message its former life took but had not acknowledged is taken again; the state that first took
it no longer exists.
*Tests: `TestNewJournalOfTheSender`, which also shows what a reused history number costs, and
`TestNewJournalOfTheReceiver`.*

**All of them at once.** `TestRandomCrashes` drives two shards that both post through a seeded
schedule of ticks, withheld syncs, pauses, crashes of either kind on either side and broker
restarts, and checks the claim at the end; `TestRandomReceiverCrashes` does the same with only
the receiver crashing. `ISC_SEEDS` sets how many seeds they run.

## 6. What happens to a message that cannot be applied

| Case | Found | Mark moves | Dead letter published |
|---|---|---|---|
| Envelope does not decode; subject's sender is not the envelope's; not addressed to this shard | reader | no (no trustworthy sender or ID) | before the acknowledgement |
| Receiver has no such type; type is not a command; command does not accept `Shards`; body does not decode | reader | yes, signal alone | **before** the signal is admitted |
| Tick aborted (W6) | the module's system, in the retried tick | yes, in the same tick, which also records the dead letter as owed | after the tick is durable; the debt is forgotten by a later tick, and the broker ack waits until that tick is durable |
| Core answered `unhandled`, `forbidden` or `unknown` | `Committed` | yes, it already has | after the tick; broker ack waits for it |
| A posted message's address is not `<project>.<shard>` | sender | n/a | to the sender's own dead-letter stream, then `OutboxAck` |

Dead letters go to `ISC_DEAD_<project>_<shard>` on `<to>.dead.<from>`, with the original bytes
and headers naming the reason. The order "publish the dead letter, then move the mark" in the
second row is what makes that row lossless: once the mark has moved, a redelivery is a
duplicate and is dropped without a second look. The duplicate check runs before validation, so a
redelivered dead letter is not published twice.

The third row cannot have that order, since the mark moves inside the tick that reveals the
problem. It is lossless by a debt instead:

**D1. From the tick that takes a message whose command it lost until a durable tick forgets
it, `Inbox.Owed` records the message's dead letter as owed, and the message is in the stream.**
The retried tick records the debt beside the mark (W6), so the two commit together (J2) and are
in every snapshot and replay. The link forgets a debt only by admitting `Buried` for it, and does
that only after the broker has accepted the dead letter; it acknowledges the delivery only after
`Durable` covers the tick with `Buried`. So whatever a crash keeps:

- the debt and not the dead letter: the message comes again, is found a repeat, and the link
  sees the debt in its copy of `Inbox.Owed` (read at `Recovered`): it publishes the dead letter,
  admits `Buried`, and acknowledges after that tick is durable;
- the debt and the dead letter: the same, and the dead letter goes out again under the broker ID
  it had (`dead/<sender>/<history>/<tick>/<seq>`): the broker drops it inside the duplicate
  window, and the stream keeps a second copy outside it. Dead letters are at least once;
- neither the debt nor the message: the tick with `Buried` was durable before the
  acknowledgement, and the dead letter is in the broker.

Exception: if the broker refuses even the bodyless fallback dead letter for good (for example, a
permanent stream policy rejection rather than a transient outage), the link logs the error, does
not count the dead letter as published, and still admits `Buried` to forgive the debt rather than
wedging the inbox forever.

*Tests: `TestPoisonMessageIsNotRedeliveredForEver` (a crash after the retried tick is durable
and before anything reaches the broker) and `TestOwedDeadLettersAfterTheBrokerHasThem` (after
the dead letters are in the broker and before the tick with `Buried` is durable), each with both
kinds of crash.*

The fourth row, `unhandled` (a system that holds the command did not call `Each` that tick) and
`forbidden` or `unknown` (which the reader's own checks make unreachable), keeps the old order and
its hole: the verdict is known only from the tick's replies, after the mark has moved, and a
crash between that tick becoming durable and the dead letter's PubAck loses the dead letter (the
journal's record of the tick still holds the inputs). Closing it needs the verdict inside the
tick, which the core does not give a system (section 8).

*Tests: `TestDeadLetters`, `TestPoisonMessage`, `TestPoisonMessageIsNotRedeliveredForEver`,
`TestOwedDeadLettersAfterTheBrokerHasThem`, `TestInboundRepliesThatAreNotOK`,
`TestUnroutableAddress`.*

A reply to an inbound command goes nowhere in v1. A reply that is not `ok` is logged and counted.
A receiver that owes the sender an answer posts one (section 1.1).

## 7. The assumptions, checked, and the holes found

**A1, the ID-stability argument in the brief.** It holds under `SyncBatch` for one build (J1,
J3, and the fact that a halted tick takes no ID). Holes:

1. *`SyncNone`.* The watermark is then "written", not "synced". A machine crash can lose a tick
   below it after the link published its messages (the same ID can then name other content) or
   after the link acknowledged a delivery (the message is lost). `SyncNone` gives exactly-once
   across process crashes only. Closed by the host for the default: it refuses to start a shard
   with links on a journal that does not sync (`WORLD_JOURNAL_SYNC=none`), unless told to
   accept the loss (`WORLD_UNSYNCED_EFFECTS=true`, `server.Options.UnsyncedEffects`, which covers
   every external effect the host holds until its tick is durable), which is for development and
   tests.
2. *Another build.* The journal replays records written under another schema or config hash
   without checking digests (`Recovery.Unverified`), and the hashes cannot see a change to a
   system's code. A durable, published tick could then be run again by code that posts something
   else under the same ID. Closed by the host: the journal records each tick's simulation
   version (the hash of the executable and the config hash), and a binary refuses to recover
   history another version logged after the last snapshot (`journal.ErrSimVersion`); a clean
   stop leaves none.
3. *A panic that does not repeat.* Closed by the commit record: the watermark covers a tick only
   once the record of its outcome is synced, and a recovery replays such a tick and checks it,
   never runs it again as a live tick. A rerun panic is a divergence, and the recovery stops.

**A2.** Two processes on one address would both publish from the same outbox (harmless: same
IDs, same order) and both read the inbox, each deleting the other's consumer. Nothing in the
link prevents it. The journal's file storage does, for two processes on one directory: it takes
an exclusive lock (`journal.ErrLocked`). Two processes with one address and two directories are
two journals, and A4 makes them two senders; they would still fight over one inbox.

**A3.** See W5. Also: the inbox stream must never drop a message for a limit, so it has no age
limit and discards *new* messages when a size limit is set; the publisher then retries, and the
message waits in the outbox, which is where back-pressure belongs. A full stream is not a
refusal for good: the link never parks a destination for it (section 8.1).

**A4.** `history` is a random non-zero number the host draws when it starts a journal from
nothing, keeps beside the journal and passes unchanged on every later start; the host refuses to
start an existing journal whose history is missing. It is not derived from the genesis time:
`world.Options.Genesis` defaults to the Unix epoch, the journal then records genesis 0, and every
journal would share history 0, so that after a wipe the new life's IDs would fall under the old
marks and receivers would drop them silently. `Recovered` refuses `history == 0` (`ErrHistory`)
for that reason. What the link cannot check is that the number is new for a new journal: two
lives of one address that are given the same number are one sender to every receiver.

**A5.** The envelope names the type by wire name, `<module>.<TypeName>`, so both shards must
declare the type in a module of the same name: `Outbox[T]` on one, `Command[T](From(Shards))` on
the other. One shard cannot declare one Go type as both, so a two-way exchange uses one type per
direction. Field numbers come from each shard's own lock; the body is decoded by protobuf rules
(unknown fields skipped, missing fields zero), so adding fields is compatible and a field
numbered differently on the two sides is not detected. The envelope carries the sender's epoch
and schema hash; they are logged with every dead letter.

## 8. Limits

- Effects follow posting order per command type, not across types (section 1.1).
- One message in flight per destination: throughput to one shard is one PubAck round trip per
  message, about twenty thousand messages a second through a broker in the same process
  (`BenchmarkThroughput`). A destination that cannot be reached holds up only its own queue.
- `Inbox` keeps one mark per sender and history, for ever.
- A poison tick dead-letters every inbound message admitted in it (W6).
- A dead letter for an inbound command that its system did not reach (`unhandled`) is lost if the
  receiver crashes after the tick is durable and before the broker has the dead letter (section
  6). A tick that panicked owes its dead letters in state and loses none.
- The outbox is bounded per destination only when the shard sets `world.Options.Outbox` (section
  8.1); the link reports its depth and the age of its oldest message either way.

### 8.1 Bounds, and a message the broker will never take

**Bounds at the post.** `world.Options.Outbox` (`world.OutboxLimits`) bounds, for each
destination, how many messages and how many bytes the outboxes may hold, and how large one
message may be. `intershard.Sizer(addr, lock)` measures a message as the link publishes it: the complete
envelope and the header that carries its broker ID, which is what the broker compares with its
`max_payload`. With `MessageBytes` at the broker's `max_payload` (`DefaultMaxPayload` unless the
server says otherwise), a message the broker would refuse is refused by `Post.To` instead, in the
tick that posts it, and the system sees `ErrMessageTooLarge`; a destination that holds its budget
gives `ErrOutboxFull`. Nothing is posted and no ID is taken, so the outbox, and with it the
snapshots, stop growing when a destination is away for long.
*Tests: `TestSizerRefusesWhatTheBrokerWouldRefuse`, `TestOutboxLimitsReplayAfterACrash`, and the
core's `TestOutboxLimits*`.*

The answer is computed, not read from the broker: the limits are configuration, the size depends
on the message, the address and the lock, and the broker ID's history number is counted at its
widest, twenty digits, so a shard recovered or replayed under the same configuration refuses the
same posts. A host must keep the limits fixed for a journal's life and feed them to the config
hash it gives the journal (`journal.Options.ModuleConfig`): the journal does not compare them.

A receiver whose answer (section 1.1) is refused by a limit chooses in its own code: return
`Reject` and undo the operation with the answer, or keep the operation and keep the answer in its
own state to post when the destination has room.

**A message the broker refuses for good.** A limit that is not set, or set above what the
broker takes, lets through a message the broker refuses whatever the link does: larger than the
connection's `max_payload` (`nats.ErrMaxPayload`) or the stream's `max_msg_size` (error 10054).
Retrying it for ever would freeze its destination, and skipping it would break S3. The link
**parks** the destination instead:

- the publisher stops; the message and everything behind it stay in the outbox, in order;
- the link admits a `Parking` signal, and the module's system records the destination, the
  message's ID and the broker's answer in the per-shard singleton `Outbound`: the record is
  state, in every snapshot, and survives the process;
- `Stats.Parked`, the gauge `world.isc.outbox.parked` and an error log say so.

A new process finds the record and tries the message once more; a broker that still refuses it
parks the destination again. An operator resolves it with one of two calls on the link:

- `Retry(to)`, after making the broker take the message (a larger `max_payload` or
  `max_msg_size`, and the connection reconnected): the link publishes from the refused message
  on, and the first message the broker takes clears the record;
- `Drop(to)`, when the message is not to be delivered: the link publishes a dead letter to the
  sender's own dead-letter stream with reason `rejected by the broker`, the broker's answer and
  no body, acknowledges the message out of the outbox, clears the record and goes on. The drop is
  durable when the tick with the acknowledgement is; a crash before it parks the destination
  again.

The host exposes both to its operators. *Tests: `TestARefusedMessageParksItsDestination`,
`TestAParkedDestinationOutlivesTheProcess`.*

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
