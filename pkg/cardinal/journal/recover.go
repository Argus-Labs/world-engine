package journal

import (
	"errors"
	"fmt"
	"slices"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
)

var (
	// ErrNoSnapshot reports a storage that holds snapshots none of which can be loaded, or a log
	// with records and no snapshot to replay them from. A journal writes a snapshot before its
	// first record, so this is damaged storage, and starting the shard afresh would drop its
	// history.
	ErrNoSnapshot = errors.New("journal: no usable snapshot")
	// ErrConfigMismatch reports a log or snapshot written under another tick rate or genesis
	// time than the shard's. It is another shard's storage, or the shard's options changed.
	ErrConfigMismatch = errors.New("journal: written under another tick rate or genesis time")
	// ErrBuildMismatch reports, under Options.Strict, a record written under another schema hash,
	// config hash or simulation version than the shard's: another build wrote it, and this one may
	// not reproduce it.
	ErrBuildMismatch = errors.New("journal: written by another build")
	// ErrDigest reports a snapshot that loaded into a state with another digest than the one it
	// was written at: the snapshot does not hold the state its shard had.
	ErrDigest = errors.New("journal: a snapshot does not load to the state it was written at")
	// ErrPruned reports a Replay of ticks the storage no longer holds the snapshot or the records
	// for: retention dropped them. See Options.KeepSnapshots.
	ErrPruned = errors.New("journal: the ticks asked for are no longer in storage")
	// ErrPastEnd reports a Replay asked to go beyond the last tick the log holds.
	ErrPastEnd = errors.New("journal: the log ends before the tick asked for")
	// ErrSimVersion reports a Recover, by a build that knows its simulation version
	// (Options.SimVersion), of a log whose unapplied history another version wrote: records after
	// the snapshot the recovery starts from, which this build would run in place of the build
	// that wrote them. The error is a *SimVersionError, whose message says what to do.
	ErrSimVersion = errors.New("journal: the log holds history another simulation version has to replay")
	// ErrLockRevision reports a stored snapshot written under a cardinal.lock revision that is
	// not in the history of this build's lock: the lock that wrote it was generated separately
	// from this build's (a sibling, which may give one type ID to another type of the same
	// shape), or descends from it. Nothing in the state tells such a snapshot apart, so it is
	// not loaded, and the recovery or replay stops.
	ErrLockRevision = errors.New("journal: a snapshot was written under a lock this build's lock does not descend from")
	// ErrOpenTail reports a Replay that reached the log's last record, found no outcome of its
	// tick after it (neither the tick's commit record nor the markers of a halt), and saw the tick
	// abort. A record is logged before its tick runs and the marker of an abort after, so this is
	// what a process leaves that stopped in between, and the log of a shard that is running such
	// a tick. It is not a divergence: the log says nothing the replay contradicts. Every tick
	// before that one was reproduced, the tick itself is counted in none of the Checks, and a
	// recovery of the storage runs the tick again and logs how it ends. The error wraps the
	// abort.
	ErrOpenTail = errors.New("journal: the log's last tick aborts, and the log ends before saying how the tick ended")
	// ErrLoggedReply is the Err of a reply that a recovery or a replay took from a commit record in
	// place of the one the tick computed: a tick another build logged answered a durable command
	// otherwise than the log says the command was answered (see Checks.Unverified). The reply's
	// code and message are the log's. The error the logging build had for it is not in the log.
	ErrLoggedReply = errors.New("journal: the reply the log holds for a durable command")
)

// SimVersionError is the error Recover returns when the history it would replay was written by
// another simulation version. It matches ErrSimVersion. Recover has replayed and written nothing.
//
// The way through is the one an upgrade takes: start the build that wrote the history on the same
// storage, let it recover and stop it cleanly. Its stop writes a snapshot, after which the log
// holds nothing to replay, and a build of any version may start from a snapshot.
type SimVersionError struct {
	// Tick is the first tick after the snapshot whose record another version wrote, and Snapshot
	// the tick of the snapshot the recovery would start from.
	Tick     cardinal.TickNum
	Snapshot cardinal.TickNum
	// Logged is the version that wrote the record, and Running this build's. A zero Logged is a
	// build that did not know its version.
	Logged  [32]byte
	Running [32]byte
}

