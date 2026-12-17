package journal

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/argus-labs/world-engine/world"
)

// Recovery is what Recover found and did.
type Recovery struct {
	// Checks says how each replayed tick was checked: the counts add up to Replayed.
	Checks

	// Fresh is set when the storage held nothing: no snapshot and no record. The shard keeps the
	// state it came with, and a snapshot of that state is the first thing in storage.
	Fresh bool
	// Snapshot is the tick of the snapshot the shard was loaded from, and SnapshotVersion the
	// simulation version of the build that took it, zero when that build did not know its own.
	// It differs from Options.SimVersion after an upgrade.
	Snapshot        world.TickNum
	SnapshotVersion [32]byte
	// Migrated is set when that snapshot was written under an earlier world.lock of the same
	// shard: fields added since are zero and tables added since are empty.
	Migrated bool
	// Tick is the tick the shard is at.
	Tick world.TickNum
	// Replayed is how many ticks were run again from the log, the rerun included.
	Replayed int
	// Rerun is set when the log's last record was logged and run again: the log had the record and
	// not its commit record, so the crash may have come before its tick finished.
	Rerun bool
	// TornBytes is how many bytes at the end of segments were dropped: frames the crash cut short.
	TornBytes int
	// SkippedSnapshots lists the snapshots newer than the one used that could not be.
	SkippedSnapshots []SkippedSnapshot
	// Halt is set when the last tick in the log aborted twice. The shard is at the tick before
	// it and is ready to be driven again; the inputs here are the ones that could not be run.
	Halt *Halt
}

// SkippedSnapshot is a stored snapshot that could not be loaded.
type SkippedSnapshot struct {
	Tick world.TickNum
	Err  error
}

// Halt describes a tick that aborted twice.
type Halt struct {
	Tick   world.TickNum
	Inputs []world.Input
}

// fence refuses a recovery from the snapshot of tick snapshot when a record after it, which the
// recovery would run, was written by another simulation version. It reads the log and changes
// nothing. A tick that halted the shard is not run, only reported, and is let through: the build
// that fixes what made it abort is the build an operator starts next.
func (p *replayer) fence(ctx context.Context, view *logView, snapshot uint64) error {
	if p.simVersion == [32]byte{} {
		return nil
	}

	torn := view.torn
	defer func() { view.torn = torn }()

	from, err := view.start(ctx, snapshot)
	if err != nil {
		return err
	}

	groups := view.groups(from)

	for {
		g, err := groups.read(ctx)
		if err != nil || g == nil {
			return err
		}

		if g.tick <= snapshot || g.superseded() || g.poison() || p.sameBuild(g.header) {
			continue
		}

		// A pin names the code. It cannot make a different schema or configuration safe
		// to run. Check before recovery writes a segment, even for an unfinished tick.
		if g.header.simVersion == p.simVersion {
			return fmt.Errorf("tick %d: %w: the simulation version matches but the schema or configuration "+
				"differs; recover with the original schema, module configuration and outbox limits", g.tick, ErrBuildMismatch)
		}

		return &SimVersionError{
			Tick: world.TickNum(g.tick), Snapshot: world.TickNum(snapshot),
			Logged: g.header.simVersion, Running: p.simVersion,
		}
	}
}

