package journal

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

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

	// shard is bound during Recover and cleared on rollback; read concurrently by Audit.
	shard atomic.Pointer[world.World]
	// started is true while a run's writer is active (between start and rollbackRecover).
	started atomic.Bool

	mu sync.Mutex
	// work wakes the writer; change wakes whoever waits for it.
	work   *sync.Cond
	change *sync.Cond
	// run holds all per-run state (writer coordination, counters, watermarks, stats).
	// It is non-nil only while a Recover has started a writer and has not rolled back.
	run *journalRun
	// staleDone holds the done channel of an aborted Recover writer that outlived IOTimeout
	// during rollbackRecover. While it remains open, Recover refuses to start a new writer and
	// Close waits for it under ctx before closing storage.
	staleDone <-chan struct{}
	closing   bool
	closed    bool
}

// journalRun holds all per-run state created by Recover and discarded by rollbackRecover.
// Keeping it in one struct resets every counter, watermark, buffer and stat atomically on rollback
// and isolates an aborted writer goroutine from any subsequent Recover attempt.
type journalRun struct {
	// Immutable once initialized by Recover/start.
	types  *inputTable
	header segmentHeader
	done   chan struct{}

	// Owned by the goroutine that drives the shard.
	seq uint64
	// bounds lists, oldest first, the ticks whose last log entry the writer had not synced when
	// last looked at.
	bounds []boundary
	// committed is the last tick the shard committed, and durable the last one whose every log
	// entry is known to be synced.
	committed world.TickNum
	durable   world.TickNum
	// snapTick is the tick of the last snapshot handed to the writer.
	snapTick uint64
	hasSnap  bool
	// rotate asks for a new segment at the next record; segBytes is what the current one holds.
	rotate   bool
	segBytes int
	// lastRecord is the tick of the last record in the log, this run's or an earlier one's. It is
	// the base of the next segment: see segmentHeader.
	lastRecord uint64

	// synced is the number of log entries this run's writer has made durable.
	synced atomic.Uint64

	// Protected by Journal.mu.
	writerCancel context.CancelFunc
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
	aborted  bool
	stats    Stats
}

func newJournalRun(types *inputTable, header segmentHeader) *journalRun {
	return &journalRun{
		types:  types,
		header: header,
		done:   make(chan struct{}),
	}
}

// boundary says that a tick is durable once seq log entries are synced.
type boundary struct {
	tick world.TickNum
	seq  uint64
}

// cut is a place in the pending log where a new segment starts.
type cut struct {
	off   int
	base  uint64
	prior int // bytes in the preceding segment, including earlier batches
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
		revision: opts.Catalog.Revision().ID,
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

	r := j.run
	j.advanceDurable(r)

	limit := maxFrameLen
	if j.hooks.maxFrame > 0 {
		limit = j.hooks.maxFrame
	}

	j.mu.Lock()

	if err := j.waitForSpace(r); err != nil {
		j.mu.Unlock()

		return err
	}

	before := len(r.pending)
	b, start := beginRecord(r.pending, uint64(rec.Tick), rec.PrevDigest, len(rec.Inputs))
	check := false

	for i := range rec.Inputs {
		var unbounded bool

		b, unbounded = r.types.appendInput(b, &rec.Inputs[i])
		if len(b)-start > limit {
			j.mu.Unlock()

			return fmt.Errorf("%w: record of tick %d is %d bytes (limit %d)",
				ErrFrameTooLarge, rec.Tick, len(b)-start, limit)
		}

		check = check || unbounded
	}

	if len(b)-start > limit {
		j.mu.Unlock()

		return fmt.Errorf("%w: record of tick %d is %d bytes (limit %d)",
			ErrFrameTooLarge, rec.Tick, len(b)-start, limit)
	}

	// Every entry of the ticks before this record has been appended: they are durable once the
	// writer has synced what is pending now.
	if len(r.bounds) == 0 || r.bounds[len(r.bounds)-1].seq != r.seq {
		r.bounds = append(r.bounds, boundary{tick: r.committed, seq: r.seq})
	}

	if r.rotate || r.segBytes >= j.opts.SegmentBytes {
		r.cuts = append(r.cuts, cut{off: before, base: r.lastRecord, prior: r.segBytes})
		r.rotate, r.segBytes = false, 0
	}

	r.lastRecord = uint64(rec.Tick)

	if check {
		r.checks = append(r.checks, before)
		r.stats.Checked++
	}

	endFrame(b, start)
	r.pending = b
	r.wake = true
	r.seq++
	r.pendingSeq = r.seq
	r.segBytes += len(b) - before
	r.stats.Records++
	r.stats.Bytes += uint64(len(b) - before) //nolint:gosec // a slice grew

	j.mu.Unlock()
	j.work.Signal()

	return nil
}

// mark appends a marker to the log.
func (j *Journal) mark(kind entryKind, tick world.TickNum, digest uint64) error {
	r := j.run

	j.mu.Lock()

	if err := j.waitForSpace(r); err != nil {
		j.mu.Unlock()

		return err
	}

	before := len(r.pending)
	r.pending = appendMarker(r.pending, kind, uint64(tick), digest)
	r.wake = true
	r.seq++
	r.pendingSeq = r.seq
	r.segBytes += len(r.pending) - before
	r.stats.Bytes += uint64(len(r.pending) - before) //nolint:gosec // a slice grew

	j.mu.Unlock()
	j.work.Signal()

	return nil
}

