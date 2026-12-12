package journal

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
)

var (
	// ErrFailed is returned once the journal has stopped because its storage failed, or because a
	// tick's commit record could not be logged. The cause is wrapped with it. A failed journal
	// accepts nothing more: the host stops the shard.
	ErrFailed = errors.New("journal: the journal has failed")
	// ErrClosed is returned by a journal that has been closed.
	ErrClosed = errors.New("journal: the journal is closed")
	// ErrNotRecovered is returned by a call that needs Recover to have run first.
	ErrNotRecovered = errors.New("journal: Recover has not run")
	// ErrRecovered is returned by a second call to Recover.
	ErrRecovered = errors.New("journal: Recover has already run")
	// ErrOptions reports options that cannot be used.
	ErrOptions = errors.New("journal: invalid options")
)

// SyncPolicy says when the journal's writer makes the log durable.
type SyncPolicy uint8

const (
	// SyncBatch syncs the log after every batch the writer takes from the tick loop: one sync per
	// tick while the writer keeps up, one per several ticks when it does not. A tick counts as
	// durable only once it is synced. This is the default.
	SyncBatch SyncPolicy = iota
	// SyncNone leaves syncing to the operating system, except before a snapshot is written and
	// when Sync or Close asks. A tick counts as durable once it is written. A crash of the process
	// loses nothing; a crash of the machine can lose what was written since the last sync. It is
	// for tests and development.
	SyncNone
)

// Defaults for the zero Options.
const (
	// DefaultSnapshotEvery is 30 seconds of ticks at the default tick rate. M0 measured that a
	// physics world rebuilt more often than its bodies take to fall asleep never sleeps, and every
	// snapshot tick rebuilds.
	DefaultSnapshotEvery = 600
	DefaultKeepSnapshots = 3
	DefaultSegmentBytes  = 64 << 20
	DefaultPendingBytes  = 32 << 20
	DefaultIOTimeout     = 30 * time.Second
)