// Error implements error.
func (e *SimVersionError) Error() string {
	return fmt.Sprintf(
		"journal: tick %d, after the snapshot of tick %d, was logged by simulation version %x and this "+
			"build is version %x: a build replays only the history it wrote. Start the build that wrote "+
			"the log on this storage, let it recover and stop it cleanly, which writes a snapshot that "+
			"leaves nothing to replay; then start this build",
		e.Tick, e.Snapshot, e.Logged[:8], e.Running[:8],
	)
}

// Is makes [errors.Is] match ErrSimVersion.
func (e *SimVersionError) Is(target error) bool {
	return target == ErrSimVersion
}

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
	Snapshot        cardinal.TickNum
	SnapshotVersion [32]byte
	// Migrated is set when that snapshot was written under an earlier cardinal.lock of the same
	// shard: fields added since are zero and tables added since are empty.
	Migrated bool
	// Tick is the tick the shard is at.
	Tick cardinal.TickNum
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

// Checks counts the ticks a recovery or a replay ran by how each was checked against the log.
// Every tick it ran is in exactly one of them; a tick that diverged is in none, since the run
// stops there.
type Checks struct {
	// Verified ticks were run by the build that wrote them, and reached the digest the log records
	// for the state after them, the tick's commit record's or the next record's, and gave the
	// replies to durable commands that the commit record holds.
	Verified int
	// Reconstructed ticks were run by the build that wrote them, and the log holds no outcome to
	// check them against: the log's last record when the process that wrote it stopped before
	// its commit record. A recovery runs such a tick again as a live tick (Recovery.Rerun).
	Reconstructed int
	// Unverified ticks were written by another build, one with another schema hash, config hash or
	// simulation version, and were run without checking their digests or their replies: another
	// build's outcomes are not this build's to compare. What such a tick answered a durable command
	// is what its commit record holds, which replaces the reply the run computed (ErrLoggedReply):
	// that is the reply the command's sender was given. Options.Strict refuses them instead.
	Unverified int
}

// Ticks returns how many ticks were run: the three counts together.
func (c Checks) Ticks() int {
	return c.Verified + c.Reconstructed + c.Unverified
}

// SkippedSnapshot is a stored snapshot that could not be loaded.
type SkippedSnapshot struct {
	Tick cardinal.TickNum
	Err  error
}

// Halt describes a tick that aborted twice.
type Halt struct {
	Tick   cardinal.TickNum
	Inputs []cardinal.Input
}

// hooks lets tests reach into a recovery: see export_test.go.
type hooks struct {
	// source wraps the decoded snapshot before the shard loads it.
	source func(cardinal.StateSource) cardinal.StateSource
	// skip turns off invalidations a replay owes history.
	skip skipInvalidation
	// trustSnapshot turns off the check of a loaded snapshot against its recorded digest.
	trustSnapshot bool
	// trustLog turns off the checks of replayed ticks against the log's digests.
	trustLog bool
}

// replayer runs logged ticks through the engine and checks them against the log.
type replayer struct {
	j     *Journal
	eng   engine
	hooks hooks
	// schema and config are the hashes of this build, and simVersion its simulation version or
	// zero: a record written under others cannot be checked.
	schema     [32]byte
	config     [32]byte
	simVersion [32]byte
	inputs     []cardinal.Input

	// checks counts the ticks run from countFrom on.
	checks    Checks
	countFrom cardinal.TickNum
	skipped   []SkippedSnapshot
	// lastRecord is the highest tick of the records a recovery read, committed or not.
	lastRecord uint64
}

func (j *Journal) replayer(shard *cardinal.Shard, types *inputTable) *replayer {
	return &replayer{
		j:     j,
		eng:   engine{shard: shard, types: types, skip: j.hooks.skip},
		hooks: j.hooks, schema: j.catalog.SchemaHash(), config: ConfigHash(shard, j.opts.ModuleConfig),
		simVersion: j.opts.SimVersion,
	}
}

func (j *Journal) genesis() int64 {
	if j.opts.Shard.Genesis.IsZero() {
		return 0
	}

	return j.opts.Shard.Genesis.UnixNano()
}

// sameBuild reports whether a segment was written by a build that computes what this one does:
// the same schema and config hashes, and the same simulation version when this build knows its
// own.
func (p *replayer) sameBuild(h *segmentHeader) bool {
	return h.schema == p.schema && h.config == p.config && (p.simVersion == [32]byte{} || h.simVersion == p.simVersion)
}

