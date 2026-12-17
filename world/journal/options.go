package journal

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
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
	// Lock is the text of the world.lock the catalog was bound to. It is stored inside every
	// snapshot, so that a later build with a grown schema can still load it.
	Lock string
	// World holds the simulation options. Recovery requires the same tick rate and
	// genesis time as the recorded world.
	World world.Options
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
	// ErrSimVersion) or whose schema or config hash differs (ErrBuildMismatch). A
	// replay counts another build’s records as unverified. The zero value means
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
	// outbox, rebuilds it from these. A result is valid until the call returns.
	OnRecoveredTick func(res world.TickResult)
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
	SnapshotExtra func(dst []byte, res *world.TickResult) []byte
	// OnRecoveredSnapshot, when set, is called by Recover once, with the tick and the host's
	// section of the snapshot the shard was loaded from, before any call of OnRecoveredTick. The
	// section is nil for a snapshot that has none: one written by a host without SnapshotExtra.
	// It is valid until the call returns. It is not called for a storage that held nothing.
	OnRecoveredSnapshot func(tick world.TickNum, extra []byte)
	// OnDurable, when set, is called from the writer's goroutine each time the durable watermark
	// may have moved: after a batch of the log was written and, under SyncBatch, synced. It must
	// not block and must not call the journal. Durable belongs to the goroutine that drives the
	// shard, so a host wakes that goroutine from here and reads the watermark there, instead of
	// finding out at its next tick.
	OnDurable func()
	// OnAbort, when set, is called by the driver on its own goroutine with every abort of a live
	// tick: the *world.AbortError, with the system's name and the stack.
	OnAbort func(tick world.TickNum, err error)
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

	if _, err := world.TickInterval(o.World.TickRate); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}

	if o.World.TickRate == 0 {
		o.World.TickRate = world.DefaultTickRate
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
func ConfigHash(sim *world.World, moduleConfig []byte) [sha256.Size]byte {
	h := sha256.New()

	writeLen := func(n int) {
		var buf [8]byte

		binary.LittleEndian.PutUint64(buf[:], uint64(n)) //nolint:gosec // a slice or string length
		h.Write(buf[:])
	}

	write := func(s string) {
		writeLen(len(s))
		h.Write([]byte(s))
	}

	for _, sys := range sim.InitSchedule() {
		write("init")
		write(sys.Name)
		write(string(sys.Stage))
	}

	for _, sys := range sim.Schedule() {
		write("system")
		write(sys.Name)
		write(string(sys.Stage))
	}

	write("config")
	writeLen(len(moduleConfig))
	h.Write(moduleConfig)

	var sum [sha256.Size]byte

	h.Sum(sum[:0])

	return sum
}

// TickRecord is what the log holds about one tick before it runs: its number, its inputs and the
// shard's digest before it. It is appended before the tick runs; the tick's outcome follows it in
// a commit record, which the driver appends once the tick has committed.
type TickRecord struct {
	Tick world.TickNum
	// PrevDigest is the shard's digest when the record was written, which is its digest after the
	// tick before. A replay that reaches the record with another digest has diverged.
	PrevDigest uint64
	Inputs     []world.Input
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
	LastSnapshot world.TickNum
}
