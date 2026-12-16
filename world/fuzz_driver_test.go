package world_test

import (
	"math/bits"
	"slices"

	"github.com/argus-labs/world-engine/world"
)

// fzReader hands out the fuzz input a byte at a time, and zeros once it runs out.
type fzReader struct {
	data []byte
	pos  int
}

func (r *fzReader) byte() byte {
	if r.pos >= len(r.data) {
		return 0
	}

	b := r.data[r.pos]
	r.pos++

	return b
}

func (r *fzReader) more() bool { return r.pos < len(r.data) }

// fzDriver builds ticks, running the model forward as it goes so that every operation it emits is
// concrete and every expectation is what the model holds at that point. It builds them from fuzz
// bytes (tick) or from a hand-written description (build).
type fzDriver struct {
	r *fzReader
	m *fzModel
	// start is the model as it was when the tick being built began.
	start *fzModel
	known []world.Entity // every entity ever spawned, alive or not, and the zero Entity
	// recent holds the last few entities an operation named, so that a run of operations often
	// lands on the same entity however many there are.
	recent [4]world.Entity
	turn   int
	ptrs   [fzPtrSlots]mPtr
	state  bool // the running system holds a pointer to the fzState singleton
	second bool // the script being built is for the second system, the one that drains
	abort  bool // the tick being built will panic
	// updates makes decode draw Write.Update operations too: see updateMode.
	updates bool
	// why is the panic the aborting tick will report.
	why string
	// swallowed is set while the system being built runs on after recovering a command's panic:
	// the rest of its commands never run, and what it does next happens in a tick that will abort.
	swallowed bool
	// outbox makes tick decode posts and acknowledgements too. It is off for an input recorded
	// before outboxes existed, which then decodes to the ticks it always did: see outboxMode.
	outbox bool
	// lastAck is the ID the last acknowledgement named, for an acknowledgement that repeats it.
	lastAck world.OutboxID
}

// outboxMode reports whether a fuzz input, by its first byte, uses the outbox operations. No
// input in testdata/fuzz that predates the outbox has both of these bits clear, so every one of
// them still means what it meant when it was recorded.
func outboxMode(first byte) bool { return first&0x30 == 0 }

// doom records that the tick being built will abort with this panic. The first panic of a tick is
// the one it reports, with one exception: a system that swallowed a panic runs on, and if it then
// panics for real, that is what the tick reports.
func (d *fzDriver) doom(why string) {
	if !d.abort || d.swallowed {
		d.abort, d.why, d.swallowed = true, why, false
	}
}

// entity picks an entity: half the time one of the recent ones, otherwise any that ever existed.
func (d *fzDriver) entity() world.Entity {
	b := d.r.byte()
	if b >= 128 {
		return d.recent[int(b)%len(d.recent)]
	}

	return d.note(d.known[int(b)%len(d.known)])
}

func (d *fzDriver) note(e world.Entity) world.Entity {
	d.recent[d.turn%len(d.recent)] = e
	d.turn++

	return e
}

// born records an entity a spawn created, so that later operations can name it.
func (d *fzDriver) born(e world.Entity) world.Entity {
	d.known = append(d.known, e)
	return d.note(e)
}

func (d *fzDriver) value() int64 {
	return int64(int8(d.r.byte()))
}

// fzKinds weights the operations: writes come up more often than destroys, so tables grow.
var fzKinds = [...]uint8{
	opSpawn, opSpawn, opSpawn, opDestroy,
	opSetA, opSetA, opSetA, opSetB, opSetB, opMutB, opMutB,
	opTakeA, opTakeA, opTakeA, opWriteA, opWriteA, opWriteA, opWriteA,
	opDeleteA, opDeleteA, opDeleteB,
	opSignal, opEmit, opStateSet, opStateTake, opStateWrite, opStateWrite,
	opUrgentA, opUrgentA, opPanic,
	opSetA, opMutB,
	opSpawnChild, opSpawnChild, opSpawnChild, opSpawnChild, opDestroy,
	opPush, opPush, opPush, opDrain, opDrain, opDrain,
	opKeepSet, opReset,
	opFloatB, opFloatB, opFloatB,
}