// fence refuses a recovery from the snapshot of tick snapshot when a record after it, which the
// recovery would run, was written by another simulation version. It reads the log and changes
// nothing. A tick that halted the shard is not run, only reported, and is let through: the build
// that fixes what made it abort is the build an operator starts next.
func (p *replayer) fence(view *logView, snapshot uint64) error {
	if p.simVersion == [32]byte{} {
		return nil
	}

	torn := view.torn
	defer func() { view.torn = torn }()

	from, err := view.start(snapshot)
	if err != nil {
		return err
	}

	groups := view.groups(from)

	for {
		g, err := groups.read()
		if err != nil || g == nil {
			return err
		}

		if g.tick <= snapshot || g.superseded() || g.poison() || g.header.simVersion == p.simVersion {
			continue
		}

		return &SimVersionError{
			Tick: cardinal.TickNum(g.tick), Snapshot: cardinal.TickNum(snapshot),
			Logged: g.header.simVersion, Running: p.simVersion,
		}
	}
}

// loadSnapshot loads the newest stored snapshot that can be loaded, looking only at ticks up to
// limit when limited is set. It reports false when there is none.
func (p *replayer) loadSnapshot(limit uint64, limited bool) (envelope, bool, bool, error) {
	ctx, cancel := p.j.ioContext()
	defer cancel()

	ticks, err := p.j.storage.Snapshots(ctx)
	if err != nil {
		return envelope{}, false, false, fmt.Errorf("journal: list snapshots: %w", err)
	}

	for _, tick := range slices.Backward(ticks) {
		if limited && tick > limit {
			continue
		}

		env, migrated, err := p.tryLoad(tick)
		if err == nil {
			return env, migrated, true, nil
		}

		if errors.Is(err, ErrConfigMismatch) || errors.Is(err, wire.ErrSchemaMismatch) ||
			errors.Is(err, ErrLockRevision) {
			return envelope{}, false, false, fmt.Errorf("journal: snapshot %d: %w", tick, err)
		}

		p.skipped = append(p.skipped, SkippedSnapshot{Tick: cardinal.TickNum(tick), Err: err})
	}

	return envelope{}, false, false, nil
}

// tryLoad loads one stored snapshot into the shard. A snapshot that loads to another digest than
// the one it was written at is left loaded: the next one tried replaces the whole state, and a
// recovery that finds none it can use refuses to start (see begin). Any other failure leaves the
// shard as some earlier load or the caller left it.
func (p *replayer) tryLoad(tick uint64) (envelope, bool, error) {
	ctx, cancel := p.j.ioContext()
	defer cancel()

	data, err := p.j.storage.ReadSnapshot(ctx, tick)
	if err != nil {
		return envelope{}, false, err
	}

	env, err := decodeEnvelope(data)
	if err != nil {
		return env, false, err
	}

	if env.tick != tick {
		return env, false, fmt.Errorf("%w: the snapshot stored for tick %d is of tick %d", ErrCorrupt, tick, env.tick)
	}

	if int(env.tickRate) != p.j.opts.Shard.TickRate || env.genesis != p.j.genesis() {
		return env, false, ErrConfigMismatch
	}

	if !slices.Contains(p.j.history, env.revision) {
		return env, false, fmt.Errorf(
			"%w: it was written under lock revision %x, which is not in the history of this build's "+
				"cardinal.lock (revision %x): the two locks were generated separately, or the snapshot's "+
				"descends from this build's. Start a build whose cardinal.lock was generated from the one "+
				"that wrote the snapshot",
			ErrLockRevision, env.revision[:6], p.j.revision[:6],
		)
	}

	var (
		state    *wire.Snapshot
		migrated bool
	)

	if env.schema == p.schema {
		state, err = wire.DecodeState(p.j.catalog, env.state)
	} else {
		migrated = true

		var lock *wire.Lock

		lock, err = wire.ParseLock(env.lock)
		if err == nil {
			state, err = wire.DecodeStateFrom(p.j.catalog, env.state, lock)
		}
	}

	if err != nil {
		return env, migrated, err
	}

	var source cardinal.StateSource = state
	if p.hooks.source != nil {
		source = p.hooks.source(source)
	}

	shard := p.eng.shard
	if err := shard.Load(source); err != nil {
		return env, migrated, err
	}

	// The digest of a migrated state is not the one its writer computed: the types differ.
	if !migrated && !p.hooks.trustSnapshot && shard.Digest() != env.digest {
		return env, migrated, fmt.Errorf(
			"%w: snapshot %d loads to digest %016x, and was written at %016x",
			ErrDigest, tick, shard.Digest(), env.digest,
		)
	}

	return env, migrated, nil
}