// Options configures a Journal.
type Options struct {
	// Catalog is the shard's bound wire catalog. Input bodies and snapshots are encoded with it.
	Catalog *wire.Catalog
	// Lock is the text of the cardinal.lock the catalog was bound to. It is stored inside every
	// snapshot, so that a later build with a grown schema can still load it.
	Lock string
	// Shard is what the shard was built with. The journal records the tick rate and the genesis
	// time, and refuses to recover a shard into a log written under others.
	Shard cardinal.ShardOptions
	// ModuleConfig is the host's encoding of everything, besides the inputs, that decides what
	// the shard's systems compute: the configuration the modules were built with. It feeds the
	// config hash: see ConfigHash.
	ModuleConfig []byte
	// SnapshotEvery is the snapshot interval K, in ticks: after every tick whose number is a
	// multiple of K a snapshot is taken and the shard's resources are invalidated. Zero means
	// DefaultSnapshotEvery.
	SnapshotEvery uint64
	// KeepSnapshots is how many snapshots to keep, with the log segments needed to replay forward
	// from the oldest of them. Zero means DefaultKeepSnapshots. A negative number keeps
	// everything, which is what replaying any past tick needs.
	KeepSnapshots int
	// SegmentBytes is the size a log segment may reach before the next record starts a new one.
	// A new segment also starts after every snapshot. Zero means DefaultSegmentBytes.
	SegmentBytes int
	// PendingBytes is how many bytes of log may wait for the writer before Append blocks. Zero
	// means DefaultPendingBytes.
	PendingBytes int
	// Sync says when the log is made durable.
	Sync SyncPolicy
	// SimVersion names the simulation this build runs: everything that decides what the shard's
	// systems compute and that the schema hash and the config hash cannot see, the code of the
	// systems above all. The host derives it from the game's executable and its config hash. It
	// is written into every segment header and every snapshot.
	//
	// When it is set, Recover refuses unapplied history that another version wrote (see
	// ErrSimVersion), and a record of another version counts as written by another build: a
	// replay runs it without checking its digests, and counts it unverified. The zero value means
	// that the build does not know its version: nothing is refused for it, and the versions in the
	// log are not compared.
	SimVersion [32]byte
	// Strict makes Recover and Replay fail, with ErrBuildMismatch, on a record that was written
	// under another schema hash, config hash or, when SimVersion is set, simulation version.
	// Otherwise such records are replayed without checking digests, and counted.
	Strict bool
	// IOTimeout bounds each call to the storage, and how long a halt waits for durability. Zero
	// means DefaultIOTimeout.
	IOTimeout time.Duration
	// OnRecoveredTick, when set, is called by Recover with the result of every tick it runs again,
	// in order: the ticks replayed from the log, and the last one, which is run as a live tick when
	// the log has no commit record for it. A host that derives something from results, such as an
	// outbox or what its sessions remember of their commands, rebuilds it from these. The reply of
	// a replayed tick to a durable command is the one its commit record holds, which is what the
	// command's sender was told (see the package documentation). A result is valid until the call
	// returns.
	OnRecoveredTick func(res cardinal.TickResult)
	// SnapshotExtra, when set, gives every snapshot a section of the host's: bytes the journal
	// stores with the state and does not read. It is called on the goroutine that drives the
	// shard each time a snapshot is encoded, appends the section to dst and returns it. A host
	// keeps there what it derives from the results of ticks and must have back with the state,
	// such as what its session service remembers of its clients' commands.
	//
	// res says which results the section has to cover. A snapshot at a snapshot tick is encoded
	// inside that tick's Driver.Tick, or inside the Recover that runs the log's last record
	// again, before the caller has seen the tick's result: res is then that result, and the
	// section must be as of after it. For a snapshot taken between ticks, on demand, at a clean
	// stop, at a halt or at the first start of a storage, res is nil: the caller has seen every
	// result there is.
	SnapshotExtra func(dst []byte, res *cardinal.TickResult) []byte
	// OnRecoveredSnapshot, when set, is called by Recover once, with the tick and the host's
	// section of the snapshot the shard was loaded from, before any call of OnRecoveredTick. The
	// section is nil for a snapshot that has none: one written by a host without SnapshotExtra.
	// It is valid until the call returns. It is not called for a storage that held nothing.
	OnRecoveredSnapshot func(tick cardinal.TickNum, extra []byte)
	// OnDurable, when set, is called from the writer's goroutine each time the durable watermark
	// may have moved: after a batch of the log was written and, under SyncBatch, synced. It must
	// not block and must not call the journal. Durable belongs to the goroutine that drives the
	// shard, so a host wakes that goroutine from here and reads the watermark there, instead of
	// finding out at its next tick.
	OnDurable func()
	// OnAbort, when set, is called by the driver on its own goroutine with every abort of a live
	// tick: the *cardinal.AbortError, with the system's name and the stack.
	OnAbort func(tick cardinal.TickNum, err error)
	// OnError, when set, is called from the writer's goroutine with every error that does not
	// reach a caller: a snapshot that could not be written, storage that failed.
	OnError func(err error)
}

// normalize checks the options, fills in the defaults and returns the parsed lock.
func (o *Options) normalize() (*wire.Lock, error) {
	if o.Catalog == nil {
		return nil, fmt.Errorf("%w: no catalog", ErrOptions)
	}

	lock, err := wire.ParseLock(o.Lock)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}

	// The revision names the lock's history as well as what it pins, which every snapshot carries.
	if lock.Hash() != o.Catalog.SchemaHash() || lock.Revision() != o.Catalog.Revision() {
		return nil, fmt.Errorf("%w: Lock is not the lock the catalog was bound to", ErrOptions)
	}

	if o.Shard.TickRate <= 0 {
		o.Shard.TickRate = cardinal.DefaultTickRate
	}

	if o.SnapshotEvery == 0 {
		o.SnapshotEvery = DefaultSnapshotEvery
	}

	if o.KeepSnapshots == 0 {
		o.KeepSnapshots = DefaultKeepSnapshots
	}

	if o.SegmentBytes <= 0 {
		o.SegmentBytes = DefaultSegmentBytes
	}

	if o.PendingBytes <= 0 {
		o.PendingBytes = DefaultPendingBytes
	}

	if o.IOTimeout <= 0 {
		o.IOTimeout = DefaultIOTimeout
	}

	return lock, nil
}