// commit appends the commit record of a tick that has just committed: its number and the digest
// it left. Unlike the other entries it does not wake the writer: it rides in the batch the next
// record starts, which every tick's record does, so a tick costs one sync and not two. A Sync, a
// snapshot or a halt takes it along as well. The tick is durable once its commit record is: see
// Durable.
func (j *Journal) commit(tick world.TickNum, digest uint64) error {
	r := j.run

	j.mu.Lock()
	defer j.mu.Unlock()

	if err := j.waitForSpace(r); err != nil {
		return err
	}

	before := len(r.pending)
	r.pending = appendMarker(r.pending, kindCommit, uint64(tick), digest)
	r.seq++
	r.pendingSeq = r.seq
	r.segBytes += len(r.pending) - before
	r.stats.Bytes += uint64(len(r.pending) - before) //nolint:gosec // a slice grew

	return nil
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

	r := j.run
	if r == nil || r.aborted || len(r.pending) == 0 || r.err != nil || j.closing {
		return
	}

	r.wake = true

	j.work.Signal()
}

// waitForSpace blocks while the pending log is over its limit. The caller holds j.mu.
func (j *Journal) waitForSpace(r *journalRun) error {
	waited := false

	for {
		switch {
		case r.err != nil:
			return r.err
		case j.closing:
			return ErrClosed
		case r.aborted:
			return ErrNotRecovered
		case len(r.pending) < j.opts.PendingBytes:
			return nil
		}

		if !waited {
			waited = true
			r.stats.Blocked++
		}

		j.change.Wait()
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
func (j *Journal) Durable() world.TickNum {
	if !j.started.Load() {
		return 0
	}

	r := j.run
	j.advanceDurable(r)

	return r.durable
}

func (*Journal) advanceDurable(r *journalRun) {
	synced := r.synced.Load()

	n := 0
	for n < len(r.bounds) && r.bounds[n].seq <= synced {
		r.durable = r.bounds[n].tick
		n++
	}

	if n > 0 {
		r.bounds = append(r.bounds[:0], r.bounds[n:]...)
	}

	if synced >= r.seq {
		r.durable = r.committed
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

	r := j.run
	if r == nil || r.aborted {
		if j.closed {
			return ErrClosed
		}

		return ErrNotRecovered
	}

	r.syncReq++
	want, wantSnap := r.syncReq, r.snapReq

	j.work.Signal()

	for r.syncDone < want || r.snapDone < wantSnap {
		switch {
		case r.err != nil:
			return r.err
		case r.aborted:
			if j.closed {
				return ErrClosed
			}

			return ErrNotRecovered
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
// closes without syncing and returns the failure. If a timed-out recovery rollback left an aborted
// writer still running, Close waits for it under ctx before closing storage and returns the context
// error without closing storage if ctx expires first.
func (j *Journal) Close(ctx context.Context) error {
	j.mu.Lock()

	if j.closing {
		j.mu.Unlock()
		return ErrClosed
	}

	j.closing = true
	r := j.run

	if r == nil {
		return j.closeWithoutRun(ctx)
	}

	if r.err == nil && !r.aborted {
		r.syncReq++
	}

	cancelWriter := r.writerCancel
	done := r.done

	j.work.Signal()
	j.change.Broadcast()
	j.mu.Unlock()

	err := waitDoneOrCtx(ctx, done)
	writerStopped := err == nil

	if cancelWriter != nil {
		cancelWriter()
	}

	j.mu.Lock()

	aborted := r.aborted
	if !aborted && r.err != nil {
		err = errors.Join(r.err, err)
	}

	j.closed = true
	j.change.Broadcast()
	j.mu.Unlock()

	if !writerStopped && aborted {
		return err
	}

	return errors.Join(err, j.storage.Close())
}

// closeWithoutRun finishes Close when no active run is installed. The caller holds j.mu with
// j.closing already set; closeWithoutRun releases j.mu.
func (j *Journal) closeWithoutRun(ctx context.Context) error {
	stale := j.staleDone
	if stale == nil {
		j.closed = true
		j.change.Broadcast()
		j.mu.Unlock()

		return j.storage.Close()
	}

	j.mu.Unlock()

	err := waitDoneOrCtx(ctx, stale)

	j.mu.Lock()

	if err == nil && j.staleDone == stale {
		j.staleDone = nil
	}

	j.closed = true
	j.change.Broadcast()
	j.mu.Unlock()

	if err != nil {
		return err
	}

	return j.storage.Close()
}

// waitDoneOrCtx waits for done to close, preferring an already-closed done over a cancelled ctx.
func waitDoneOrCtx(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	default:
	}

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("journal: close: %w", ctx.Err())
	}
}

// hasStaleWriter reports whether a previously timed-out rollback writer is still running.
// It clears staleDone once observed closed. The caller holds j.mu.
func (j *Journal) hasStaleWriter() bool {
	if j.staleDone == nil {
		return false
	}

	select {
	case <-j.staleDone:
		j.staleDone = nil
		return false
	default:
		return true
	}
}

// Err returns the error the journal failed with, or nil.
func (j *Journal) Err() error {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.run == nil || j.run.aborted {
		return nil
	}

	return j.run.err
}

// Stats returns the journal's counters.
func (j *Journal) Stats() Stats {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.run == nil || j.run.aborted {
		return Stats{}
	}

	stats := j.run.stats
	stats.PendingBytes = len(j.run.pending)

	return stats
}

// fail records the error the run stops with. The caller holds Journal.mu.
func (r *journalRun) fail(err error) {
	if r.err == nil {
		r.err = fmt.Errorf("%w: %w", ErrFailed, err)
	}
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