// check refuses a group this build must not replay.
func (p *replayer) check(g *group) error {
	if int(g.header.tickRate) != p.j.opts.Shard.TickRate || g.header.genesis != p.j.genesis() {
		return fmt.Errorf("tick %d: %w", g.tick, ErrConfigMismatch)
	}

	if p.j.opts.Strict && !p.sameBuild(g.header) {
		return fmt.Errorf("tick %d: %w", g.tick, ErrBuildMismatch)
	}

	return nil
}

// prepare checks that a group is the next tick of the shard and that the shard is in the state
// the record was written at, and decodes the record's inputs.
func (p *replayer) prepare(g *group) ([]cardinal.Input, error) {
	if err := p.check(g); err != nil {
		return nil, err
	}

	shard := p.eng.shard

	if want := uint64(shard.TickNum()) + 1; g.tick != want {
		return nil, fmt.Errorf("%w: the log goes from tick %d to tick %d", ErrCorrupt, want-1, g.tick)
	}

	if p.verifies(g.header) && g.prevDigest != shard.Digest() {
		return nil, &DivergenceError{
			Tick: shard.TickNum(), Want: g.prevDigest, Got: shard.Digest(),
			Reason: "the state after the tick is not the state the next record was written at",
		}
	}

	inputs, err := p.eng.types.decode(p.inputs[:0], g.inputs)
	p.inputs = inputs

	if err != nil {
		return nil, fmt.Errorf("tick %d: %w", g.tick, err)
	}

	return inputs, nil
}

func (p *replayer) verifies(h *segmentHeader) bool {
	return !p.hooks.trustLog && p.sameBuild(h)
}

// step replays one group whose outcome the log holds. It reports whether the tick committed. An
// error that comes with a committed tick is a divergence found after the tick ran.
func (p *replayer) step(g *group) (cardinal.TickResult, bool, error) {
	inputs, err := p.prepare(g)
	if err != nil {
		return cardinal.TickResult{}, false, err
	}

	res, committed, err := p.eng.run(inputs, known{
		aborts: g.aborts, reset: g.reset, marks: g.marks, closed: true, every: g.header.every,
		// Nothing follows the record that says how the tick ended: neither its commit record nor
		// the markers of a halt.
		open: g.last() && g.unfinished(),
	})
	if err != nil || !committed {
		return res, committed, err
	}

	checked := g.hasPost && p.verifies(g.header) && p.verifies(g.postHeader)

	if checked && res.Digest != g.post {
		return res, true, &DivergenceError{
			Tick: res.Tick, Want: g.post, Got: res.Digest, Reason: "the state after the tick differs",
		}
	}

	if err := p.answers(g, &res); err != nil {
		return res, true, err
	}

	if res.Tick >= p.countFrom {
		p.count(g, checked)
	}

	return res, true, nil
}

// answers holds a replayed tick to the replies its commit record holds, which are what the senders
// of its durable commands were told. Run by the build that logged them, a tick that answers one
// otherwise has diverged, as it has when it reaches another digest. Run by another build, whose
// answers are not the log's to check, the tick gives the logged reply in place of its own: a
// recovery remembers that one, and a client that sends the command again is told what it was told.
func (p *replayer) answers(g *group, res *cardinal.TickResult) error {
	if len(g.replies) == 0 {
		return nil
	}

	checked := p.verifies(g.header) && p.verifies(g.postHeader)

	for i := range g.replies {
		logged := &g.replies[i]

		if logged.input >= len(res.Replies) {
			return fmt.Errorf("%w: the commit record of tick %d answers input %d of a tick of %d inputs",
				ErrCorrupt, res.Tick, logged.input, len(res.Replies))
		}

		r := &res.Replies[logged.input]
		if string(r.Code) == string(logged.code) && r.Message == string(logged.message) {
			continue
		}

		if checked {
			return &DivergenceError{
				Tick: res.Tick,
				Reason: fmt.Sprintf("the durable command of input %d, number %d of %s, is answered %s %q, "+
					"and the log has %s %q", logged.input, r.Seq, r.Sender, r.Code, r.Message, logged.code, logged.message),
			}
		}

		r.Code, r.Message, r.Err = cardinal.ReplyCode(logged.code), string(logged.message), nil
		if r.Code != cardinal.CodeOK {
			r.Err = ErrLoggedReply
		}
	}

	return nil
}

