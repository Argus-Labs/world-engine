package journal

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/argus-labs/world-engine/world"
)

var errStoragePanic = errors.New("journal: the storage panicked")

// segmentMeta is what retention needs to know about a segment.
type segmentMeta struct {
	id   uint64
	base uint64
}

// writer is the state of the journal's one writing goroutine. It sees bytes and never the shard.
//
// The tick loop appends frames to Journal.pending under the journal's mutex. The writer swaps that
// buffer for an empty one, writes what it took to the current segment and syncs it. Whatever
// accumulated meanwhile is the next batch, so one sync covers every tick that ran during the last
// one: a group commit.
type writer struct {
	j   *Journal
	run *journalRun
	// types decodes the input bodies that have to be checked. It is the writer's own: an
	// inputTable is not safe for concurrent use.
	types *inputTable
	// segs lists the segments in storage, oldest first. The last one is being written.
	segs []segmentMeta
	// snaps lists the ticks of the snapshots in storage that retention accounts for, ascending.
	snaps []uint64
	// dirty is set while the current segment holds bytes that are not synced.
	dirty bool

	spare       []byte
	spareCuts   []cut
	spareChecks []int
}

// batch is what the writer took from the journal in one swap.
type batch struct {
	log  []byte
	cuts []cut
	// checks lists where in log the records start whose input bodies have to be decoded before
	// the record is written, in ascending order.
	checks []int
	// seq is the number of log entries appended up to the end of log.
	seq  uint64
	snap snapshotJob
	// syncReq is the Sync count this batch satisfies once it is synced.
	syncReq uint64
	force   bool
}

// guard runs a storage call and turns a panic in it into an error, so that a broken storage
// stops the journal and not the process.
func guard(op func() error) error {
	var err error

	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%w: %v", errStoragePanic, r)
			}
		}()

		err = op()
	}()

	return err
}

func (w *writer) loop(ctx context.Context) {
	defer close(w.run.done)

	for {
		b, ok := w.take()
		if !ok {
			return
		}

		if !w.runBatch(ctx, &b) {
			return
		}
	}
}

func (w *writer) runBatch(ctx context.Context, b *batch) bool {
	j := w.j

	err := w.writeLog(ctx, b)
	w.spare, w.spareCuts, w.spareChecks = b.log[:0], b.cuts[:0], b.checks[:0]

	var snapErr error
	if err == nil {
		snapErr = w.afterLogWrite(ctx, b)
	}

	aborted, failErr := w.finishBatch(b, err, snapErr)
	canceled := ctx.Err() != nil

	if err != nil {
		if !aborted && (!canceled || !errors.Is(err, context.Canceled)) {
			j.report(failErr)
		}

		return false
	}

	if aborted || canceled {
		return false
	}

	if snapErr != nil {
		j.report(snapErr)
	}

	return true
}

func (w *writer) afterLogWrite(ctx context.Context, b *batch) error {
	if err := ctx.Err(); err != nil {
		if b.snap.has {
			return err
		}

		return nil
	}

	// The log is as durable as it gets, so the watermark moves now and not after the
	// snapshot that came with the batch is stored: whoever waits for a tick to be durable
	// does not wait for a snapshot's write as well.
	w.run.synced.Store(b.seq)

	if w.j.opts.OnDurable != nil {
		w.j.opts.OnDurable()
	}

	if b.snap.has {
		return w.writeSnapshot(ctx, b.snap)
	}

	return nil
}

func (w *writer) finishBatch(b *batch, err, snapErr error) (bool, error) {
	j := w.j
	r := w.run

	j.mu.Lock()
	defer j.mu.Unlock()

	if r.aborted {
		if b.snap.has {
			r.recycle(b.snap.data[:0])
		}

		j.change.Broadcast()

		return true, nil
	}

	if err != nil {
		r.fail(err)
	} else {
		r.syncDone = max(r.syncDone, b.syncReq)
		r.stats.Batches++
	}

	if b.snap.has {
		w.finishSnapshot(b.snap, err, snapErr)
	}

	j.change.Broadcast()

	return false, r.err
}

// take waits for work and takes it. It reports false when the journal is closing and nothing is
// left to write, or when Recover is rolling back the writer.
func (w *writer) take() (batch, bool) {
	j := w.j
	r := w.run

	j.mu.Lock()
	defer j.mu.Unlock()

	// A commit record alone does not start a batch: it waits for the record of the next tick, so
	// that a tick costs one write and one sync. A pending log at its limit is taken whatever it
	// holds, and so is what is left when the journal closes.
	for !r.aborted && !r.wake && !r.snap.has && r.syncDone >= r.syncReq && len(r.pending) < j.opts.PendingBytes {
		if j.closing {
			if len(r.pending) == 0 {
				return batch{}, false
			}

			break
		}

		j.work.Wait()
	}

	if r.aborted {
		return batch{}, false
	}

	r.wake = false

	b := batch{
		log: r.pending, cuts: r.cuts, checks: r.checks, seq: r.pendingSeq, snap: r.snap,
		syncReq: r.syncReq, force: r.syncDone < r.syncReq,
	}
	r.pending, r.cuts, r.checks, r.snap = w.spare, w.spareCuts, w.spareChecks, snapshotJob{}

	// The tick loop may be waiting for room in the pending log.
	j.change.Broadcast()

	return b, true
}

// finishSnapshot accounts for a snapshot the writer is done with. The caller holds j.mu.
func (w *writer) finishSnapshot(job snapshotJob, logErr, snapErr error) {
	r := w.run

	r.snapDone++
	r.snapErr = errors.Join(logErr, snapErr)

	if r.snapErr == nil {
		r.stats.Snapshots++
		r.stats.LastSnapshot = world.TickNum(job.tick)
	} else {
		r.stats.SnapshotErrors++
	}

	r.recycle(job.data[:0])
}