// ConfigHash returns the config hash the journal writes in its headers for a shard: the SHA-256
// of the shard's Init schedule and schedule (each system's name and stage, in run order) and of
// moduleConfig, the host's encoding of the modules' configuration. Together with the schema hash,
// the tick rate and the genesis time, which the headers carry beside it, it names everything
// except the inputs that decides what the shard computes. Systems' configuration fields cannot be
// read from outside the core, so the host supplies them: Options.ModuleConfig.
func ConfigHash(shard *cardinal.Shard, moduleConfig []byte) [sha256.Size]byte {
	h := sha256.New()

	write := func(s string) {
		var n [8]byte

		binary.LittleEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}

	for _, sys := range shard.InitSchedule() {
		write("init")
		write(sys.Name)
		write(string(sys.Stage))
	}

	for _, sys := range shard.Schedule() {
		write("system")
		write(sys.Name)
		write(string(sys.Stage))
	}

	write("config")
	write(string(moduleConfig))

	var sum [sha256.Size]byte

	h.Sum(sum[:0])

	return sum
}

// TickRecord is what the log holds about one tick before it runs: its number, its inputs and the
// shard's digest before it. It is appended before the tick runs; the tick's outcome follows it in
// a commit record, which the driver appends once the tick has committed.
type TickRecord struct {
	Tick cardinal.TickNum
	// PrevDigest is the shard's digest when the record was written, which is its digest after the
	// tick before. A replay that reaches the record with another digest has diverged.
	PrevDigest uint64
	Inputs     []cardinal.Input
}

// Stats is a journal's counters, for the host's metrics.
type Stats struct {
	// Records and Bytes count what was appended to the log.
	Records uint64
	Bytes   uint64
	// Checked counts the records the writer decodes before it writes them, which are the ones
	// with an input of a type that can nest without limit: see ErrMalformedInput.
	Checked uint64
	// PendingBytes is how much of the log waits for the writer.
	PendingBytes int
	// Blocked counts the appends that had to wait for the writer.
	Blocked uint64
	// Batches and Syncs count the writer's writes and syncs of the log.
	Batches uint64
	Syncs   uint64
	// Snapshots counts the snapshots written. SnapshotsSuperseded counts the ones a newer one
	// replaced before the writer got to them; SnapshotErrors the ones storage refused.
	Snapshots           uint64
	SnapshotsSuperseded uint64
	SnapshotErrors      uint64
	// LastSnapshot is the tick of the newest snapshot written.
	LastSnapshot cardinal.TickNum
}

// Journal is a shard's input log and snapshots. Open it on a Storage, Recover a shard from it,
// and drive the shard through a Driver.
//
// Recover, Append, Snapshot, Durable and the Driver belong to the goroutine that drives the shard.
// Sync, Flush, Close, Stats and Err may be called from any goroutine. Replay reads the storage and a
// shard of its own, and may run beside the others.
type Journal struct {
	storage Storage
	opts    Options
	catalog *wire.Catalog
	// unbounded names the types whose values can nest deeper than the wire decoder follows.
	unbounded map[string]bool
	hooks     hooks
	// revision is the ID of the lock's own revision, which every snapshot names, and history
	// the IDs of every revision of the lock: the snapshots this build loads are of one of them.
	revision [32]byte
	history  [][32]byte

	// The fields below are set by Recover and constant afterwards.
	shard   *cardinal.Shard
	types   *inputTable
	header  segmentHeader
	started atomic.Bool
	done    chan struct{}

	// The fields below belong to the goroutine that drives the shard.
	seq uint64
	// bounds lists, oldest first, the ticks whose last log entry the writer had not synced when
	// last looked at.
	bounds []boundary
	// committed is the last tick the shard committed, and durable the last one whose every log
	// entry is known to be synced.
	committed cardinal.TickNum
	durable   cardinal.TickNum
	// snapTick is the tick of the last snapshot handed to the writer.
	snapTick uint64
	hasSnap  bool
	// rotate asks for a new segment at the next record; segBytes is what the current one holds.
	rotate   bool
	segBytes int
	// lastRecord is the tick of the last record in the log, this run's or an earlier one's. It is
	// the base of the next segment: see segmentHeader.
	lastRecord uint64
	// durableInputs is scratch for commit: the indexes of a tick's inputs that are durable commands.
	durableInputs []int

	// synced is the number of log entries the writer has made durable.
	synced atomic.Uint64

	mu sync.Mutex
	// work wakes the writer; change wakes whoever waits for it.
	work   *sync.Cond
	change *sync.Cond
	// pending is the part of the log the writer has not taken yet, and cuts the places in it
	// where a new segment starts.
	pending    []byte
	pendingSeq uint64
	cuts       []cut
	// checks lists where in pending the records start that the writer has to decode before it
	// writes them: the ones with a body of a type that can nest without limit.
	checks []int
	// wake is set when pending holds an entry that the writer is to take at once: anything but a
	// commit record, which waits for the next one.
	wake bool
	// snap is the snapshot waiting for the writer. A newer one replaces it.
	snap     snapshotJob
	snapReq  uint64
	snapDone uint64
	// snapErr is the outcome of the last snapshot the writer handled.
	snapErr error
	// spare holds snapshot buffers the writer is done with.
	spare [][]byte
	// syncReq counts the calls to Sync, and syncDone is the count the writer has satisfied.
	syncReq  uint64
	syncDone uint64
	err      error
	closing  bool
	closed   bool
	stats    Stats
}