// count counts a tick that ran from a group: checked says whether its outcome was compared with
// the log's.
func (p *replayer) count(g *group, checked bool) {
	switch {
	case !p.sameBuild(g.header):
		p.checks.Unverified++
	case checked:
		p.checks.Verified++
	default:
		p.checks.Reconstructed++
	}
}

// Recover brings a shard to the newest state the storage holds, and makes the journal ready to
// be appended to. It runs once, before anything else is done with the journal.
//
// It loads the newest snapshot that can be loaded and replays the log from there to its end,
// checking every tick against the outcome the log records: its commit record, with the digest and
// the replies to durable commands, or the digest the next record was written at. The shard's Log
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
// *SimVersionError, which matches ErrSimVersion, before it replays or writes anything. A snapshot
// of another version may be loaded: that is how an upgrade starts.
//
// Recovery.Checks says how each tick was checked. Records another build wrote (a different schema
// hash or config hash) are replayed without the checks, with the replies to durable commands their
// commit records hold, and counted in Recovery.Unverified, unless Options.Strict refuses them. A
// rerun is counted as reconstructed, or as unverified when another build logged it. A snapshot
// written under an earlier cardinal.lock is loaded through wire.DecodeStateFrom.
func (j *Journal) Recover(shard *cardinal.Shard) (Recovery, error) {
	var rec Recovery

	if j.shard != nil {
		return rec, ErrRecovered
	}

	types, err := newInputTable(shard.Schema(), j.catalog, j.unbounded)
	if err != nil {
		return rec, err
	}

	writerTypes, err := newInputTable(shard.Schema(), j.catalog, j.unbounded)
	if err != nil {
		return rec, err
	}

	j.shard, j.types = shard, types
	j.header = segmentHeader{
		every:    j.opts.SnapshotEvery,
		tickRate: uint32(j.opts.Shard.TickRate), //nolint:gosec // a tick rate
		epoch:    j.catalog.Epoch(), genesis: j.genesis(),
		schema: j.catalog.SchemaHash(), config: ConfigHash(shard, j.opts.ModuleConfig),
		simVersion: j.opts.SimVersion,
	}

	muted := shard.Replaying()

	shard.SetReplaying(true)
	defer shard.SetReplaying(muted)

	p := j.replayer(shard, types)
	p.eng.j = j

	w := &writer{j: j, types: writerTypes}

	err = j.recover(p, w, &rec)
	rec.Tick = shard.TickNum()
	rec.Checks, rec.Replayed, rec.SkippedSnapshots = p.checks, p.checks.Ticks(), p.skipped

	return rec, err
}

func (j *Journal) recover(p *replayer, w *writer, rec *Recovery) error {
	shard := p.eng.shard

	view, err := j.view()
	if err != nil {
		return err
	}

	env, migrated, found, err := p.loadSnapshot(0, false)
	if err != nil {
		return err
	}

	if !found {
		return j.begin(p, w, view, rec)
	}

	rec.Snapshot, rec.SnapshotVersion, rec.Migrated = cardinal.TickNum(env.tick), env.simVersion, migrated

	// Before anything is written or replayed: a refused recovery leaves the storage as it was.
	if err := p.fence(view, env.tick); err != nil {
		return err
	}

	if j.opts.OnRecoveredSnapshot != nil {
		j.opts.OnRecoveredSnapshot(cardinal.TickNum(env.tick), env.extra)
	}

	j.dropCorruptSnapshots(p.skipped)

	tail, err := p.replayLog(view, env.tick, rec)
	rec.TornBytes = view.torn

	if err != nil {
		return err
	}

	// The last record of the log is one tick above the shard when it is still to be run again, or
	// was the tick that halted the shard. The segment this run writes to starts after it: until
	// this run has logged it again, the copy the log holds is the only one, and a reader has to
	// be sent to the segment it is in.
	base := max(uint64(shard.TickNum()), p.lastRecord)

	if err := j.start(w, view, env.tick, base); err != nil {
		return err
	}

	// A snapshot of the state the shard was loaded at is in storage already.
	j.snapTick, j.hasSnap = env.tick, true

	if tail != nil {
		if err := j.rerun(p, tail, rec); err != nil {
			return err
		}
	}

	ctx, cancel := j.ioContext()
	defer cancel()

	if err := j.Sync(ctx); err != nil {
		return err
	}

	j.durable = shard.TickNum()

	return nil
}

