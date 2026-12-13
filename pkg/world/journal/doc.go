// Package journal makes a shard's history durable: a log of the inputs of every tick, snapshots of
// the state, recovery of a shard from them after a crash, and replay of any stretch of the log.
//
// # Use
//
// A host opens a [Journal] on a [Storage], recovers its shard from it and drives the shard through
// a [Driver] from then on:
//
//	j, err := journal.Open(storage, journal.Options{Catalog: catalog, Lock: lockText})
//	recovery, err := j.Recover(shard) // the shard is at recovery.Tick
//	driver, err := journal.NewDriver(j, shard)
//	for {
//		res, err := driver.Tick(world.TickInput{Inputs: inputs})
//		...
//	}
//	err = driver.Close(ctx)
//
// [Driver.Tick] stands where the shard's Tick stood. Nothing else may tick the shard, and nothing
// may change its state between ticks: the log holds inputs, and a change that did not come from
// one is not in it.
//
// [Journal.Replay] reproduces a stretch of the log on another shard, built from the same modules,
// and [Journal.Range] returns the stretch the storage holds: the ticks from the one after its
// oldest snapshot to the last one logged.
//
// # What is logged
//
// A [TickRecord] is appended before its tick runs: the tick's number, its inputs, and the shard's
// digest before it. A commit record follows once the tick has committed, with the digest the tick
// left. Replay checks each tick against its commit record and the digest at the start of the next
// tick. Even the final tick can be checked against its commit record, which also tells recovery
// that the tick finished.
//
// New commit records store no command replies. Older version 3 records may include replies.
// Replay checks those replies for matching builds. For unchecked history, recovery uses the
// recorded replies when rebuilding sequence memory.
//
// An input is logged with its sender, its sequence number and its body, and a replay hands the
// shard the same three. A body is a command or an External signal, encoded by the wire codec of
// its type and named by its type ID; or a [world.OutboxAck], the host's word that a message
// the shard posted has been delivered, which has no type ID and is logged under a mark of its
// own; or something the shard refuses, a value of a type it has not registered or a pointer to
// nothing, which is logged as that, so that the replay is refused the same way. A string in a
// body comes back byte for byte, valid UTF-8 or not.
//
// The messages a shard has posted and the host has not acknowledged are state: a snapshot holds
// them, and a recovered shard has them. The acknowledgements are inputs, so a replay removes each
// message at the tick the live run removed it.
//
// Markers follow a record when something other than the inputs shaped what came next:
//
//   - an abort marker for each attempt at the tick that panicked;
//   - a halt marker when both attempts did, and the shard stopped;
//   - a reset marker when the tick committed a reset of the run, as a cross-check;
//   - a snapshot marker when a snapshot was taken outside the fixed interval.
//
// The markers exist because of one rule: every invalidation of the shard's derived resources is
// part of history. A resource such as a physics world is rebuilt from state when it is next used
// after an invalidation, and what it holds after a rebuild is not always what it held before. So
// the live run and a replay must lose their resources at the same ticks. Those are: every tick
// whose number the snapshot interval divides, whether or not a snapshot was written; every abort;
// every on-demand snapshot, a clean stop's included; and the start of a storage that held nothing.
// A recovery starts only from a snapshot, where the live run's resources were lost too. One piece
// of code, used by the driver, by Recover and by Replay, decides all of this. A rejected command
// also drops a resource it built (see world.Derived), but inside its tick: a replay that runs
// the tick drops it at the same point, and the log needs no marker for it.
//
// A replay does not run an attempt the log says aborted. It invalidates the resources, which is
// all the abort left, so it does not depend on the panic happening again.
//
// # Aborts
//
// When a tick panics the core rolls it back. The driver logs the abort and runs the tick again
// without its commands, answering each with [world.CodeInternal] in input order. Signals
// marked External stay in, and so do acknowledgements of outbox messages: they are the host's, and
// the host cannot send them again, or does not know that it has to. An acknowledgement in the
// attempt that panicked removed nothing; the one in the attempt that commits does.
//
// If the second attempt panics too, the shard is halted: the record, with the inputs that could
// not be run, both abort markers and a snapshot of the last committed state are made durable, and
// the driver returns a [HaltError], which matches [world.ErrShardHalted]. Every start after
// that recovers to the tick before and reports the halt, with the inputs, in [Recovery.Halt],
// until a tick has committed in the place of the one that halted the shard. The tick did not
// happen, so its acknowledgements did not either: the messages they named are still in the
// outboxes, and the acknowledgements are among the inputs the host gets back.
//
// # The log on storage
//
// The log is a sequence of segments. A segment is a header followed by frames; a frame is a
// length, a CRC-32C and a payload. The header carries what the records were written under: the
// snapshot interval, the tick rate, the genesis time, the lock's epoch and schema hash, the
// config hash (see [ConfigHash]) and the simulation version ([Options.SimVersion]). A frame cut
// short by a crash fails its length or its checksum, and ends its segment: nothing after it is
// read. A header is written on its own and synced before
// anything follows it, so a segment shorter than a header is one whose creation a crash cut short:
// it never held a record, and the next start removes it. A segment long enough to hold a header
// that does not start with one, Recover refuses with [ErrCorrupt]. A crash of the process never
// leaves one, but a power loss can, while the journal creates a segment: the file system may keep
// the header's length and not its bytes. Recovery cannot tell that segment, which held nothing,
// from damage, and stops until it is removed.
//
// Every run of the process starts a segment of its own, and a new segment starts after every
// snapshot and when one grows past [Options.SegmentBytes]. A recovery replays the log to its end.
// When the log's last record has no commit record after it, the process stopped before it wrote
// one, and may or may not have finished the tick: the recovery logs the record again in the new
// segment and runs it as a live tick, and the earlier copy is passed over by every later reader.
//
// # Snapshots
//
// A snapshot is the state as [wire.AppendState] encodes it, inside an envelope with the tick, the
// digest, the hashes above, a checksum, the revision of the world.lock the state was encoded
// under ([wire.Revision]) and the text of that lock. The lock travels with the snapshot so that a
// later build whose schema has grown can load it with nothing but its own lock: Recover hands the
// stored lock to [wire.DecodeStateFrom], a field added since is zero and a table added since is
// empty. A snapshot of the same schema is checked against its digest after it is loaded.
//
// A build loads a snapshot only when the snapshot's lock revision is in its own lock's history,
// at any epoch. A snapshot written under a sibling lock, generated separately from a common
// ancestor, may give one type ID to another type of the same shape, which nothing in the state
// tells apart; one written under a lock that descends from this build's is ahead of it. Recover
// and Replay refuse either with [ErrLockRevision].
//
// The newest [Options.KeepSnapshots] snapshots are kept, with every segment a replay from the
// oldest of them reads. A snapshot that fails its checksum is removed and the one before it used.
// When no stored snapshot can be used, Recover refuses with [ErrNoSnapshot] and writes nothing:
// a storage that held a snapshot held a history, and starting afresh would drop it.
//
// A host can keep state of its own with the shard's: what it must have back, as of the same tick,
// when a recovery starts from the snapshot, and that is not the shard's to hold. It sets
// [Options.SnapshotExtra], which the journal calls for every snapshot, on the goroutine that
// drives the shard, to append the host's section to the envelope. A snapshot at a snapshot tick is
// taken inside the driver's Tick, before the host has seen the tick's result, so the hook is
// given that result: a section that depends on the tick's replies takes them from there. A
// recovery hands the section of the snapshot it started from to [Options.OnRecoveredSnapshot],
// before the first [Options.OnRecoveredTick]. The journal does not read the section. A journal
// with no such hook writes the envelope it always wrote, and either kind of journal reads the
// other's snapshots; a build from before the section does not, and takes a snapshot with one for
// damaged.
//
// # Durability
//
// Appending does not wait for storage. One goroutine writes: it takes everything appended since
// it last looked, writes it and, under [SyncBatch], which is the default, syncs it. One sync
// covers every tick that ran during the sync before it. A tick's commit record does not wake the
// writer: it goes to storage with the next tick's record, so that a tick costs one sync and not
// two. [Journal.Durable] is the tick through which everything is synced, commit records included,
// so it trails the last tick by one while the shard runs, and catches up when it stops, a Sync
// runs, or [Journal.Flush] hands the last commit record over without waiting, as a host does when
// it pauses its shard. What must not leave the shard before its tick is durable, such as an outbox entry, waits
// for it. A recovery after any crash, of the process or of the machine, reaches at least that
// tick, and checks every tick up to it against the outcome its commit record holds. Under
// [SyncNone] the watermark is the tick through which everything is written, which a crash of the
// process keeps and a crash of the machine may not.
//
// Durable is the tick loop's to call, and the tick loop does not know when to: the writer does.
// [Options.OnDurable] is called by the writer, on its goroutine, each time a batch is written and
// synced and the watermark may therefore have moved, before it writes a snapshot the batch came
// with. A host uses it to wake its tick loop, which then reads the watermark and lets go of what
// waited for it.
//
// The log is synced through a snapshot's tick before the snapshot is written, under every policy.
// A recovery syncs the last segment it read before it writes anything that continues from it.
//
// Back-pressure: when more than [Options.PendingBytes] of log wait for the writer, the next
// append blocks until the writer has taken them. The shard slows to the speed of its storage; no
// tick runs unlogged and nothing is dropped. A snapshot that waits while storage is busy gives way
// to a newer one, since the log covers the gap.
//
// A failed log write or sync, or a storage panic, stops the journal for good ([ErrFailed]),
// and the host stops the shard. A snapshot that cannot be written is reported
// through [Options.OnError] and counted, and the journal goes on.
//
// # Other builds
//
// A log or snapshot written under another tick rate or genesis time is refused
// ([ErrConfigMismatch]). Without a simulation version, records with other schema or config hashes are replayed,
// because the alternative is to lose them, but their digests and their replies cannot be checked:
// the count is in [Recovery.Unverified], any legacy replies are taken from the log, and
// [Options.Strict] refuses them instead ([ErrBuildMismatch]). The way
// to change builds without an unchecked tick is to stop cleanly: the last snapshot is then all the
// next build needs.
//
// The hashes do not see the code of a system: a build that changes only what a system does has
// the schema hash and config hash of the build before it, and would replay that build's history
// as its own, checked against the recorded digests and any legacy replies.
// [Options.SimVersion] names the code. A build that knows its
// version replays only history that version wrote: [Journal.Recover] refuses a log whose records
// after the snapshot it starts from another version wrote ([ErrSimVersion]), before it replays or
// writes anything. A matching version still requires matching schema and config hashes
// ([ErrBuildMismatch]). Such records exist only after a crash or a kill, since a clean stop writes a
// snapshot after which there is nothing to replay. The upgrade is that stop: start the build that
// wrote the log, let it recover and stop it cleanly, and then start the new build, which may start
// from a snapshot of any version. A replay is not refused: it counts the records of another
// version as unverified.
//
// Every tick a recovery or a replay runs is counted once, by how it was checked ([Checks]):
// verified against the outcome the log records, reconstructed when the log ends before its last
// tick's commit record and holds no outcome to check, or unverified when another build wrote it.
// [Recovery] carries the counts, and [Journal.Audit] returns them for a replay, with the open tail
// it ran: a replay or a recovery that returns no error has not checked every tick unless both
// other counts are zero.
//
// # Storage
//
// [MemStorage] is for tests, and models what a crash keeps. [FileStorage] keeps segments and
// snapshots as files in one directory, and holds an exclusive lock on the directory from
// [NewFileStorage] until it is closed, which closing the journal does: a second storage on the
// same directory, in this process or another, is refused with [ErrLocked], and a process that
// dies gives the lock up. There is no object-store or message-stream backend: a test
// of one needs a service running beside it, and this package's tests need none. An object store
// has no append either, so a log on one is a design of its own and not a third implementation of
// [Storage].
//
// # Limits
//
// One body the shard runs cannot be read back: a value nested deeper than [wire.MaxDepth], which
// the encoder writes and no decoder follows. Only a type that holds itself, through a List or a
// Map, has such values, and which types those are is read once from the lock's schema: the ones
// from which a type that holds itself can be reached. The writer decodes a record that carries a
// body of one of them before it writes it, and stops the journal at one that does not decode
// ([ErrMalformedInput]), so the record is never durable and a recovery comes back to the tick
// before. Every other record goes to storage as the tick loop wrote it. [Stats.Checked] counts
// the records that were decoded.
//
// The host supplies the tick rate, the genesis time and its modules' configuration again in
// [Options], since the shard does not expose them: a host that passes other values than it built
// the shard with is not caught.
package journal