// boundary says that a tick is durable once seq log entries are synced.
type boundary struct {
	tick cardinal.TickNum
	seq  uint64
}

// cut is a place in the pending log where a new segment starts.
type cut struct {
	off  int
	base uint64
}

// snapshotJob is one snapshot on its way to storage.
type snapshotJob struct {
	tick uint64
	data []byte
	has  bool
}

// Open returns a journal on a storage. It reads and writes nothing yet: Recover does.
func Open(storage Storage, opts Options) (*Journal, error) {
	if storage == nil {
		return nil, fmt.Errorf("%w: no storage", ErrOptions)
	}

	lock, err := opts.normalize()
	if err != nil {
		return nil, err
	}

	j := &Journal{
		storage: storage, opts: opts, catalog: opts.Catalog, unbounded: unboundedTypes(lock.Types),
		revision: opts.Catalog.Revision().ID, done: make(chan struct{}),
	}

	for _, r := range lock.History() {
		j.history = append(j.history, r.ID)
	}

	j.work = sync.NewCond(&j.mu)
	j.change = sync.NewCond(&j.mu)

	return j, nil
}

// Append hands the record of the tick about to run to the writer. It returns at once unless more
// than Options.PendingBytes of log are waiting, in which case it blocks until the writer has taken
// them: when storage is slower than the shard the shard slows down, and no tick runs unlogged.
// It fails once the journal has failed or closed.
//
// Append is the part of [Driver.Tick] that logs, and a host calls the driver. A record is only
// one of the things the log has to hold about a tick: see the package documentation for the rest,
// which the driver sees to.
func (j *Journal) Append(rec TickRecord) error {
	if !j.started.Load() {
		return ErrNotRecovered
	}

	j.advanceDurable()

	j.mu.Lock()

	if err := j.waitForSpace(); err != nil {
		j.mu.Unlock()

		return err
	}

	// Every entry of the ticks before this record has been appended: they are durable once the
	// writer has synced what is pending now.
	if len(j.bounds) == 0 || j.bounds[len(j.bounds)-1].seq != j.seq {
		j.bounds = append(j.bounds, boundary{tick: j.committed, seq: j.seq})
	}

	before := len(j.pending)

	if j.rotate || j.segBytes >= j.opts.SegmentBytes {
		j.cuts = append(j.cuts, cut{off: before, base: j.lastRecord})
		j.rotate, j.segBytes = false, 0
	}

	j.lastRecord = uint64(rec.Tick)

	b, start := beginRecord(j.pending, uint64(rec.Tick), rec.PrevDigest, len(rec.Inputs))
	check := false

	for i := range rec.Inputs {
		var unbounded bool

		b, unbounded = j.types.appendInput(b, &rec.Inputs[i])
		check = check || unbounded
	}

	if check {
		j.checks = append(j.checks, before)
		j.stats.Checked++
	}

	endFrame(b, start)
	j.pending = b
	j.wake = true
	j.seq++
	j.pendingSeq = j.seq
	j.segBytes += len(b) - before
	j.stats.Records++
	j.stats.Bytes += uint64(len(b) - before) //nolint:gosec // a slice grew

	j.mu.Unlock()
	j.work.Signal()

	return nil
}