// fzUpdateKinds is fzKinds with Write.Update operations added, for an input in update mode.
var fzUpdateKinds = append(fzKinds[:len(fzKinds):len(fzKinds)],
	opUpdateA, opUpdateA, opUpdateA, opUpdateB, opUpdateB, opUpdateB, opUpdateNested, opUpdateNested)

// updateMode reports whether a fuzz input, by its first byte, draws Write.Update operations too:
// when bit 7 is set and bit 6 clear. No input in testdata/fuzz that predates Update has that
// pattern, so every one of them decodes as it did before.
func updateMode(first byte) bool {
	return first>>6 == 0b10
}

// fzOutboxKinds is fzKinds with posts added, for an input in outbox mode.
var fzOutboxKinds = append(fzKinds[:len(fzKinds):len(fzKinds)], opPost, opPost, opPost, opPost, opPost, opPost)

// fzOutboxUpdateKinds is fzKinds with both posts and Write.Update operations added, for an input
// in outbox mode and update mode at once.
var fzOutboxUpdateKinds = slices.Concat(fzOutboxKinds, fzUpdateKinds[len(fzKinds):])

// decode reads one operation and its arguments from the fuzz bytes.
func (d *fzDriver) decode() fzOp {
	kinds := fzKinds[:]

	switch {
	case d.outbox && d.updates:
		kinds = fzOutboxUpdateKinds
	case d.outbox:
		kinds = fzOutboxKinds
	case d.updates:
		kinds = fzUpdateKinds
	}

	op := fzOp{Kind: kinds[int(d.r.byte())%len(kinds)]}

	switch op.Kind {
	case opPost:
		op.P, op.V = fzPostTarget(d.r.byte(), d.r.byte()>>4), d.value()
	case opPanic, opStateTake:
	case opSpawn:
		op.P = d.r.byte() % uint8(len(fzOwners))
	case opTakeA:
		op.P, op.E = d.r.byte()%fzPtrSlots, d.entity()
	case opWriteA:
		op.P, op.V = d.r.byte()%fzPtrSlots, d.value()
	case opDestroy, opDeleteA, opDeleteB, opUrgentA, opSpawnChild:
		op.E = d.entity()
	case opSetA, opSetB, opMutB, opEmit, opFloatB, opUpdateA, opUpdateB, opUpdateNested:
		op.E, op.V = d.entity(), d.value()
	case opPush:
		op.P, op.V = d.r.byte()%fzQueues, d.value()
	case opDrain:
		op.P, op.V = d.r.byte()%fzQueues, int64(d.r.byte()%6)
		if op.V == 5 {
			op.V = 1 << 20 // everything
		}
	case opReset:
		// A reset wipes what the other operations build up, so most of them turn into something else.
		if d.r.byte() >= 40 {
			op.Kind, op.V = opKeepSet, d.value()
		}
	default:
		op.V = d.value()
	}

	return op
}

// script decodes up to four operations and applies them to the model. Each is decoded after the
// one before it was applied, so it can name an entity that one spawned.
func (d *fzDriver) script() world.List[fzOp] {
	var out []fzOp

	for range int(d.r.byte()) % 5 {
		var done bool
		if out, done = d.step(out, d.decode()); done {
			break
		}
	}

	return world.ListOf(out...)
}

// scripted applies hand-written ops to the model, in order, and returns them as a system will run
// them.
func (d *fzDriver) scripted(ops ...fzOp) world.List[fzOp] {
	var out []fzOp

	for _, op := range ops {
		var done bool
		if out, done = d.step(out, op); done {
			break
		}
	}

	return world.ListOf(out...)
}

// step applies one operation to the model and appends it to a script, followed by the
// expectations that hold once it has run. An operation the system must not run is left out: a
// write through a pointer the model says is no longer good, a drain in the system that does not
// drain. It reports true after a panic, which nothing follows.
func (d *fzDriver) step(script []fzOp, op fzOp) ([]fzOp, bool) {
	// The parent is looked up first: once the operation has destroyed the entity it is too late.
	parent := d.m.lastParent(op.E)

	if !d.apply(&op) {
		return script, false
	}

	script = append(script, op)
	if op.Kind == opPanic {
		d.doom(fzOpPanic)
		return script, true
	}

	subject := op.E
	if child := world.Entity(op.W); op.Kind == opSpawnChild && child != 0 {
		subject, parent = child, op.E
	}

	script = append(script, d.expectations(subject)...)
	if parent != 0 {
		script = append(script, d.family(parent)...)
	}

	return script, false
}