// writeLog appends a batch to the log, starting new segments where the batch says to, and syncs
// it if the policy, a waiting snapshot or a caller of Sync asks.
func (w *writer) writeLog(ctx context.Context, b *batch) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// A record that will not decode again must not become durable: a replay could not run it.
	good, verr := w.verify(b.log, b.checks)

	pos := 0

	for _, c := range b.cuts {
		if c.off >= good {
			break
		}

		if err := w.appendLog(ctx, b.log[pos:c.off]); err != nil {
			return err
		}

		if err := w.rotate(ctx, c.base); err != nil {
			return err
		}

		pos = c.off
	}

	if err := w.appendLog(ctx, b.log[pos:good]); err != nil {
		return err
	}

	if verr != nil {
		// Keep what came before the bad record, and stop.
		return errors.Join(verr, w.sync(ctx))
	}

	if w.j.opts.Sync == SyncBatch || b.snap.has || b.force {
		return w.sync(ctx)
	}

	return nil
}

// verify decodes the input bodies of the records in log that start at checks. It returns how many
// bytes of log are sound, and the error of the first record that is not.
//
// Almost no record is checked. The log gives back any body the wire codec wrote, except one
// nested deeper than the codec will decode, and only a value of a type that holds itself can be
// that deep: the tick loop marks the records that carry one. The shard runs such a body without
// complaint, so the check has to be made, and it is made here, off the tick loop.
func (w *writer) verify(log []byte, checks []int) (int, error) {
	for _, pos := range checks {
		n := int(binary.LittleEndian.Uint32(log[pos:]))

		if err := w.types.verify(log[pos+frameHeaderLen : pos+frameHeaderLen+n]); err != nil {
			return pos, err
		}
	}

	return len(log), nil
}

func (w *writer) current() uint64 {
	return w.segs[len(w.segs)-1].id
}

func (w *writer) appendLog(parent context.Context, data []byte) error {
	if len(data) == 0 {
		return nil
	}

	if err := parent.Err(); err != nil {
		return err
	}

	ctx, cancel := w.j.ioContextIn(parent)
	defer cancel()

	w.dirty = true

	err := guard(func() error { return w.j.storage.AppendSegment(ctx, w.current(), data) })
	if err != nil {
		return fmt.Errorf("append to segment %d: %w", w.current(), err)
	}

	return nil
}

func (w *writer) sync(parent context.Context) error {
	if !w.dirty {
		return nil
	}

	if err := parent.Err(); err != nil {
		return err
	}

	ctx, cancel := w.j.ioContextIn(parent)
	defer cancel()

	err := guard(func() error { return w.j.storage.SyncSegment(ctx, w.current()) })
	if err != nil {
		return fmt.Errorf("sync segment %d: %w", w.current(), err)
	}

	w.dirty = false

	w.j.mu.Lock()
	w.run.stats.Syncs++
	w.j.mu.Unlock()

	return nil
}

// rotate finishes the current segment and starts the next one. base is the tick of the last
// record before it.
func (w *writer) rotate(ctx context.Context, base uint64) error {
	if err := w.sync(ctx); err != nil {
		return err
	}

	return w.open(ctx, w.current()+1, base)
}

// open creates segment id with its header and makes its existence durable.
func (w *writer) open(ctx context.Context, id, base uint64) error {
	header := w.run.header
	header.base = base

	w.segs = append(w.segs, segmentMeta{id: id, base: base})

	if err := w.appendLog(ctx, appendSegmentHeader(nil, &header)); err != nil {
		return err
	}

	return w.sync(ctx)
}

// writeSnapshot stores one snapshot and then drops what retention no longer needs. The log is
// already synced through the snapshot's tick.
func (w *writer) writeSnapshot(parent context.Context, job snapshotJob) error {
	if err := parent.Err(); err != nil {
		return err
	}

	ctx, cancel := w.j.ioContextIn(parent)
	defer cancel()

	data := sealEnvelope(job.data)

	err := guard(func() error { return w.j.storage.WriteSnapshot(ctx, job.tick, data) })
	if err != nil {
		return fmt.Errorf("journal: snapshot %d was not written: %w", job.tick, err)
	}

	if parent.Err() != nil {
		return nil
	}

	if i, found := slices.BinarySearch(w.snaps, job.tick); !found {
		w.snaps = slices.Insert(w.snaps, i, job.tick)
	}

	w.prune(ctx)

	return nil
}

// prune keeps the newest snapshots and the segments a replay from the oldest of them reads.
// A segment is dropped when the base of the segment after it is at or below that snapshot's tick:
// every record it holds is then at or below it too. What cannot be removed now is tried again
// after the next snapshot.
func (w *writer) prune(ctx context.Context) {
	keep := w.j.opts.KeepSnapshots
	if keep < 0 {
		return
	}

	for len(w.snaps) > keep {
		tick := w.snaps[0]

		err := guard(func() error { return w.j.storage.RemoveSnapshot(ctx, tick) })
		if err != nil {
			w.j.report(fmt.Errorf("journal: snapshot %d was not removed: %w", tick, err))

			return
		}

		w.snaps = w.snaps[1:]
	}

	if len(w.snaps) == 0 {
		return
	}

	oldest := w.snaps[0]

	for len(w.segs) > 1 && w.segs[1].base <= oldest {
		id := w.segs[0].id

		err := guard(func() error { return w.j.storage.RemoveSegment(ctx, id) })
		if err != nil {
			w.j.report(fmt.Errorf("journal: segment %d was not removed: %w", id, err))

			return
		}

		w.segs = w.segs[1:]
	}
}