// Recover restores sim to the latest recorded state and makes the journal ready to
// be appended to. Once a recovery succeeds, Recover runs once (later calls return ErrRecovered).
// If Recover fails, any partially started writer is canceled and awaited for up to
// Options.IOTimeout, and per-run state is rolled back so the journal remains unrecovered. When
// that writer stops within the timeout, the journal may be retried, audited, or closed cleanly.
// If a blocked Storage call keeps the aborted writer running past Options.IOTimeout, Recover
// refuses subsequent attempts with ErrFailed until that writer finishes, and Close waits for it
// under ctx before closing Storage.
//
// It loads the newest snapshot that can be loaded and replays the log from there to its end,
// checking every tick against the outcome the log records: its commit record, with the digest and
// any legacy replies, or the digest the next record was written at. The shard's Log
// handles are muted meanwhile. A frame the crash cut short ends the log. A last record without its
// commit record is logged again and run as a live tick would be, because the crash may have come
// before the tick finished: an abort while replaying it is handled like an abort of a live tick.
//
// A storage that holds nothing is started: the shard's state as it is becomes the first snapshot.
// A storage whose snapshots all fail to load is not one that holds nothing: Recover returns
// ErrNoSnapshot, whatever the log holds, and writes nothing. A segment long enough to hold a
// header that does not start with one is refused too, with ErrCorrupt: only a segment shorter
// than a header is taken for one whose creation a crash cut short.
//
// A build that knows its simulation version (Options.SimVersion) replays only history it wrote:
// when a record after the snapshot was written by another version, Recover returns a
// *SimVersionError, which matches ErrSimVersion. A matching version with a different schema or
// config hash fails with ErrBuildMismatch. Both checks precede replay and writes. A snapshot
// of another version may be loaded: that is how an upgrade starts.
//
// Recovery.Checks says how each tick was checked. Without a version, records of another schema
// hash or config hash are replayed without the checks, with any legacy replies their
// commit records hold, and counted in Recovery.Unverified, unless Options.Strict refuses them. A
// rerun is counted as reconstructed, or as unverified when another build logged it. A snapshot
// written under an earlier world.lock is loaded through wire.DecodeStateFrom.
func (j *Journal) Recover(sim *world.World) (Recovery, error) {
	var rec Recovery

	j.mu.Lock()
	closed := j.closing
	stale := j.hasStaleWriter()
	j.mu.Unlock()

	if closed {
		return rec, ErrClosed
	}

	if stale {
		return rec, fmt.Errorf("%w: previous recovery writer is still running", ErrFailed)
	}

	if !j.shard.CompareAndSwap(nil, sim) {
		return rec, ErrRecovered
	}

	// Re-check under j.mu after binding j.shard so a concurrent Close or a rollbackRecover
	// finishing right before our CAS cannot be missed.
	j.mu.Lock()
	closed = j.closing
	stale = j.hasStaleWriter()
	j.mu.Unlock()

	if closed {
		j.shard.Store(nil)
		return rec, ErrClosed
	}

	if stale {
		j.shard.Store(nil)
		return rec, fmt.Errorf("%w: previous recovery writer is still running", ErrFailed)
	}

	types, err := newInputTable(sim.Schema(), j.catalog, j.unbounded)
	if err != nil {
		j.shard.Store(nil)
		return rec, err
	}

	writerTypes, err := newInputTable(sim.Schema(), j.catalog, j.unbounded)
	if err != nil {
		j.shard.Store(nil)
		return rec, err
	}

	header := segmentHeader{
		every:    j.opts.SnapshotEvery,
		tickRate: uint32(j.opts.World.TickRate), //nolint:gosec // validated by world.TickInterval <= MaxTickRate
		epoch:    j.catalog.Epoch(), genesis: j.genesis(),
		schema: j.catalog.SchemaHash(), config: ConfigHash(sim, j.opts.ModuleConfig),
		simVersion: j.opts.SimVersion,
	}
	run := newJournalRun(types, header)

	muted := sim.Replaying()

	sim.SetReplaying(true)
	defer sim.SetReplaying(muted)

	p := j.replayer(sim, types)
	p.eng.j = j

	w := &writer{j: j, run: run, types: writerTypes}

	err = j.recover(context.Background(), p, w, &rec)
	rec.Tick = sim.TickNum()
	rec.Checks, rec.Replayed, rec.SkippedSnapshots = p.checks, p.checks.Ticks(), p.skipped

	if err != nil {
		j.rollbackRecover()
	}

	return rec, err
}

// rollbackRecover cancels any writer started during a failed Recover, waits up to
// Options.IOTimeout for it to exit, and clears per-run state. If a blocked Storage call keeps the
// writer running past the timeout, its done channel is retained in j.staleDone so Recover refuses
// concurrent writers and Close waits for it before closing Storage.
func (j *Journal) rollbackRecover() {
	var (
		done   chan struct{}
		cancel context.CancelFunc
	)

	j.mu.Lock()
	if r := j.run; r != nil {
		r.aborted = true
		r.pending = nil
		r.cuts = nil
		r.checks = nil
		r.wake = false
		r.snap = snapshotJob{}

		cancel = r.writerCancel
		r.writerCancel = nil
		done = r.done

		j.work.Signal()
		j.change.Broadcast()
	}
	j.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	var staleDone <-chan struct{}

	if done != nil {
		timer := time.NewTimer(j.opts.IOTimeout)

		select {
		case <-done:
			timer.Stop()
		case <-timer.C:
			select {
			case <-done:
			default:
				staleDone = done
			}
		}
	}

	j.mu.Lock()
	j.run = nil

	if staleDone != nil {
		j.staleDone = staleDone
	}

	j.started.Store(false)
	j.change.Broadcast()
	j.mu.Unlock()

	j.shard.Store(nil)
}