// mark appends a marker to the log.
func (j *Journal) mark(kind entryKind, tick cardinal.TickNum, digest uint64) error {
	j.mu.Lock()

	if err := j.waitForSpace(); err != nil {
		j.mu.Unlock()

		return err
	}

	before := len(j.pending)
	j.pending = appendMarker(j.pending, kind, uint64(tick), digest)
	j.wake = true
	j.seq++
	j.pendingSeq = j.seq
	j.segBytes += len(j.pending) - before
	j.stats.Bytes += uint64(len(j.pending) - before) //nolint:gosec // a slice grew

	j.mu.Unlock()
	j.work.Signal()

	return nil
}

// commit appends the commit record of a tick that has just committed: its number, the digest it
// left, and the replies it gave to durable commands. inputs are the inputs of the tick's record
// and replies the tick's replies, one per input. Unlike the other entries it does not wake the
// writer: it rides in the batch the next record starts, which every tick's record does, so a tick
// costs one sync and not two. A Sync, a snapshot or a halt takes it along as well. The tick is
// durable once its commit record is: see Durable.
//
// A durable command's reply goes no further than the shard until its tick is durable, and so
// until the commit record that holds it is: what the command's sender is told is what the log
// says the command was answered, and what a recovery and a replay answer it.
func (j *Journal) commit(
	tick cardinal.TickNum, digest uint64, inputs []cardinal.Input, replies []cardinal.Reply,
) error {
	durable := j.types.durableInputs(j.durableInputs[:0], inputs)
	j.durableInputs = durable

	if len(replies) < len(inputs) {
		return j.stop(fmt.Errorf("journal: tick %d has %d replies for %d inputs", tick, len(replies), len(inputs)))
	}

	if n := commitLen(uint64(tick), durable, replies); n > maxFrameLen {
		return j.stop(fmt.Errorf(
			"journal: the commit record of tick %d would take %d bytes, more than the %d an entry of the log holds: "+
				"the replies to its durable commands are too long", tick, n, maxFrameLen))
	}

	j.mu.Lock()
	defer j.mu.Unlock()

	if err := j.waitForSpace(); err != nil {
		return err
	}

	before := len(j.pending)
	j.pending = appendCommit(j.pending, uint64(tick), digest, durable, replies)
	j.seq++
	j.pendingSeq = j.seq
	j.segBytes += len(j.pending) - before
	j.stats.Bytes += uint64(len(j.pending) - before) //nolint:gosec // a slice grew

	return nil
}

// stop fails the journal with err, about a tick whose commit record cannot be logged, and returns
// the journal's error. Nothing is logged after the tick's record, not even the snapshot a clean
// close takes: that snapshot would hold the tick's effects without the replies the log could not.
// A restart runs the tick again from its record.
func (j *Journal) stop(err error) error {
	j.mu.Lock()
	defer j.mu.Unlock()

	j.fail(err)

	return j.err
}

// Flush hands what is pending to the writer now instead of with the next tick's record, and
// returns at once without waiting for storage. A commit record does not wake the writer (see
// commit), so the last tick a shard ran stays pending until another tick runs: a host calls Flush
// when its shard stops ticking without stopping, as when a debugger pauses it or steps it, and the
// writer then writes the last commit record, syncs it under the sync policy, and Durable reaches
// the last tick. Flush does nothing when nothing is pending, or once the journal has failed or is
// closing. It is safe for concurrent use.
func (j *Journal) Flush() {
	j.mu.Lock()
	defer j.mu.Unlock()

	if len(j.pending) == 0 || j.err != nil || j.closing {
		return
	}

	j.wake = true
	j.work.Signal()
}

// waitForSpace blocks while the pending log is over its limit. The caller holds j.mu.
func (j *Journal) waitForSpace() error {
	waited := false

	for {
		switch {
		case j.err != nil:
			return j.err
		case j.closing:
			return ErrClosed
		case len(j.pending) < j.opts.PendingBytes:
			return nil
		}

		if !waited {
			waited = true
			j.stats.Blocked++
		}

		j.change.Wait()
	}
}

