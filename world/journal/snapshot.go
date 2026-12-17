package journal

import (
	"fmt"

	"github.com/argus-labs/world-engine/world"
)

// snapshotJob is one snapshot on its way to storage.
type snapshotJob struct {
	tick uint64
	data []byte
	has  bool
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
func (j *Journal) Snapshot(tick world.TickNum, state []byte) error {
	if !j.started.Load() {
		return ErrNotRecovered
	}

	shard := j.shard.Load()

	// The envelope's digest is the shard's as it is now, so the bytes have to be of this tick. A
	// snapshot whose bytes are not the shard's state is refused by the recovery that loads it.
	if at := shard.TickNum(); tick != at {
		return fmt.Errorf("%w: a snapshot of tick %d, and the shard is at tick %d", ErrOptions, tick, at)
	}

	buf := append(j.beginSnapshot(tick), state...)
	if err := j.commitSnapshot(tick, shard.Digest(), buf, true, nil); err != nil {
		return err
	}

	shard.InvalidateResources()

	return nil
}

// beginSnapshot returns a buffer holding the start of a snapshot envelope for the bound shard as
// it is now. The caller appends the state and passes the buffer to commitSnapshot.
func (j *Journal) beginSnapshot(tick world.TickNum) []byte {
	r := j.run

	j.mu.Lock()

	var buf []byte
	if n := len(r.spare); n > 0 {
		buf, r.spare = r.spare[n-1][:0], r.spare[:n-1]
	}

	j.mu.Unlock()

	return beginEnvelope(buf, &envelope{
		tick: uint64(tick), digest: j.shard.Load().Digest(),
		genesis: r.header.genesis, tickRate: r.header.tickRate, epoch: r.header.epoch,
		schema: r.header.schema, config: r.header.config, simVersion: r.header.simVersion, revision: j.revision,
		lock: j.opts.Lock, hasExtra: j.opts.SnapshotExtra != nil,
	})
}

// commitSnapshot finalizes buf (when non-nil) and atomically appends any kindSnapshot marker and
// stages the snapshot job under one lock acquisition so a failure never leaves an orphan marker
// in the log and both travel in the same writer batch.
func (j *Journal) commitSnapshot(
	tick world.TickNum, digest uint64, buf []byte, mark bool, res *world.TickResult,
) error {
	r := j.run

	if buf != nil {
		var err error

		if buf, err = j.finalizeSnapshot(buf, res); err != nil {
			j.recycleLocked(r, buf)
			return err
		}
	}

	j.mu.Lock()

	if err := j.waitSnapshotReady(r, mark); err != nil {
		if buf != nil {
			r.recycle(buf[:0])
		}

		j.mu.Unlock()

		return err
	}

	if mark {
		before := len(r.pending)
		r.pending = appendMarker(r.pending, kindSnapshot, uint64(tick), digest)
		r.wake = true
		r.seq++
		r.pendingSeq = r.seq
		r.segBytes += len(r.pending) - before
		r.stats.Bytes += uint64(len(r.pending) - before) //nolint:gosec // a slice grew
	}

	if buf != nil {
		if r.snap.has {
			j.dropSnapshotCut(r)
			r.stats.SnapshotsSuperseded++
			r.snapDone++
			r.recycle(r.snap.data)
		}

		r.snap = snapshotJob{tick: uint64(tick), data: buf, has: true}
		r.snapReq++
	}

	j.mu.Unlock()
	j.work.Signal()

	if buf != nil {
		// The records after a snapshot go in a segment of their own, so that the segments before it
		// can be dropped when the snapshots that need them are.
		r.rotate = true
		r.snapTick, r.hasSnap = uint64(tick), true
	}

	return nil
}

func (j *Journal) finalizeSnapshot(buf []byte, res *world.TickResult) ([]byte, error) {
	if err := endEnvelope(buf, len(j.opts.Lock)); err != nil {
		return buf, err
	}

	if j.opts.SnapshotExtra != nil {
		from := len(buf)

		var err error

		if buf, err = endExtra(j.opts.SnapshotExtra(buf, res), from); err != nil {
			return buf, err
		}
	}

	return buf, nil
}

// waitSnapshotReady checks journal health and, when appending a marker to the log, waits for
// pending log space. The caller holds j.mu.
func (j *Journal) waitSnapshotReady(r *journalRun, mark bool) error {
	if mark {
		return j.waitForSpace(r)
	}

	if r.err != nil {
		return r.err
	}

	if j.closing {
		return ErrClosed
	}

	if r.aborted {
		return ErrNotRecovered
	}

	return nil
}

func (j *Journal) recycleLocked(r *journalRun, buf []byte) {
	if buf == nil {
		return
	}

	j.mu.Lock()
	r.recycle(buf[:0])
	j.mu.Unlock()
}

// A snapshot replaced before the writer takes it needs no segment for
// retention. Fold its pending cut back into the previous segment only
// when both fit. Cuts taken by the writer or required by size stay put.
func (j *Journal) dropSnapshotCut(r *journalRun) {
	if len(r.cuts) == 0 {
		return
	}

	last := len(r.cuts) - 1

	c := r.cuts[last]
	if c.base == r.snap.tick && c.prior <= j.opts.SegmentBytes-r.segBytes {
		r.cuts = r.cuts[:last]
		r.segBytes += c.prior
	}
}

// recycle keeps a snapshot buffer for the next snapshot. The caller holds Journal.mu.
func (r *journalRun) recycle(buf []byte) {
	const keep = 2

	if len(r.spare) < keep {
		r.spare = append(r.spare, buf)
	}
}