// begin starts a storage that holds nothing to recover: the shard's state becomes the first
// snapshot, and the shard's resources are invalidated, as after every snapshot. The snapshot is
// in storage before any record is.
//
// A storage with a snapshot in it held something, even when the log after the snapshot is gone:
// when none loaded, begin refuses before it writes anything. The shard may hold the state of the
// last one tried by then.
func (j *Journal) begin(p *replayer, w *writer, view *logView, rec *Recovery) error {
	if n := len(p.skipped); n > 0 {
		newest := p.skipped[0]

		return fmt.Errorf("%w: none of the %d stored snapshots loads; the newest, of tick %d: %w",
			ErrNoSnapshot, n, newest.Tick, newest.Err)
	}

	first, err := view.groups(0).read()
	if err != nil {
		return err
	}

	if first != nil {
		return fmt.Errorf("%w: the log has records and there is no snapshot", ErrNoSnapshot)
	}

	rec.Fresh = true
	shard := p.eng.shard
	tick := uint64(shard.TickNum())

	if err := j.start(w, view, tick, tick); err != nil {
		return err
	}

	if err := p.eng.snapshot(nil); err != nil {
		return err
	}

	shard.InvalidateResources()

	ctx, cancel := j.ioContext()
	defer cancel()

	if err := j.Sync(ctx); err != nil {
		return err
	}

	j.mu.Lock()
	err = j.snapErr
	j.mu.Unlock()

	return err
}