func modelNumberA(r mRow) int64 { return r.v }
func modelNumberB(b mB) int64   { return int64(len(b.items)) }

// expectations lists what a system must read about e, and about the tables as a whole, right now.
func (d *fzDriver) expectations(e world.Entity) []fzOp {
	m := d.m
	a, hasA := m.a.rows[e]
	b, hasB := m.b.rows[e]
	owner := m.ownerNumber(e)

	out := []fzOp{
		{Kind: opExpectA, E: e, V: a.v, P: flag(hasA)},
		{Kind: opExpectB, E: e, V: int64(len(b.items)), P: flag(hasB)},
		{Kind: opExpectAlive, E: e, P: flag(m.alive(e))},
		{Kind: opExpectLen, V: int64(len(m.a.rows)), W: int64(len(m.b.rows))},
		{Kind: opExpectOrder, V: orderHash(m.a.visible()), W: orderHash(m.b.visible())},
		{Kind: opExpectRemoved, V: pairHash(m.a.removed(), modelNumberA), W: pairHash(m.b.removed(), modelNumberB)},
		{Kind: opExpectOwned, E: e, P: owner, V: orderHash(slices.Values(m.ownedBy(fzOwners[owner])))},
	}

	return append(out, d.family(e)...)
}

// family lists what a system must read about e's place in the tree: its parent, its children in
// spawn order, and the rows its children hold.
func (d *fzDriver) family(e world.Entity) []fzOp {
	m := d.m

	return []fzOp{
		{Kind: opExpectFamily, E: e, V: orderHash(slices.Values(m.children(e))), W: int64(m.parent(e))},
		{
			Kind: opExpectOf, E: e,
			V: pairHash(rowsOf(m, &m.a, e), modelNumberA),
			W: pairHash(rowsOf(m, &m.b, e), modelNumberB),
		},
	}
}

func flag(b bool) uint8 {
	if b {
		return 1
	}

	return 0
}

// apply runs one operation on the model. It fills in what only the model knows: the ID a spawn
// will return, the items a drain will take. It reports false for an operation the system must not
// run.
func (d *fzDriver) apply(op *fzOp) bool {
	m := d.m

	switch op.Kind {
	case opSpawn:
		op.E = d.born(m.spawnAs(fzOwners[op.P], 0))
	case opSpawnChild:
		// Spawning under an entity that is not alive spawns nothing and returns the zero Entity.
		child := m.spawnChild(op.E)
		op.W = int64(child)

		if child != 0 {
			d.born(child)
		}
	case opDestroy:
		m.destroy(op.E)
	case opSetA:
		m.setA(op.E, op.V)
	case opSetB:
		m.setB(op.E, modelB(bValue(op.V)))
	case opMutB, opUpdateB:
		m.growB(op.E, op.V)
	case opUpdateA:
		if row, ok := m.a.rows[op.E]; ok {
			row.v = op.V
			m.a.rows[op.E] = row
		}
	case opUpdateNested:
		if row, ok := m.a.rows[op.E]; ok {
			m.growB(op.E, op.V)

			row.v = op.V + 1
			m.a.rows[op.E] = row
		}
	case opFloatB:
		if row, ok := m.b.rows[op.E]; ok {
			row.f = fzFloat(op.V, 0)
			m.b.rows[op.E] = row
		}
	case opDeleteA:
		m.a.del(op.E)
	case opDeleteB:
		m.b.del(op.E)
	case opUrgentA:
		if _, ok := m.a.rows[op.E]; ok {
			m.urgent[op.E] = true
		}
	case opTakeA:
		row, ok := m.a.rows[op.E]
		d.ptrs[op.P] = mPtr{e: op.E, inc: row.inc, ok: ok}
	case opWriteA:
		return d.writeThrough(op)
	default:
		return d.applyStream(op)
	}

	return true
}

