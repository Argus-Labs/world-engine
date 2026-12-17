package journal

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// Checks counts the ticks a recovery or a replay ran by how each was checked against the log.
// Every tick it ran is in exactly one of them; a tick that diverged is in none, since the run
// stops there.
type Checks struct {
	// Verified ticks were run by the build that wrote them, and reached the digest the log records
	// for the state after them. Any replies saved in a legacy commit record matched too.
	Verified int
	// Reconstructed ticks were run by the build that wrote them, and the log holds no outcome to
	// check them against: the log's last record when the process that wrote it stopped before
	// its commit record. A recovery runs such a tick again as a live tick (Recovery.Rerun).
	Reconstructed int
	// Unverified ticks were written by another build, one with another schema hash, config hash or
	// simulation version, and were run without checking their digests or their replies: another
	// build's outcomes are not this build's to compare. Legacy replies replace the computed
	// replies (ErrLoggedReply). Options.Strict refuses these ticks instead.
	Unverified int
}

// Ticks returns how many ticks were run: the three counts together.
func (c Checks) Ticks() int {
	return c.Verified + c.Reconstructed + c.Unverified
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
	OpenTail world.TickNum
}

// hooks lets tests reach into a recovery or append path: see export_test.go.
type hooks struct {
	// source wraps the decoded snapshot before the shard loads it.
	source func(world.StateSource) world.StateSource
	// skip turns off invalidations a replay owes history.
	skip skipInvalidation
	// trustSnapshot turns off the check of a loaded snapshot against its recorded digest.
	trustSnapshot bool
	// trustLog turns off the checks of replayed ticks against the log's digests.
	trustLog bool
	// maxFrame overrides maxFrameLen when positive, for testing oversized record rejection.
	maxFrame int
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
	inputs     []world.Input

	// checks counts the ticks run from countFrom on.
	checks    Checks
	countFrom world.TickNum
	skipped   []SkippedSnapshot
	// lastRecord is the highest tick of the records a recovery read, committed or not.
	lastRecord uint64
}

func (j *Journal) replayer(sim *world.World, types *inputTable) *replayer {
	return &replayer{
		j:     j,
		eng:   engine{shard: sim, types: types, skip: j.hooks.skip},
		hooks: j.hooks, schema: j.catalog.SchemaHash(), config: ConfigHash(sim, j.opts.ModuleConfig),
		simVersion: j.opts.SimVersion,
	}
}

func (j *Journal) genesis() int64 {
	if j.opts.World.Genesis.IsZero() {
		return 0
	}

	return j.opts.World.Genesis.UnixNano()
}

// sameBuild reports whether a segment was written by a build that computes what this one does:
// the same schema and config hashes, and the same simulation version when this build knows its
// own.
func (p *replayer) sameBuild(h *segmentHeader) bool {
	return h.schema == p.schema && h.config == p.config && (p.simVersion == [32]byte{} || h.simVersion == p.simVersion)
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

		p.skipped = append(p.skipped, SkippedSnapshot{Tick: world.TickNum(tick), Err: err})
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

	if int(env.tickRate) != p.j.opts.World.TickRate || env.genesis != p.j.genesis() {
		return env, false, ErrConfigMismatch
	}

	if !slices.Contains(p.j.history, env.revision) {
		return env, false, fmt.Errorf(
			"%w: it was written under lock revision %x, which is not in the history of this build's "+
				"world.lock (revision %x): the two locks were generated separately, or the snapshot's "+
				"descends from this build's. Start a build whose world.lock was generated from the one "+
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

	var source world.StateSource = state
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
	if int(g.header.tickRate) != p.j.opts.World.TickRate || g.header.genesis != p.j.genesis() {
		return fmt.Errorf("tick %d: %w", g.tick, ErrConfigMismatch)
	}

	if p.j.opts.Strict && !p.sameBuild(g.header) {
		return fmt.Errorf("tick %d: %w", g.tick, ErrBuildMismatch)
	}

	return nil
}

// prepare checks that a group is the next tick of the shard and that the shard is in the state
// the record was written at, and decodes the record's inputs.
func (p *replayer) prepare(g *group) ([]world.Input, error) {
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
func (p *replayer) step(g *group) (world.TickResult, bool, error) {
	inputs, err := p.prepare(g)
	if err != nil {
		return world.TickResult{}, false, err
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

// answers checks saved replies from older version 3 logs. On a different build, restore
// the recorded answer so a repeated command gets the same reply after recovery.
func (p *replayer) answers(g *group, res *world.TickResult) error {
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
				Reason: fmt.Sprintf("the command of input %d, number %d of %s, is answered %s %q, "+
					"and the log has %s %q", logged.input, r.Seq, r.Sender, r.Code, r.Message, logged.code, logged.message),
			}
		}

		r.Code, r.Message, r.Err = world.ReplyCode(logged.code), string(logged.message), nil
		if r.Code != world.CodeOK {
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

// Replay runs ticks from through to in sim, starting from the latest snapshot before from.
// It calls onTick with each result. Use a separate world built from the same modules as the
// original because Replay replaces its state.
// Its Log handles are muted meanwhile.
//
// Replay checks the recorded digest and any legacy replies. On a mismatch it returns a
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
	sim *world.World, from, to world.TickNum, onTick func(world.TickResult),
) error {
	_, err := j.Audit(sim, from, to, onTick)

	return err
}

// Audit replays as Replay does, and reports how each tick was checked against the log: verified
// against the outcome the log records; reconstructed, when the log ends before the outcome of its
// last tick; or unverified, when another build wrote the tick's record (see Checks). The report
// counts the ticks from from on, the one that diverged and an open tail that aborted excluded, and
// is valid with any error.
func (j *Journal) Audit(
	sim *world.World, from, to world.TickNum, onTick func(world.TickResult),
) (Audit, error) {
	from = max(from, 1)
	if to < from {
		return Audit{}, fmt.Errorf("%w: replay from tick %d to tick %d", ErrOptions, from, to)
	}

	if sim == j.shard.Load() {
		return Audit{}, fmt.Errorf("%w: Replay needs a shard of its own, not the one the journal drives", ErrOptions)
	}

	types, err := newInputTable(sim.Schema(), j.catalog, j.unbounded)
	if err != nil {
		return Audit{}, err
	}

	muted := sim.Replaying()

	sim.SetReplaying(true)
	defer sim.SetReplaying(muted)

	p := j.replayer(sim, types)
	p.countFrom = from

	ctx := context.Background()

	view, err := j.view(ctx)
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

	err = p.replayRange(ctx, view, env.tick, from, to, &audit, onTick)
	audit.Checks = p.checks

	return audit, err
}

// ran hands a tick a replay ran to onTick, and notes it when it was the log's open tail.
func (a *Audit) ran(g *group, res world.TickResult, onTick func(world.TickResult)) {
	if g.last() && g.unfinished() {
		a.OpenTail = res.Tick
	}

	if onTick != nil {
		onTick(res)
	}
}

func (p *replayer) replayRange(
	ctx context.Context, view *logView, snapshot uint64, from, to world.TickNum, audit *Audit,
	onTick func(world.TickResult),
) error {
	start, err := view.start(ctx, snapshot)
	if err != nil {
		return err
	}

	groups := view.groups(start)
	first := true

	for {
		g, err := groups.read(ctx)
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
			audit.OpenTail = world.TickNum(g.tick)
		}

		if err != nil {
			return err
		}

		if committed && res.Tick == to {
			return nil
		}
	}
}