func (j *Journal) recover(ctx context.Context, p *replayer, w *writer, rec *Recovery) error {
	shard := p.eng.shard

	view, err := j.view(ctx)
	if err != nil {
		return err
	}

	env, migrated, found, err := p.loadSnapshot(0, false)
	if err != nil {
		return err
	}

	if !found {
		return j.begin(ctx, p, w, view, rec)
	}

	rec.Snapshot, rec.SnapshotVersion, rec.Migrated = world.TickNum(env.tick), env.simVersion, migrated

	// Before anything is written or replayed: a refused recovery leaves the storage as it was.
	if err := p.fence(ctx, view, env.tick); err != nil {
		return err
	}

	if j.opts.OnRecoveredSnapshot != nil {
		j.opts.OnRecoveredSnapshot(world.TickNum(env.tick), env.extra)
	}

	j.dropCorruptSnapshots(p.skipped)

	tail, err := p.replayLog(ctx, view, env.tick, rec)
	rec.TornBytes = view.torn

	if err != nil {
		return err
	}

	// The last record of the log is one tick above the shard when it is still to be run again, or
	// was the tick that halted the shard. The segment this run writes to starts after it: until
	// this run has logged it again, the copy the log holds is the only one, and a reader has to
	// be sent to the segment it is in.
	base := max(uint64(shard.TickNum()), p.lastRecord)

	if err := j.start(ctx, w, view, env.tick, base); err != nil {
		return err
	}

	// A snapshot of the state the shard was loaded at is in storage already.
	w.run.snapTick, w.run.hasSnap = env.tick, true

	if tail != nil {
		if err := j.rerun(p, tail, rec); err != nil {
			return err
		}
	}

	syncCtx, cancel := j.ioContext()
	defer cancel()

	if err := j.Sync(syncCtx); err != nil {
		return err
	}

	w.run.durable = shard.TickNum()

	return nil
}

// begin starts a storage that holds nothing to recover: the shard's state becomes the first
// snapshot, and the shard's resources are invalidated, as after every snapshot. The snapshot is
// in storage before any record is.
//
// A storage with a snapshot in it held something, even when the log after the snapshot is gone:
// when none loaded, begin refuses before it writes anything. The shard may hold the state of the
// last one tried by then.
func (j *Journal) begin(ctx context.Context, p *replayer, w *writer, view *logView, rec *Recovery) error {
	if n := len(p.skipped); n > 0 {
		newest := p.skipped[0]

		return fmt.Errorf("%w: none of the %d stored snapshots loads; the newest, of tick %d: %w",
			ErrNoSnapshot, n, newest.Tick, newest.Err)
	}

	first, err := view.groups(0).read(ctx)
	if err != nil {
		return err
	}

	if first != nil {
		return fmt.Errorf("%w: the log has records and there is no snapshot", ErrNoSnapshot)
	}

	rec.Fresh = true
	shard := p.eng.shard
	tick := uint64(shard.TickNum())

	if err := j.start(ctx, w, view, tick, tick); err != nil {
		return err
	}

	if err := p.eng.snapshot(nil); err != nil {
		return err
	}

	shard.InvalidateResources()

	syncCtx, cancel := j.ioContext()
	defer cancel()

	if err := j.Sync(syncCtx); err != nil {
		return err
	}

	j.mu.Lock()
	err = w.run.snapErr
	j.mu.Unlock()

	return err
}

// start opens the segment this run writes to, above the ones the storage holds, and starts the
// writer. snapshot is the tick the shard was loaded at, and base the tick of the last record the
// log holds.
func (j *Journal) start(ctx context.Context, w *writer, view *logView, snapshot, base uint64) error {
	metas, stubs, err := view.metas(ctx)
	if err != nil {
		return err
	}

	ioCtx, cancel := j.ioContext()
	defer cancel()

	ticks, err := j.storage.Snapshots(ioCtx)
	if err != nil {
		return fmt.Errorf("journal: list snapshots: %w", err)
	}

	// Retention counts the snapshots up to the one the shard was loaded from. A newer one that
	// could not be loaded is not a snapshot to keep others for.
	for _, tick := range ticks {
		if tick <= snapshot {
			w.snaps = append(w.snaps, tick)
		}
	}

	w.segs = metas

	// A stub never held a record, and retention, which goes by what segments hold, would never
	// get to it.
	for _, id := range stubs {
		err := guard(func() error { return j.storage.RemoveSegment(ioCtx, id) })
		if err != nil {
			j.report(fmt.Errorf("journal: segment %d was not removed: %w", id, err))
		}
	}

	// The recovery read the last segment as the process that died left it, and that process may
	// have written bytes it never synced. What this run writes continues from them, so they are
	// made durable first: otherwise a crash of the machine could take them and keep what followed,
	// and leave a log with a hole. Every earlier segment was synced when the one after it was
	// started.
	if last, ok := lastKept(view.ids, stubs); ok {
		err := guard(func() error { return j.storage.SyncSegment(ioCtx, last) })
		if err != nil {
			return fmt.Errorf("journal: sync segment %d: %w", last, err)
		}
	}

	id := uint64(1)
	if n := len(view.ids); n > 0 {
		id = view.ids[n-1] + 1
	}

	if err := w.open(ctx, id, base); err != nil {
		return err
	}

	tick := j.shard.Load().TickNum()
	r := w.run
	r.committed, r.durable, r.lastRecord = tick, tick, base

	writerCtx, writerCancel := context.WithCancel(context.Background())

	j.mu.Lock()
	if j.closing {
		j.mu.Unlock()
		writerCancel()

		return ErrClosed
	}

	r.writerCancel = writerCancel
	j.run = r
	j.started.Store(true)
	j.mu.Unlock()

	go w.loop(writerCtx)

	return nil
}