// writeThrough writes through a pointer taken earlier, if the row it was taken from still exists.
func (d *fzDriver) writeThrough(op *fzOp) bool {
	ptr := d.ptrs[op.P]
	row, ok := d.m.a.rows[ptr.e]

	if !ptr.ok || !ok || row.inc != ptr.inc {
		return false
	}

	op.E = ptr.e
	row.v = op.V
	d.m.a.rows[ptr.e] = row

	return true
}

// applyStream handles signals, events, singletons, queues, outboxes and the reset.
func (d *fzDriver) applyStream(op *fzOp) bool {
	m := d.m

	switch op.Kind {
	case opPost:
		m.post(int(op.P%fzOutboxes), fzAddrs[op.P/fzOutboxes], op.V)
	case opSignal:
		m.sigs = append(m.sigs, op.V)
	case opEmit:
		m.evs = append(m.evs, fzEv{V: op.V, E: op.E})
	case opStateSet:
		m.stateN = op.V
		m.stateLog = append(slices.Clone(m.stateLog), op.V)
	case opStateTake:
		d.state = true
	case opStateWrite:
		if !d.state {
			return false
		}

		m.stateN = op.V
	case opKeepSet:
		m.keepN = op.V
	case opPush:
		m.queues[op.P] = append(m.queues[op.P], op.V)
	case opDrain:
		if !d.second {
			return false
		}

		op.W = valuesHash(m.drain(int(op.P), int(op.V)))
	case opReset:
		m.reset = true
	}

	return true
}

// fzTick is one tick's inputs with what the model expects of them.
type fzTick struct {
	inputs []world.Input
	codes  []world.ReplyCode
	abort  bool
	// why is the panic an aborting tick reports: one of fzOpPanic, fzCommandPanic, fzRecoveredPanic.
	why string
	// ptrs says which inputs go in as pointers: one bit for each input in turn, around again after
	// eight.
	ptrs uint8
	// scribble overwrites every body that went in as a pointer. A shard copies what an input points
	// to when it takes it, so nothing may change when the sender reuses the memory.
	scribble []func()
}

func (t *fzTick) add(sender world.Identity, body any, code world.ReplyCode) {
	t.inputs = append(t.inputs, world.Input{Sender: sender, Seq: uint64(len(t.inputs)), Body: body})
	t.codes = append(t.codes, code)
}

// addInput adds an input of a registered type, by value or as a pointer as the tick's next pointer
// bit says. The shard must treat the two alike.
func addInput[T any](t *fzTick, sender world.Identity, body T, code world.ReplyCode) {
	asPointer := t.ptrs&1 != 0
	t.ptrs = bits.RotateLeft8(t.ptrs, -1)

	if !asPointer {
		t.add(sender, body, code)
		return
	}

	held := &body
	t.add(sender, held, code)
	t.scribble = append(t.scribble, func() {
		var zero T

		*held = zero
	})
}

// begin starts a tick: the systems hold no pointers yet. The tick after a reset starts with the
// Init system.
func (d *fzDriver) begin() {
	d.start = d.m.clone()
	d.ptrs, d.state, d.second = [fzPtrSlots]mPtr{}, false, false
	d.abort, d.why, d.swallowed = false, "", false

	if d.m.initPending {
		d.m.initPending = false
		d.m.init()
	}
}

// beginSecond moves on to the second system. It starts with no pointers of its own, and may drain
// what the queues hold at this point.
func (d *fzDriver) beginSecond() {
	d.ptrs, d.state, d.second = [fzPtrSlots]mPtr{}, false, true
	// The first system has returned. If it swallowed a panic, the tick aborted right there.
	d.swallowed = false

	for i := range d.m.queues {
		d.m.limit[i] = len(d.m.queues[i])
	}
}