// Snapshot takes a snapshot of the bound shard, between ticks, from bytes the caller encoded:
// state is wire.EncodeState of the shard's view as it is now, and tick is the tick the shard is
// at. A host that has no bytes of its own calls [Driver.Snapshot], which encodes them.
//
// The snapshot is part of history, as every snapshot is: a marker goes into the log and the
// shard's resources are invalidated, so that a recovery that starts from the snapshot, with no
// resource built, and a replay that passes the marker, are where the live run is.
//
// The writer stores the snapshot after the log is durable through its tick, so that a stored
// snapshot never runs ahead of the log. Storage that is slower than snapshots are taken makes a
// waiting snapshot give way to a newer one: the log covers the gap. The journal copies state.
func (j *Journal) Snapshot(tick cardinal.TickNum, state []byte) error {
	if !j.started.Load() {
		return ErrNotRecovered
	}

	// The envelope's digest is the shard's as it is now, so the bytes have to be of this tick. A
	// snapshot whose bytes are not the shard's state is refused by the recovery that loads it.
	if at := j.shard.TickNum(); tick != at {
		return fmt.Errorf("%w: a snapshot of tick %d, and the shard is at tick %d", ErrOptions, tick, at)
	}

	if err := j.mark(kindSnapshot, tick, j.shard.Digest()); err != nil {
		return err
	}

	buf := j.beginSnapshot(tick)
	buf = append(buf, state...)

	if err := j.submitSnapshot(tick, buf, nil); err != nil {
		return err
	}

	j.shard.InvalidateResources()

	return nil
}

// beginSnapshot returns a buffer holding the start of a snapshot envelope for the bound shard as
// it is now. The caller appends the state and passes the buffer to submitSnapshot.
func (j *Journal) beginSnapshot(tick cardinal.TickNum) []byte {
	j.mu.Lock()

	var buf []byte
	if n := len(j.spare); n > 0 {
		buf, j.spare = j.spare[n-1][:0], j.spare[:n-1]
	}

	j.mu.Unlock()

	return beginEnvelope(buf, &envelope{
		tick: uint64(tick), digest: j.shard.Digest(),
		genesis: j.header.genesis, tickRate: j.header.tickRate, epoch: j.header.epoch,
		schema: j.header.schema, config: j.header.config, simVersion: j.header.simVersion, revision: j.revision,
		lock: j.opts.Lock, hasExtra: j.opts.SnapshotExtra != nil,
	})
}

// submitSnapshot ends the envelope in buf, which holds everything up to the end of the state, and
// hands it to the writer. res is the result of the tick the snapshot is taken in, for the host's
// section, or nil for a snapshot taken between ticks: see Options.SnapshotExtra.
func (j *Journal) submitSnapshot(tick cardinal.TickNum, buf []byte, res *cardinal.TickResult) error {
	if err := endEnvelope(buf, len(j.opts.Lock)); err != nil {
		return err
	}

	if j.opts.SnapshotExtra != nil {
		var err error

		from := len(buf)

		if buf, err = endExtra(j.opts.SnapshotExtra(buf, res), from); err != nil {
			return err
		}
	}

	j.mu.Lock()

	if j.err != nil || j.closing {
		err := j.err
		j.mu.Unlock()

		if err == nil {
			err = ErrClosed
		}

		return err
	}

	if j.snap.has {
		j.stats.SnapshotsSuperseded++
		j.snapDone++
		j.recycle(j.snap.data)
	}

	j.snap = snapshotJob{tick: uint64(tick), data: buf, has: true}
	j.snapReq++
	j.mu.Unlock()
	j.work.Signal()

	// The records after a snapshot go in a segment of their own, so that the segments before it
	// can be dropped when the snapshots that need them are.
	j.rotate = true
	j.snapTick, j.hasSnap = uint64(tick), true

	return nil
}

// recycle keeps a snapshot buffer for the next snapshot. The caller holds j.mu.
func (j *Journal) recycle(buf []byte) {
	const keep = 2

	if len(j.spare) < keep {
		j.spare = append(j.spare, buf)
	}
}