// start opens the segment this run writes to, above the ones the storage holds, and starts the
// writer. snapshot is the tick the shard was loaded at, and base the tick of the last record the
// log holds.
func (j *Journal) start(w *writer, view *logView, snapshot, base uint64) error {
	metas, stubs, err := view.metas()
	if err != nil {
		return err
	}

	ctx, cancel := j.ioContext()
	defer cancel()

	ticks, err := j.storage.Snapshots(ctx)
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
		err := guard(func() error { return j.storage.RemoveSegment(ctx, id) })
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
		err := guard(func() error { return j.storage.SyncSegment(ctx, last) })
		if err != nil {
			return fmt.Errorf("journal: sync segment %d: %w", last, err)
		}
	}

	id := uint64(1)
	if n := len(view.ids); n > 0 {
		id = view.ids[n-1] + 1
	}

	if err := w.open(id, base); err != nil {
		return err
	}

	tick := j.shard.TickNum()
	j.committed, j.durable, j.lastRecord = tick, tick, base
	j.started.Store(true)

	go w.loop()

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
func (p *replayer) replayLog(view *logView, tick uint64, rec *Recovery) (*group, error) {
	from, err := view.start(tick)
	if err != nil {
		return nil, err
	}

	groups := view.groups(from)

	for {
		g, err := groups.read()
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

	return &Halt{Tick: cardinal.TickNum(g.tick), Inputs: p.eng.types.own(inputs)}, nil
}

// recovered tells the host of a tick a recovery ran again.
func (j *Journal) recovered(res cardinal.TickResult) {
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

// Replay reproduces the ticks from through to on a shard of the caller's, which it loads from the
// newest snapshot before from, and calls onTick with the result of each. The shard is one built
// from the same modules as the shard the log is of, and not that shard: Replay replaces its state.
// Its Log handles are muted meanwhile.
//
// Every replayed tick is checked against the digest the log records, and against the replies to
// durable commands its commit record holds. When one differs Replay stops and returns a
// *DivergenceError naming it: the first tick whose outcome is not the logged one. onTick has then
// been called for that tick and for none after it. A result is valid until onTick returns.
//
// A nil error does not say that every tick was checked: Audit does. Replay is Audit without the
// report.
//
// Replay only reads the storage, and so needs the journal open: Close closes the storage, and a
// [FileStorage] that is closed reads nothing. It returns ErrPruned when the storage no longer
// holds what the range needs, and ErrPastEnd when the log ends before to. [Journal.Range] returns
// the lowest from and the highest to for which it returns neither.
//
// The log's last record can be of a tick whose outcome was never logged: the process stopped in
// it, or is running it. Replay runs that tick like any other, and when the tick aborts it returns
// ErrOpenTail and not a divergence. onTick has then been called for every tick before it.
func (j *Journal) Replay(
	shard *cardinal.Shard, from, to cardinal.TickNum, onTick func(cardinal.TickResult),
) error {
	_, err := j.Audit(shard, from, to, onTick)

	return err
}

// Audit is what a Replay found: how each tick it ran was checked, and whether it ran the log's
// open tail.
type Audit struct {
	// Checks counts the ticks from from on by how each was checked. A replay that verified every
	// tick has Reconstructed and Unverified zero.
	Checks

	// OpenTail is the log's last tick when the replay ran it and the log does not say how it
	// ended: its record is the last thing in the log, with no commit record after it, because the
	// process that wrote it stopped before it got there, or is still running it. The replay could
	// not check it. When the tick committed it is counted as reconstructed; when it aborted,
	// Audit returns ErrOpenTail and the tick is counted in none of the Checks. Zero otherwise.
	OpenTail cardinal.TickNum
}

// Audit replays as Replay does, and reports how each tick was checked against the log: verified
// against the outcome the log records; reconstructed, when the log ends before the outcome of its
// last tick; or unverified, when another build wrote the tick's record (see Checks). The report
// counts the ticks from from on, the one that diverged and an open tail that aborted excluded, and
// is valid with any error.
func (j *Journal) Audit(
	shard *cardinal.Shard, from, to cardinal.TickNum, onTick func(cardinal.TickResult),
) (Audit, error) {
	from = max(from, 1)
	if to < from {
		return Audit{}, fmt.Errorf("%w: replay from tick %d to tick %d", ErrOptions, from, to)
	}

	if shard == j.shard {
		return Audit{}, fmt.Errorf("%w: Replay needs a shard of its own, not the one the journal drives", ErrOptions)
	}

	types, err := newInputTable(shard.Schema(), j.catalog, j.unbounded)
	if err != nil {
		return Audit{}, err
	}

	muted := shard.Replaying()

	shard.SetReplaying(true)
	defer shard.SetReplaying(muted)

	p := j.replayer(shard, types)
	p.countFrom = from

	view, err := j.view()
	if err != nil {
		return Audit{}, err
	}

	env, _, found, err := p.loadSnapshot(uint64(from)-1, true)
	if err != nil {
		return Audit{}, err
	}

	if !found {
		return Audit{}, fmt.Errorf("%w: no snapshot at or before tick %d", ErrPruned, from-1)
	}

	var audit Audit

	err = p.replayRange(view, env.tick, from, to, &audit, onTick)
	audit.Checks = p.checks

	return audit, err
}

// ran hands a tick a replay ran to onTick, and notes it when it was the log's open tail.
func (a *Audit) ran(g *group, res cardinal.TickResult, onTick func(cardinal.TickResult)) {
	if g.last() && g.unfinished() {
		a.OpenTail = res.Tick
	}

	if onTick != nil {
		onTick(res)
	}
}

func (p *replayer) replayRange(
	view *logView, snapshot uint64, from, to cardinal.TickNum, audit *Audit, onTick func(cardinal.TickResult),
) error {
	start, err := view.start(snapshot)
	if err != nil {
		return err
	}

	groups := view.groups(start)
	first := true

	for {
		g, err := groups.read()
		if err != nil {
			return err
		}

		if g == nil {
			return fmt.Errorf("%w: it ends at tick %d", ErrPastEnd, p.eng.shard.TickNum())
		}

		if g.tick <= snapshot || g.superseded() {
			continue
		}

		if first && g.tick > snapshot+1 {
			return fmt.Errorf("%w: the log starts at tick %d, after snapshot %d", ErrPruned, g.tick, snapshot)
		}

		first = false

		res, committed, err := p.step(g)

		switch {
		case committed && res.Tick >= from:
			audit.ran(g, res, onTick)
		case errors.Is(err, ErrOpenTail):
			// The log's open tail, which aborted: it is counted in none of the checks.
			audit.OpenTail = cardinal.TickNum(g.tick)
		}

		if err != nil {
			return err
		}

		if committed && res.Tick == to {
			return nil
		}
	}
}