// command builds one command and settles what the model keeps of it: a command its system will not
// reach, or will reject, leaves the model as it was before the command.
//
// A command whose panic its system swallows ends the system's Each: the commands after it are not
// reached either. The model keeps what the command wrote, as the shard does until the tick aborts,
// because the system runs on and reads it.
func (d *fzDriver) command(skipEach bool, build func() (world.List[fzOp], uint8)) (
	world.List[fzOp], uint8, world.ReplyCode,
) {
	saved, savedPtrs, savedState := d.m.clone(), d.ptrs, d.state
	savedAbort, savedWhy, savedSwallowed := d.abort, d.why, d.swallowed
	unreached := skipEach || d.swallowed
	ops, outcome := build()

	code := world.CodeOK

	switch {
	case unreached:
		code = world.CodeUnhandled
		// The system never ran the script: the model, the pointers it would have taken and the
		// panic it would have raised all go back.
		d.m, d.ptrs, d.state = saved, savedPtrs, savedState
		d.abort, d.why, d.swallowed = savedAbort, savedWhy, savedSwallowed
	case outcome == outcomePanic:
		d.doom(fzCommandPanic)
	case outcome == outcomeSwallow:
		// If the script already panicked, the command never got as far as its own panic.
		if !d.abort {
			d.abort, d.why, d.swallowed = true, fzRecoveredPanic, true
		}
	case outcome == outcomeReject:
		code = world.CodeRejected
		// A rejection undoes the writes, puts back what was drained and withdraws a reset. The
		// system still holds the pointers it took.
		d.m = saved
	case outcome == outcomeError:
		code = world.CodeInternal
		d.m = saved
	}

	return ops, outcome, code
}

var fzPlayer = world.PlayerIdentity("fz")

// tick decodes one tick from three header bytes: which inputs it has, how many commands each
// command system gets, whether the first system will skip Each, and which inputs go in as
// pointers.
//
// The model runs the scripts in the order the systems will: the first system's script before
// Each, its commands, its script after Each, then the second system's script and its commands.
func (d *fzDriver) tick() fzTick {
	header, second := d.r.byte(), d.r.byte()
	hasPre := header&1 != 0
	skipEach := hasPre && header>>6 == 3
	decoded := func() (world.List[fzOp], uint8) { return d.script(), outcomeFor(d.r.byte()) }
	out := fzTick{ptrs: d.r.byte()}

	d.begin()

	if hasPre {
		addInput(&out, world.HostIdentity, fzPre{Ops: d.script(), SkipEach: skipEach}, world.CodeOK)
	}

	for range int(header>>1) & 3 {
		ops, outcome, code := d.command(skipEach, decoded)
		addInput(&out, fzPlayer, fzCmd{Ops: ops, Outcome: outcome}, code)
	}

	if header&8 != 0 {
		// A command from a sender that is not a player: refused before any system sees it.
		addInput(&out, world.HostIdentity, fzCmd{Outcome: outcomePanic}, world.CodeForbidden)
	}

	if header&16 != 0 {
		addInput(&out, world.HostIdentity, fzPost{Ops: d.script()}, world.CodeOK)
	}

	if header&32 != 0 {
		out.addRefused(second >> 5)
	}

	if d.outbox {
		for range int(second>>3) & 3 {
			d.ack(&out, d.r.byte(), d.r.byte())
		}
	}

	d.beginSecond()

	if second&4 != 0 {
		addInput(&out, world.HostIdentity, fzPre2{Ops: d.script()}, world.CodeOK)
	}

	for range int(second) & 3 {
		ops, outcome, code := d.command(false, decoded)
		addInput(&out, fzPlayer, fzCmd2{Ops: ops, Outcome: outcome}, code)
	}

	out.abort, out.why = d.abort, d.why

	return out
}

// ack adds one acknowledgement to the tick. It mostly names a message an outbox holds, which may
// be one the first system has posted in this very tick. Otherwise it repeats the last ID
// acknowledged, names an ID this tick may yet post, or names one drawn from the bytes, which was
// most likely never posted or acknowledged long ago. One in sixteen comes from a player, and is
// refused.
func (d *fzDriver) ack(out *fzTick, kind, pick byte) {
	held := slices.Concat(d.m.outbox[0], d.m.outbox[1])

	var id world.OutboxID

	switch k := kind % 8; {
	case k < 4 && len(held) > 0:
		id = held[int(pick)%len(held)].id
	case k == 4:
		id = d.lastAck
	case k == 5:
		id = world.OutboxID{Tick: d.m.tick + 1, Seq: uint32(pick % 4)}
	default:
		id = world.OutboxID{Tick: world.TickNum(pick % 16), Seq: uint32(pick>>4) % 4}
	}

	if kind>>4 == 15 {
		addInput(out, fzPlayer, world.OutboxAck{ID: id}, world.CodeForbidden)
		return
	}

	d.acknowledge(out, id)
}