// Durable returns the durable-through watermark: the highest tick such that everything the log
// holds about it and about every tick before it has been synced to storage. A recovery after any
// crash, of the process or of the machine, reaches at least this tick, and reaches it with the
// outcome the live run had. What must not leave the shard before its tick is durable, such as an
// outbox entry, waits for this.
//
// Under SyncNone nothing is synced as it is written, and the watermark is the highest tick whose
// log entries have all been written: a recovery after a crash of the process reaches it, and a
// crash of the machine can lose ticks below it.
//
// A tick is durable once its commit record is, which goes to storage with the next tick's record
// or with a Sync: the watermark trails the last tick by one while the shard runs. A recovery
// replays every durable tick and checks it against the digest its commit record holds; it never
// runs one again as a live tick.
func (j *Journal) Durable() cardinal.TickNum {
	j.advanceDurable()

	return j.durable
}

func (j *Journal) advanceDurable() {
	synced := j.synced.Load()

	n := 0
	for n < len(j.bounds) && j.bounds[n].seq <= synced {
		j.durable = j.bounds[n].tick
		n++
	}

	if n > 0 {
		j.bounds = append(j.bounds[:0], j.bounds[n:]...)
	}

	if synced >= j.seq {
		j.durable = j.committed
	}
}

// Sync blocks until everything appended and every snapshot handed over before the call has
// reached storage and been synced there, whatever the sync policy. It returns the journal's error
// if it has failed, the context's if that ends first, and otherwise nil: a snapshot that could not
// be written is not an error here, because the log holds what it would have.
func (j *Journal) Sync(ctx context.Context) error {
	if !j.started.Load() {
		return ErrNotRecovered
	}

	stop := context.AfterFunc(ctx, func() {
		j.mu.Lock()
		j.change.Broadcast()
		j.mu.Unlock()
	})
	defer stop()

	j.mu.Lock()
	defer j.mu.Unlock()

	j.syncReq++
	want, wantSnap := j.syncReq, j.snapReq
	j.work.Signal()

	for j.syncDone < want || j.snapDone < wantSnap {
		switch {
		case j.err != nil:
			return j.err
		case ctx.Err() != nil:
			return fmt.Errorf("journal: sync: %w", ctx.Err())
		case j.closed:
			return ErrClosed
		}

		j.change.Wait()
	}

	return nil
}

// Close syncs what is pending, stops the writer and closes the storage. A journal that has failed
// closes without syncing and returns the failure.
func (j *Journal) Close(ctx context.Context) error {
	if !j.started.Load() {
		return j.storage.Close()
	}

	err := j.Sync(ctx)

	j.mu.Lock()
	already := j.closing
	j.closing = true
	j.work.Signal()
	j.mu.Unlock()

	if already {
		return ErrClosed
	}

	select {
	case <-j.done:
	case <-ctx.Done():
		err = errors.Join(err, fmt.Errorf("journal: close: %w", ctx.Err()))
	}

	j.mu.Lock()
	j.closed = true
	j.change.Broadcast()
	j.mu.Unlock()

	return errors.Join(err, j.storage.Close())
}

// Err returns the error the journal failed with, or nil.
func (j *Journal) Err() error {
	j.mu.Lock()
	defer j.mu.Unlock()

	return j.err
}

// Stats returns the journal's counters.
func (j *Journal) Stats() Stats {
	j.mu.Lock()
	defer j.mu.Unlock()

	stats := j.stats
	stats.PendingBytes = len(j.pending)

	return stats
}

// fail records the error the journal stops with. The caller holds j.mu.
func (j *Journal) fail(err error) {
	if j.err == nil {
		j.err = fmt.Errorf("%w: %w", ErrFailed, err)
	}

	j.change.Broadcast()
}

func (j *Journal) report(err error) {
	if j.opts.OnError != nil && err != nil {
		j.opts.OnError(err)
	}
}

func (j *Journal) ioContext() (context.Context, context.CancelFunc) {
	return j.ioContextIn(context.Background())
}

// ioContextIn is ioContext for a call made on behalf of a caller that brought a context.
func (j *Journal) ioContextIn(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, j.opts.IOTimeout)
}