// dropCorruptSnapshots removes the stored snapshots whose bytes are damaged. They can never be
// loaded, and left in place they would be tried again by every recovery.
func (j *Journal) dropCorruptSnapshots(skipped []SkippedSnapshot) {
	ctx, cancel := j.ioContext()
	defer cancel()

	for _, s := range skipped {
		if !errors.Is(s.Err, ErrCorrupt) {
			continue
		}

		if err := j.storage.RemoveSnapshot(ctx, uint64(s.Tick)); err != nil {
			j.report(fmt.Errorf("journal: snapshot %d was not removed: %w", s.Tick, err))
		}
	}
}

// replayLog replays the log from the state after tick to its end. It returns the last group
// without running it when that group's outcome is missing from the log: its record is there, and
// neither its commit record nor the markers of a halt.
func (p *replayer) replayLog(ctx context.Context, view *logView, tick uint64, rec *Recovery) (*group, error) {
	from, err := view.start(ctx, tick)
	if err != nil {
		return nil, err
	}

	groups := view.groups(from)

	for {
		g, err := groups.read(ctx)
		if err != nil || g == nil {
			return nil, err
		}

		p.lastRecord = max(p.lastRecord, g.tick)

		if g.tick <= tick || g.superseded() {
			continue
		}

		if g.last() && g.unfinished() {
			return g, nil
		}

		if err := p.recoverStep(g, rec); err != nil {
			return nil, err
		}
	}
}

// recoverStep replays one group of a recovery, and reports the halt the log ends with.
func (p *replayer) recoverStep(g *group, rec *Recovery) error {
	res, committed, err := p.step(g)
	if err != nil {
		return err
	}

	if committed {
		p.j.recovered(res)
	}

	if g.last() && g.poison() {
		if rec.Halt, err = p.halted(g); err != nil {
			return err
		}
	}

	return nil
}

// halted returns the halt a group records: the tick that aborted twice, and its inputs.
func (p *replayer) halted(g *group) (*Halt, error) {
	inputs, err := p.eng.types.decode(p.inputs[:0], g.inputs)
	if err != nil {
		return nil, fmt.Errorf("tick %d: %w", g.tick, err)
	}

	return &Halt{Tick: world.TickNum(g.tick), Inputs: p.eng.types.own(inputs)}, nil
}

// recovered tells the host of a tick a recovery ran again.
func (j *Journal) recovered(res world.TickResult) {
	if j.opts.OnRecoveredTick != nil {
		j.opts.OnRecoveredTick(res)
	}
}

// rerun logs the log's last record again, in this run's segment, and runs it the way a live tick
// runs. It is the record of a tick whose commit record the crash cut off: the tick may or may not
// have finished. An abort the log already recorded is kept: that attempt is not made again.
func (j *Journal) rerun(p *replayer, g *group, rec *Recovery) error {
	inputs, err := p.prepare(g)
	if err != nil {
		return err
	}

	shard := p.eng.shard
	tick := shard.TickNum() + 1
	rec.Rerun = true

	if err := j.Append(TickRecord{Tick: tick, PrevDigest: shard.Digest(), Inputs: inputs}); err != nil {
		return err
	}

	aborts := min(g.aborts, 1)
	if aborts == 1 {
		if err := j.mark(kindAbort, tick, shard.Digest()); err != nil {
			return err
		}
	}

	res, committed, err := p.eng.run(inputs, known{aborts: aborts, every: j.opts.SnapshotEvery})

	if halt, ok := errors.AsType[*HaltError](err); ok {
		// The halt is in the log now, and the shard is at the tick before it.
		rec.Halt = &Halt{Tick: tick, Inputs: p.eng.types.own(inputs)}

		return halt.Durable
	}

	if err == nil && committed {
		// Its outcome is this build's, whichever build logged it: reconstructed when that was this
		// build, unverified when it was another.
		p.count(g, false)

		j.recovered(res)
	}

	return err
}