// acknowledge adds an acknowledgement of id from the host.
func (d *fzDriver) acknowledge(out *fzTick, id world.OutboxID) {
	d.lastAck = id
	d.m.acks = append(d.m.acks, id)

	addInput(out, world.HostIdentity, world.OutboxAck{ID: id}, world.CodeOK)
}

// addRefused adds an input the shard must refuse without showing it to a system: a body no module
// registered, by value or by pointer; no body; a nil pointer to a registered type; an external
// signal from a player. Every one of them would panic the tick if a system ran it.
func (t *fzTick) addRefused(kind uint8) {
	switch kind {
	case 0:
		t.add(fzPlayer, fzUnknown{}, world.CodeUnknown)
	case 1:
		t.add(fzPlayer, nil, world.CodeUnknown)
	case 2:
		t.add(fzPlayer, (*fzCmd)(nil), world.CodeUnknown)
	case 3:
		t.add(fzPlayer, &fzUnknown{}, world.CodeUnknown)
	case 4:
		t.add(world.HostIdentity, (*fzPre)(nil), world.CodeUnknown)
	case 5:
		t.add(fzPlayer, fzPre{Ops: world.ListOf(fzOp{Kind: opPanic}), SkipEach: true}, world.CodeForbidden)
	case 6:
		t.add(fzPlayer, &fzPre{Ops: world.ListOf(fzOp{Kind: opPanic}), SkipEach: true}, world.CodeForbidden)
	default:
		// The sender is checked before the body is looked at.
		t.add(world.HostIdentity, (*fzCmd)(nil), world.CodeForbidden)
	}
}

// fzSpec describes a tick by hand: the first system's script before Each, its commands, its
// script after Each, then the second system's script before Each and its commands. acks are the
// IDs the tick's acknowledgements name. ptrs is fzTick.ptrs.
type fzSpec struct {
	pre      []fzOp
	skipEach bool
	cmds     []fzCmdSpec
	post     []fzOp
	pre2     []fzOp
	cmds2    []fzCmdSpec
	acks     []world.OutboxID
	ptrs     uint8
}

type fzCmdSpec struct {
	outcome uint8
	ops     []fzOp
}

// build turns a hand-written description into a tick, running the model as tick does.
func (d *fzDriver) build(spec fzSpec) fzTick {
	out := fzTick{ptrs: spec.ptrs}

	d.begin()

	if spec.pre != nil || spec.skipEach {
		pre := fzPre{Ops: d.scripted(spec.pre...), SkipEach: spec.skipEach}
		addInput(&out, world.HostIdentity, pre, world.CodeOK)
	}

	for _, cmd := range spec.cmds {
		ops, outcome, code := d.command(spec.skipEach, func() (world.List[fzOp], uint8) {
			return d.scripted(cmd.ops...), cmd.outcome
		})
		addInput(&out, fzPlayer, fzCmd{Ops: ops, Outcome: outcome}, code)
	}

	if spec.post != nil {
		addInput(&out, world.HostIdentity, fzPost{Ops: d.scripted(spec.post...)}, world.CodeOK)
	}

	for _, id := range spec.acks {
		d.acknowledge(&out, id)
	}

	d.beginSecond()

	if spec.pre2 != nil {
		addInput(&out, world.HostIdentity, fzPre2{Ops: d.scripted(spec.pre2...)}, world.CodeOK)
	}

	for _, cmd := range spec.cmds2 {
		ops, outcome, code := d.command(false, func() (world.List[fzOp], uint8) {
			return d.scripted(cmd.ops...), cmd.outcome
		})
		addInput(&out, fzPlayer, fzCmd2{Ops: ops, Outcome: outcome}, code)
	}

	out.abort, out.why = d.abort, d.why

	return out
}
