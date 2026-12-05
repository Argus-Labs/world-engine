package cardinal_test

import (
	"errors"
	"fmt"
	"iter"
	"maps"
	"math/bits"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

var errFuzzInternal = errors.New("fuzz: internal failure")

// fzHandles is everything a fuzz system writes with. Both fuzz systems hold one, the first as a
// named field and the second embedded, so the binder is exercised both ways.
type fzHandles struct {
	A         cardinal.Write[fzA]
	B         cardinal.Write[fzB]
	GoneA     cardinal.Removed[fzA]
	GoneB     cardinal.Removed[fzB]
	State     cardinal.WriteSingleton[fzState]
	Keep      cardinal.WriteSingleton[fzKeep]
	Sig       cardinal.Send[fzSig]
	Ev        cardinal.Emit[fzEv]
	Jobs      cardinal.Push[fzJob]
	ShardJobs cardinal.Push[fzShardJob]
	Mail      cardinal.Post[fzMail]
	Parcels   cardinal.Post[fzParcel]
	Reset     cardinal.Reset
	World     cardinal.Entities

	// NaNs is configuration, not a handle: which bits this shard's systems give a NaN. See fzNaN.
	NaNs int
}

// fzSwallowed is what a command with outcomeSwallow panics with.
type fzSwallowed struct{}

// swallow recovers the panic of a command with outcomeSwallow and passes every other panic on. It
// is what a system does that wraps its work in a recover, logs what it caught and carries on.
func swallow() {
	if r := recover(); r != nil {
		if _, ok := r.(fzSwallowed); !ok {
			panic(r)
		}
	}
}

// fzSystem executes the operations its inputs carry: one script before Each, one per command
// inside its savepoint, one after Each. Pointers it takes from Mut live in locals for the whole
// run, so a script can write through a pointer taken by an earlier script.
type fzSystem struct {
	Pre  cardinal.Recv[fzPre]
	Post cardinal.Recv[fzPost]
	Cmds cardinal.Cmds[fzCmd]
	H    fzHandles
}

// fzLocals is what one run of a fuzz system keeps between scripts.
type fzLocals struct {
	ptrs  [fzPtrSlots]*fzA
	state *fzState
	// drain takes up to count items off a queue and returns valuesHash of them. Only the second
	// system has one: a queue has one draining system.
	drain func(queue uint8, count int64) int64
}

func (s fzSystem) Run(cardinal.Tick) {
	var locals fzLocals

	skipEach := false

	for pre := range s.Pre.All() {
		s.H.exec(pre.Ops, &locals)

		skipEach = skipEach || pre.SkipEach
	}

	if !skipEach {
		s.each(&locals)
	}

	// After a swallowed panic the system is still running, with the command half done: the script
	// after Each runs, and reads and writes what the command left.
	for post := range s.Post.All() {
		s.H.exec(post.Ops, &locals)
	}
}

func (s fzSystem) each(locals *fzLocals) {
	defer swallow()

	s.Cmds.Each(func(c cardinal.Cmd[fzCmd]) error {
		return s.H.command(c.Body.Ops, c.Body.Outcome, locals)
	})
}

// fzSecond is a second command system that runs after the first and writes the same tables: its
// savepoints must cope with rows the first system already wrote this tick. It is also the system
// that drains both queues, before Each and inside commands.
type fzSecond struct {
	fzHandles

	Pre           cardinal.Recv[fzPre2]
	Cmds          cardinal.Cmds[fzCmd2]
	TakeJobs      cardinal.Drain[fzJob]
	TakeShardJobs cardinal.Drain[fzShardJob]
}

func (s fzSecond) Run(cardinal.Tick) {
	locals := fzLocals{drain: s.drain}

	for pre := range s.Pre.All() {
		s.exec(pre.Ops, &locals)
	}

	s.each(&locals)
}

func (s fzSecond) each(locals *fzLocals) {
	defer swallow()

	s.Cmds.Each(func(c cardinal.Cmd[fzCmd2]) error {
		return s.command(c.Body.Ops, c.Body.Outcome, locals)
	})
}

// drain takes up to count items. With a count of zero it does not call All at all; with a count
// below what is queued it leaves the loop early.
func (s fzSecond) drain(queue uint8, count int64) int64 {
	var taken []int64

	switch {
	case count <= 0:
	case queue == 0:
		for job := range s.TakeJobs.All() {
			taken = append(taken, job.V)
			if int64(len(taken)) == count {
				break
			}
		}
	default:
		for job := range s.TakeShardJobs.All() {
			taken = append(taken, job.V)
			if int64(len(taken)) == count {
				break
			}
		}
	}

	return valuesHash(taken)
}

// fzInit builds the run's starting state: see fzModel.init. It runs when the shard is built and
// again in the tick after each reset.
type fzInit struct {
	A     cardinal.Write[fzA]
	B     cardinal.Write[fzB]
	State cardinal.WriteSingleton[fzState]
	Keep  cardinal.WriteSingleton[fzKeep]
	Jobs  cardinal.Push[fzJob]
	World cardinal.Entities

	NaNs int
}

func (s fzInit) Run(cardinal.Tick) {
	root := s.World.Spawn(fzOwner)
	s.A.Set(root, fzA{V: fzInitA})
	s.B.Set(s.World.SpawnChild(root), bValueFor(fzInitB, s.NaNs))

	s.State.Mut().N = fzInitState
	s.Jobs.Push(fzJob{V: fzInitJob})
	s.Keep.Mut().Inits++
}

// command runs one command's script and ends the way its outcome says.
func (h *fzHandles) command(ops cardinal.List[fzOp], outcome uint8, locals *fzLocals) error {
	h.exec(ops, locals)

	switch outcome {
	case outcomeReject:
		return cardinal.Reject("fuzz says no")
	case outcomeError:
		return errFuzzInternal
	case outcomePanic:
		panic(fzCommandPanic)
	case outcomeSwallow:
		panic(fzSwallowed{})
	}

	return nil
}

func (h *fzHandles) exec(ops cardinal.List[fzOp], locals *fzLocals) {
	for op := range ops.Values() {
		if op.Kind >= opExpectA {
			h.expect(op)
		} else {
			h.apply(op, locals)
		}
	}
}

func (h *fzHandles) apply(op fzOp, locals *fzLocals) {
	switch op.Kind {
	case opSpawn:
		if got := h.World.Spawn(fzOwners[op.P]); got != op.E {
			panic(fmt.Sprintf("fuzz: spawned %s, the model predicted %s", got, op.E))
		}
	case opSpawnChild:
		if got := h.World.SpawnChild(op.E); got != cardinal.Entity(op.W) {
			panic(fmt.Sprintf("fuzz: spawned child %s of %s, the model predicted %s", got, op.E, cardinal.Entity(op.W)))
		}
	case opDestroy:
		h.World.Destroy(op.E)
	case opSetA:
		h.A.Set(op.E, fzA{V: op.V})
	case opSetB:
		h.B.Set(op.E, bValueFor(op.V, h.NaNs))
	case opMutB:
		if row := h.B.Mut(op.E); row != nil {
			growB(row, op.V)
		}
	case opFloatB:
		if row := h.B.Mut(op.E); row != nil {
			row.F = fzFloat(op.V, h.NaNs)
		}
	case opUpdateA:
		h.A.Update(op.E, func(row *fzA) { row.V = op.V })
	case opUpdateB:
		h.B.Update(op.E, func(row *fzB) { growB(row, op.V) })
	case opUpdateNested:
		h.A.Update(op.E, func(outer *fzA) {
			outer.V = op.V
			h.B.Update(op.E, func(row *fzB) { growB(row, op.V) })
			h.A.Update(op.E, func(inner *fzA) { inner.V++ })
		})
	case opTakeA:
		locals.ptrs[op.P] = h.A.Mut(op.E)
	case opWriteA:
		locals.ptrs[op.P].V = op.V
	case opDeleteA:
		h.A.Delete(op.E)
	case opDeleteB:
		h.B.Delete(op.E)
	case opUrgentA:
		h.A.Urgent(op.E)
	case opPanic:
		panic(fzOpPanic)
	default:
		h.applyStream(op, locals)
	}
}

// applyStream handles the operations on signals, events, singletons, queues, outboxes and the run.
func (h *fzHandles) applyStream(op fzOp, locals *fzLocals) {
	switch op.Kind {
	case opPost:
		to := fzAddrs[op.P/fzOutboxes]
		if op.P%fzOutboxes == 0 {
			h.Mail.To(to, fzMail{V: op.V})
		} else {
			h.Parcels.To(to, parcelValue(op.V))
		}
	case opSignal:
		h.Sig.Send(fzSig{V: op.V})
	case opEmit:
		h.Ev.Send(fzEv{V: op.V, E: op.E})
	case opStateSet:
		state := h.State.Mut()
		state.N = op.V
		state.Log.Append(op.V)
	case opStateTake:
		locals.state = h.State.Mut()
	case opStateWrite:
		locals.state.N = op.V
	case opKeepSet:
		h.Keep.Mut().N = op.V
	case opPush:
		if op.P == 0 {
			h.Jobs.Push(fzJob{V: op.V})
		} else {
			h.ShardJobs.Push(fzShardJob{V: op.V})
		}
	case opDrain:
		if got := locals.drain(op.P, op.V); got != op.W {
			panic(fmt.Sprintf("fuzz: draining %d from queue %d gave items the model does not predict", op.V, op.P))
		}
	case opReset:
		h.Reset.Request()
	}
}

// growB is the edit opMutB and the Update kinds make to a fzB row.
func growB(row *fzB, v int64) {
	row.Items.Append(int32(v))
	row.Name += "+"
}

// expect checks what the system can read against what the model says it should read right now.
// A mismatch panics, which aborts a tick the driver expected to commit.
func (h *fzHandles) expect(op fzOp) {
	present := op.P == 1

	switch op.Kind {
	case opExpectA:
		got, ok := h.A.Get(op.E)
		if ok != present || (ok && got.V != op.V) || h.A.Has(op.E) != ok {
			panic(fmt.Sprintf("fuzz: fzA[%s] reads (%d, %t), the model has (%d, %t)", op.E, got.V, ok, op.V, present))
		}
	case opExpectB:
		got, ok := h.B.Get(op.E)
		if ok != present || (ok && int64(got.Items.Len()) != op.V) {
			panic(fmt.Sprintf("fuzz: fzB[%s] reads (len %d, %t), the model has (len %d, %t)",
				op.E, got.Items.Len(), ok, op.V, present))
		}
	case opExpectAlive:
		if h.World.Alive(op.E) != present {
			panic(fmt.Sprintf("fuzz: Alive(%s) is %t, the model says %t", op.E, !present, present))
		}
	case opExpectLen:
		if int64(h.A.Len()) != op.V || int64(h.B.Len()) != op.W {
			panic(fmt.Sprintf("fuzz: Len is (%d, %d), the model has (%d, %d)", h.A.Len(), h.B.Len(), op.V, op.W))
		}
	case opExpectOrder:
		gotA, gotB := orderHash(keys(h.A.All())), orderHash(keys(h.B.All()))
		if gotA != op.V || gotB != op.W {
			panic("fuzz: All visits rows in an order the model does not predict")
		}
	default:
		h.expectRelations(op)
	}
}

func numberA(a fzA) int64 { return a.V }
func numberB(b fzB) int64 { return int64(b.Items.Len()) }

// expectRelations checks what the system reads through parent links, owner lists and Removed.
func (h *fzHandles) expectRelations(op fzOp) {
	switch op.Kind {
	case opExpectFamily:
		children := slices.Collect(h.World.Children(op.E))
		if orderHash(slices.Values(children)) != op.V || h.World.Parent(op.E) != cardinal.Entity(op.W) {
			panic(fmt.Sprintf("fuzz: %s has children %v and parent %s, the model has parent %s and other children",
				op.E, children, h.World.Parent(op.E), cardinal.Entity(op.W)))
		}
	case opExpectOf:
		gotA, gotB := pairHash(h.A.Of(op.E), numberA), pairHash(h.B.Of(op.E), numberB)
		if gotA != op.V || gotB != op.W {
			panic(fmt.Sprintf("fuzz: Of(%s) yields rows the model does not predict", op.E))
		}
	case opExpectRemoved:
		gotA, gotB := pairHash(h.GoneA.All(), numberA), pairHash(h.GoneB.All(), numberB)
		if gotA != op.V || gotB != op.W {
			panic("fuzz: Removed yields rows the model does not predict")
		}
	case opExpectOwned:
		owner := fzOwners[op.P]
		owned := slices.Collect(h.World.OwnedBy(owner))

		if h.World.Owner(op.E) != owner || orderHash(slices.Values(owned)) != op.V {
			panic(fmt.Sprintf("fuzz: %s is owned by %q, who owns %v; the model has owner %q and other entities",
				op.E, h.World.Owner(op.E), owned, owner))
		}
	}
}

// keys returns the entities of a table iteration.
func keys[V any](rows iter.Seq2[cardinal.Entity, V]) iter.Seq[cardinal.Entity] {
	return func(yield func(cardinal.Entity) bool) {
		for e := range rows {
			if !yield(e) {
				return
			}
		}
	}
}

// fzSink records the signals it received in a singleton, so the stream becomes checkable state.
type fzSink struct {
	In  cardinal.Recv[fzSig]
	Log cardinal.WriteSingleton[fzSigLog]
}

func (s fzSink) Run(cardinal.Tick) {
	var seen cardinal.List[int64]
	for sig := range s.In.All() {
		seen.Append(sig.V)
	}

	s.Log.Mut().Seen = seen
}

// fzQueueNames are the wire names of the two queues, by queue number.
var fzQueueNames = [fzQueues]string{"fz.fzJob", "fz.fzShardJob"}

// fzOutboxNames are the wire names of the two outboxes, by outbox number.
var fzOutboxNames = [fzOutboxes]string{"fz.fzMail", "fz.fzParcel"}

func fuzzModule() cardinal.ModuleDef { return fuzzModuleFor(0) }

// fuzzModuleFor is the fuzz module with systems that write their NaNs in the given flavour.
func fuzzModuleFor(nans int) cardinal.ModuleDef {
	return cardinal.Module("fz",
		cardinal.Component[fzA](cardinal.Public, cardinal.SyncEvery(3)),
		cardinal.Component[fzB](cardinal.Owner),
		cardinal.Singleton[fzState](cardinal.Public),
		cardinal.Singleton[fzSigLog](),
		cardinal.Singleton[fzKeep](cardinal.PerShard),
		cardinal.Queue[fzJob](),
		cardinal.Queue[fzShardJob](cardinal.PerShard),
		cardinal.Outbox[fzMail](),
		cardinal.Outbox[fzParcel](cardinal.PerShard),
		cardinal.Signal[fzPre](cardinal.External),
		cardinal.Signal[fzPost](cardinal.External),
		cardinal.Signal[fzPre2](cardinal.External),
		cardinal.Signal[fzSig](),
		cardinal.Command[fzCmd](),
		cardinal.Command[fzCmd2](),
		cardinal.Event[fzEv](cardinal.About(func(e fzEv) cardinal.Entity { return e.E })),
		cardinal.Init(fzInit{NaNs: nans}),
		cardinal.System(fzSystem{H: fzHandles{NaNs: nans}}),
		cardinal.System(fzSecond{NaNs: nans}),
		cardinal.System[fzSink](),
	)
}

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
	known []cardinal.Entity // every entity ever spawned, alive or not, and the zero Entity
	// recent holds the last few entities an operation named, so that a run of operations often
	// lands on the same entity however many there are.
	recent [4]cardinal.Entity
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
	lastAck cardinal.OutboxID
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
func (d *fzDriver) entity() cardinal.Entity {
	b := d.r.byte()
	if b >= 128 {
		return d.recent[int(b)%len(d.recent)]
	}

	return d.note(d.known[int(b)%len(d.known)])
}

func (d *fzDriver) note(e cardinal.Entity) cardinal.Entity {
	d.recent[d.turn%len(d.recent)] = e
	d.turn++

	return e
}

// born records an entity a spawn created, so that later operations can name it.
func (d *fzDriver) born(e cardinal.Entity) cardinal.Entity {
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
func (d *fzDriver) script() cardinal.List[fzOp] {
	var out []fzOp

	for range int(d.r.byte()) % 5 {
		var done bool
		if out, done = d.step(out, d.decode()); done {
			break
		}
	}

	return cardinal.ListOf(out...)
}

// scripted applies hand-written ops to the model, in order, and returns them as a system will run
// them.
func (d *fzDriver) scripted(ops ...fzOp) cardinal.List[fzOp] {
	var out []fzOp

	for _, op := range ops {
		var done bool
		if out, done = d.step(out, op); done {
			break
		}
	}

	return cardinal.ListOf(out...)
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
	if child := cardinal.Entity(op.W); op.Kind == opSpawnChild && child != 0 {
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
func (d *fzDriver) expectations(e cardinal.Entity) []fzOp {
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
func (d *fzDriver) family(e cardinal.Entity) []fzOp {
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
	inputs []cardinal.Input
	codes  []cardinal.ReplyCode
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

func (t *fzTick) add(sender cardinal.Identity, body any, code cardinal.ReplyCode) {
	t.inputs = append(t.inputs, cardinal.Input{Sender: sender, Seq: uint64(len(t.inputs)), Body: body})
	t.codes = append(t.codes, code)
}

// addInput adds an input of a registered type, by value or as a pointer as the tick's next pointer
// bit says. The shard must treat the two alike.
func addInput[T any](t *fzTick, sender cardinal.Identity, body T, code cardinal.ReplyCode) {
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
func (d *fzDriver) command(skipEach bool, build func() (cardinal.List[fzOp], uint8)) (
	cardinal.List[fzOp], uint8, cardinal.ReplyCode,
) {
	saved, savedPtrs, savedState := d.m.clone(), d.ptrs, d.state
	savedAbort, savedWhy, savedSwallowed := d.abort, d.why, d.swallowed
	unreached := skipEach || d.swallowed
	ops, outcome := build()

	code := cardinal.CodeOK

	switch {
	case unreached:
		code = cardinal.CodeUnhandled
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
		code = cardinal.CodeRejected
		// A rejection undoes the writes, puts back what was drained and withdraws a reset. The
		// system still holds the pointers it took.
		d.m = saved
	case outcome == outcomeError:
		code = cardinal.CodeInternal
		d.m = saved
	}

	return ops, outcome, code
}

var fzPlayer = cardinal.PlayerIdentity("fz")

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
	decoded := func() (cardinal.List[fzOp], uint8) { return d.script(), outcomeFor(d.r.byte()) }
	out := fzTick{ptrs: d.r.byte()}

	d.begin()

	if hasPre {
		addInput(&out, cardinal.HostIdentity, fzPre{Ops: d.script(), SkipEach: skipEach}, cardinal.CodeOK)
	}

	for range int(header>>1) & 3 {
		ops, outcome, code := d.command(skipEach, decoded)
		addInput(&out, fzPlayer, fzCmd{Ops: ops, Outcome: outcome}, code)
	}

	if header&8 != 0 {
		// A command from a sender that is not a player: refused before any system sees it.
		addInput(&out, cardinal.HostIdentity, fzCmd{Outcome: outcomePanic}, cardinal.CodeForbidden)
	}

	if header&16 != 0 {
		addInput(&out, cardinal.HostIdentity, fzPost{Ops: d.script()}, cardinal.CodeOK)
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
		addInput(&out, cardinal.HostIdentity, fzPre2{Ops: d.script()}, cardinal.CodeOK)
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

	var id cardinal.OutboxID

	switch k := kind % 8; {
	case k < 4 && len(held) > 0:
		id = held[int(pick)%len(held)].id
	case k == 4:
		id = d.lastAck
	case k == 5:
		id = cardinal.OutboxID{Tick: d.m.tick + 1, Seq: uint32(pick % 4)}
	default:
		id = cardinal.OutboxID{Tick: cardinal.TickNum(pick % 16), Seq: uint32(pick>>4) % 4}
	}

	if kind>>4 == 15 {
		addInput(out, fzPlayer, cardinal.OutboxAck{ID: id}, cardinal.CodeForbidden)
		return
	}

	d.acknowledge(out, id)
}

// acknowledge adds an acknowledgement of id from the host.
func (d *fzDriver) acknowledge(out *fzTick, id cardinal.OutboxID) {
	d.lastAck = id
	d.m.acks = append(d.m.acks, id)

	addInput(out, cardinal.HostIdentity, cardinal.OutboxAck{ID: id}, cardinal.CodeOK)
}

// addRefused adds an input the shard must refuse without showing it to a system: a body no module
// registered, by value or by pointer; no body; a nil pointer to a registered type; an external
// signal from a player. Every one of them would panic the tick if a system ran it.
func (t *fzTick) addRefused(kind uint8) {
	switch kind {
	case 0:
		t.add(fzPlayer, fzUnknown{}, cardinal.CodeUnknown)
	case 1:
		t.add(fzPlayer, nil, cardinal.CodeUnknown)
	case 2:
		t.add(fzPlayer, (*fzCmd)(nil), cardinal.CodeUnknown)
	case 3:
		t.add(fzPlayer, &fzUnknown{}, cardinal.CodeUnknown)
	case 4:
		t.add(cardinal.HostIdentity, (*fzPre)(nil), cardinal.CodeUnknown)
	case 5:
		t.add(fzPlayer, fzPre{Ops: cardinal.ListOf(fzOp{Kind: opPanic}), SkipEach: true}, cardinal.CodeForbidden)
	case 6:
		t.add(fzPlayer, &fzPre{Ops: cardinal.ListOf(fzOp{Kind: opPanic}), SkipEach: true}, cardinal.CodeForbidden)
	default:
		// The sender is checked before the body is looked at.
		t.add(cardinal.HostIdentity, (*fzCmd)(nil), cardinal.CodeForbidden)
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
	acks     []cardinal.OutboxID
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
		addInput(&out, cardinal.HostIdentity, pre, cardinal.CodeOK)
	}

	for _, cmd := range spec.cmds {
		ops, outcome, code := d.command(spec.skipEach, func() (cardinal.List[fzOp], uint8) {
			return d.scripted(cmd.ops...), cmd.outcome
		})
		addInput(&out, fzPlayer, fzCmd{Ops: ops, Outcome: outcome}, code)
	}

	if spec.post != nil {
		addInput(&out, cardinal.HostIdentity, fzPost{Ops: d.scripted(spec.post...)}, cardinal.CodeOK)
	}

	for _, id := range spec.acks {
		d.acknowledge(&out, id)
	}

	d.beginSecond()

	if spec.pre2 != nil {
		addInput(&out, cardinal.HostIdentity, fzPre2{Ops: d.scripted(spec.pre2...)}, cardinal.CodeOK)
	}

	for _, cmd := range spec.cmds2 {
		ops, outcome, code := d.command(false, func() (cardinal.List[fzOp], uint8) {
			return d.scripted(cmd.ops...), cmd.outcome
		})
		addInput(&out, fzPlayer, fzCmd2{Ops: ops, Outcome: outcome}, code)
	}

	out.abort, out.why = d.abort, d.why

	return out
}

// fzHarness is two shards and the model, all fed the same inputs. The second shard's systems write
// every NaN with other bits than the first shard's do: the two must stay the same shard.
type fzHarness struct {
	first, second *cardinal.Shard
	d             *fzDriver
	// families makes prefill spawn some of the population as children, and under a second owner.
	families bool
}

func newFzHarness(t *testing.T, data []byte) *fzHarness {
	t.Helper()

	return newFzHarnessWith(t, data, cardinal.ShardOptions{})
}

// newFzHarnessWith builds the harness with the first shard under opts. The second shard always has
// the default options, so whatever opts adds must change nothing a tick computes.
func newFzHarnessWith(t *testing.T, data []byte, opts cardinal.ShardOptions) *fzHarness {
	t.Helper()

	first, err := cardinal.NewShard(opts, fuzzModule())
	require.NoError(t, err)

	second, err := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModuleFor(1))
	require.NoError(t, err)

	// A new shard has run its Init system.
	m := newModel()
	m.init()
	m.commitSetup()

	h := &fzHarness{
		first:  first,
		second: second,
		d:      &fzDriver{r: &fzReader{data: data}, m: m, known: []cardinal.Entity{0}},
	}

	for i := range m.slots {
		h.d.known = append(h.d.known, m.entity(i))
	}

	h.check(t)

	return h
}

// prefill gives both shards and the model a starting population of count entities. Some have no
// fzA row and some no fzB row, so the two tables hold their rows in different orders.
func (h *fzHarness) prefill(t *testing.T, count int) []cardinal.Entity {
	t.Helper()

	d := h.d
	spawned := make([]cardinal.Entity, 0, count)

	for i := range count {
		v := int64(i)
		owner, parent := fzOwner, cardinal.Entity(0)

		if h.families {
			switch {
			case i%4 == 3:
				parent = spawned[i-1]
			case i%7 == 6:
				parent = spawned[i/2]
			case i%6 == 5:
				owner = fzOwner2
			}
		}

		var want cardinal.Entity
		if parent != 0 {
			want = d.m.spawnChild(parent)
		} else {
			want = d.m.spawnAs(owner, 0)
		}

		for flavour, s := range []*cardinal.Shard{h.first, h.second} {
			var (
				e   cardinal.Entity
				err error
			)

			components := []any{bValueFor(v, flavour)}
			if i%3 != 0 {
				components = []any{fzA{V: v}, bValueFor(v, flavour)}
			}

			if parent != 0 {
				e, err = s.SpawnChild(parent, components...)
			} else {
				e, err = s.Spawn(owner, components...)
			}

			require.NoError(t, err)
			require.Equal(t, want, e, "prefill spawn")

			if i%5 == 4 {
				require.NoError(t, cardinal.Delete[fzB](s, e))
			}
		}

		d.known = append(d.known, want)
		spawned = append(spawned, want)

		if i%3 != 0 {
			d.m.setA(want, v)
		}

		d.m.setB(want, modelB(bValue(v)))
		d.m.commitSetup()

		if i%5 == 4 {
			d.m.b.del(want)
			d.m.commitSetup()
		}
	}

	h.check(t)

	return spawned
}

// setupEdits applies a few out-of-tick edits, decoded from the fuzz bytes, to both shards and the
// model.
func (h *fzHarness) setupEdits(t *testing.T) {
	t.Helper()

	d := h.d

	for range int(d.r.byte()) % 3 {
		kind, e, v := d.r.byte()%7, d.entity(), d.value()

		h.setupEdit(t, kind, e, v)
		d.m.commitSetup()
	}
}

// setupEdit applies one out-of-tick edit to the model and to both shards.
func (h *fzHarness) setupEdit(t *testing.T, kind uint8, e cardinal.Entity, v int64) {
	t.Helper()

	m := h.d.m
	shards := []*cardinal.Shard{h.first, h.second}

	switch kind {
	case 0:
		want := h.d.born(m.spawn())
		m.setA(want, v)

		for _, s := range shards {
			got, err := s.Spawn(fzOwner, fzA{V: v})
			require.NoError(t, err)
			require.Equal(t, want, got, "setup spawn")
		}
	case 1:
		m.destroy(e)

		for _, s := range shards {
			s.Destroy(e)
		}
	case 2:
		alive := m.alive(e)
		m.setB(e, modelB(bValue(v)))

		for flavour, s := range shards {
			if err := cardinal.Set(s, e, bValueFor(v, flavour)); alive {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, cardinal.ErrInvalidEntity)
			}
		}
	case 3:
		m.a.del(e)

		for _, s := range shards {
			require.NoError(t, cardinal.Delete[fzA](s, e))
		}
	case 4:
		want := m.spawnChild(e)
		if want != 0 {
			m.setA(h.d.born(want), v)
		}

		for _, s := range shards {
			got, err := s.SpawnChild(e, fzA{V: v})
			if want == 0 {
				require.ErrorIs(t, err, cardinal.ErrInvalidEntity)
			} else {
				require.NoError(t, err)
			}

			require.Equal(t, want, got, "setup spawn child")
		}
	case 5:
		queue := int(v) & 1
		m.queues[queue] = append(m.queues[queue], v)

		for _, s := range shards {
			if queue == 0 {
				require.NoError(t, cardinal.PushQueue(s, fzJob{V: v}))
			} else {
				require.NoError(t, cardinal.PushQueue(s, fzShardJob{V: v}))
			}
		}
	default:
		m.keepN = v

		for _, s := range shards {
			keep, _ := cardinal.GetSingleton[fzKeep](s)
			keep.N = v
			require.NoError(t, cardinal.SetSingleton(s, keep))
		}
	}
}

// fzCommit is what the model knew of a tick just before it committed, which the commit consumes.
type fzCommit struct {
	urgent map[cardinal.Entity]bool
	evs    []fzEv
	taken  [fzQueues]int
	reset  bool
}

// run ticks both shards with step and checks everything FuzzShardVsModel promises. With replay
// set it first runs the tick on the first shard, restores the checkpoint taken before it, and
// only then runs it for real: a restored shard must be the shard that never ran the tick.
func (h *fzHarness) run(t *testing.T, step fzTick, replay bool) (cardinal.TickResult, error) {
	t.Helper()

	d := h.d
	in := cardinal.TickInput{Inputs: step.inputs}
	digestBefore, tickBefore := h.first.Digest(), h.first.TickNum()

	if replay {
		checkpoint := h.first.Checkpoint()
		_, _ = h.first.Tick(in)

		require.NoError(t, h.first.Restore(checkpoint))
		require.Equal(t, digestBefore, h.first.Digest(), "restore did not bring the digest back")
		checkState(t, h.first, d.start)
	}

	res, err := h.first.Tick(in)
	_, errSecond := h.second.Tick(in)

	if step.abort {
		require.ErrorIs(t, err, cardinal.ErrTickAborted)
		require.ErrorIs(t, errSecond, cardinal.ErrTickAborted)

		// It aborted with the panic the model expects, not because a system read something the
		// model did not predict on the way to it.
		for _, tickErr := range []error{err, errSecond} {
			var abort *cardinal.AbortError

			require.ErrorAs(t, tickErr, &abort)
			require.Equal(t, step.why, abort.Panic)
		}

		// An aborted tick never ran: the model goes back to where the tick started.
		d.m = d.start

		require.Equal(t, digestBefore, h.first.Digest(), "an aborted tick changed the digest")
		require.Equal(t, tickBefore, h.first.TickNum(), "an aborted tick advanced the tick number")
	} else {
		require.NoError(t, err)
		require.NoError(t, errSecond)

		commit := fzCommit{urgent: maps.Clone(d.m.urgent), evs: d.m.evs, taken: d.m.taken, reset: d.m.reset}
		d.m.commit()

		checkChanges(t, res, d.start, d.m, commit)
		checkReplies(t, res, step)
		require.Equal(t, tickBefore+1, res.Tick)
		require.Equal(t, res.Digest, h.first.Digest())
	}

	// The sender reuses the memory its pointer bodies were in. The checks below, and every later
	// tick, would show a shard that still read from it.
	for _, scribble := range step.scribble {
		scribble()
	}

	h.check(t)

	return res, err
}

// check compares the first shard with the model and with the second shard.
func (h *fzHarness) check(t *testing.T) {
	t.Helper()

	checkState(t, h.first, h.d.m)
	require.Equal(t, h.first.Digest(), h.second.Digest(), "two shards fed the same inputs disagree")
	require.Equal(t, h.first.Digest(), h.first.RecomputeDigest(), "the incremental digest drifted")
	require.Equal(t, h.first.TickNum(), h.second.TickNum())
}

// finish checks that a fresh shard loaded from the first one's view is the same shard.
func (h *fzHarness) finish(t *testing.T) {
	t.Helper()

	third, err := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
	require.NoError(t, err)
	require.NoError(t, third.Load(h.first.View()))
	require.Equal(t, h.first.Digest(), third.Digest(), "Load(View) did not reproduce the digest")
	require.Equal(t, third.Digest(), third.RecomputeDigest())
	checkState(t, third, h.d.m)
}

// runShardVsModel decodes data into a starting population and up to 24 ticks, and runs them.
func runShardVsModel(t *testing.T, data []byte) {
	t.Helper()

	runShardVsModelWith(t, data, cardinal.ShardOptions{})
}

// runShardVsModelWith is runShardVsModel with the first shard built under opts, and returns that
// shard.
func runShardVsModelWith(t *testing.T, data []byte, opts cardinal.ShardOptions) *cardinal.Shard {
	t.Helper()

	h := newFzHarnessWith(t, data, opts)
	h.families = true

	first := h.d.r.byte()
	h.d.updates = updateMode(first)
	h.d.outbox = outboxMode(first)
	h.prefill(t, [...]int{0, 5, 24, 70}[first&3])

	for range 24 {
		if !h.d.r.more() {
			break
		}

		h.setupEdits(t)

		step := h.d.tick()
		_, _ = h.run(t, step, h.d.r.byte()%4 == 0)
	}

	h.finish(t)

	return h.first
}

func checkReplies(t *testing.T, res cardinal.TickResult, step fzTick) {
	t.Helper()

	require.Len(t, res.Replies, len(step.codes))

	for i, want := range step.codes {
		reply := res.Replies[i]
		require.Equal(t, want, reply.Code, "reply %d", i)
		require.Equal(t, step.inputs[i].Seq, reply.Seq)
		require.Equal(t, step.inputs[i].Sender, reply.Sender)
		require.Equal(t, want == cardinal.CodeOK, reply.OK())

		switch want {
		case cardinal.CodeOK:
			require.NoError(t, reply.Err)
			require.Empty(t, reply.Message)
		case cardinal.CodeInternal:
			require.ErrorIs(t, reply.Err, errFuzzInternal)
			require.NotContains(t, reply.Message, "fuzz", "an internal error's text must not reach the client")
		case cardinal.CodeUnhandled:
			require.ErrorIs(t, reply.Err, cardinal.ErrUnhandled)
		case cardinal.CodeRejected:
			require.Equal(t, "fuzz says no", reply.Message)
			require.True(t, cardinal.IsRejection(reply.Err))
		case cardinal.CodeForbidden:
			require.ErrorIs(t, reply.Err, cardinal.ErrSenderNotAllowed)
		case cardinal.CodeUnknown:
			require.ErrorIs(t, reply.Err, cardinal.ErrUnknownInput)
		}
	}
}

// checkState compares everything a shard's View exposes with the model: every entity slot with its
// parent and spawn number, the free list in order, every row of both tables in dense order, the
// singletons, both queues in order, and both outboxes with every message's ID and destination. It
// also checks the lists the shard derives from the slots, children and owned entities, against the
// model's reading of the same slots.
func checkState(t *testing.T, s *cardinal.Shard, m *fzModel) {
	t.Helper()

	view := s.View()
	require.Equal(t, len(m.slots), view.EntitySlots())
	require.Equal(t, m.seq, view.SpawnSeq(), "spawn counter")
	require.Equal(t, m.initPending, view.InitPending(), "init pending")

	for i, want := range m.slots {
		got := view.EntitySlot(i)
		require.Equal(t, want.gen, got.Generation, "slot %d generation", i)
		require.Equal(t, want.alive, got.Alive, "slot %d alive", i)
		require.Equal(t, want.owner, got.Owner, "slot %d owner", i)
		require.Equal(t, want.parent, got.Parent, "slot %d parent", i)
		require.Equal(t, want.seq, got.Seq, "slot %d spawn number", i)
		require.False(t, got.Retired)

		if e := m.entity(i); want.alive {
			children := slices.Collect(s.Children(e))
			require.Equal(t, want.parent, s.Parent(e), "Parent(%s)", e)
			require.True(t, slices.Equal(m.children(e), children),
				"Children(%s): want %v, got %v", e, m.children(e), children)
		}
	}

	for _, owner := range fzOwners {
		owned := slices.Collect(s.OwnedBy(owner))
		require.True(t, slices.Equal(m.ownedBy(owner), owned),
			"OwnedBy(%q): want %v, got %v", owner, m.ownedBy(owner), owned)
	}

	require.True(t, slices.Equal(m.free, view.FreeList()), "free list: want %v, got %v", m.free, view.FreeList())

	tableA, ok := view.TableByName("fz.fzA")
	require.True(t, ok)
	require.True(t, slices.Equal(m.a.order, tableA.Entities()),
		"fzA rows: want %v, got %v", m.a.order, tableA.Entities())

	for i := range tableA.Len() {
		e, ptr := tableA.Row(i)
		require.Equal(t, m.a.rows[e].v, (*fzA)(ptr).V, "fzA[%s]", e)

		found, has := tableA.Lookup(e)
		require.True(t, has)
		require.Equal(t, ptr, found)
	}

	tableB, ok := view.TableByName("fz.fzB")
	require.True(t, ok)
	require.True(t, slices.Equal(m.b.order, tableB.Entities()),
		"fzB rows: want %v, got %v", m.b.order, tableB.Entities())

	for i := range tableB.Len() {
		e, ptr := tableB.Row(i)
		require.True(t, m.b.rows[e].equal(modelB(*(*fzB)(ptr))), "fzB[%s]", e)
	}

	checkSingletons(t, s, m)
	checkQueues(t, s, m)
	checkOutboxes(t, s, m)
}

// checkOutboxes reads both outboxes through the view, and through OutboxOf, against the model.
func checkOutboxes(t *testing.T, s *cardinal.Shard, m *fzModel) {
	t.Helper()

	view := s.View()
	require.Equal(t, uint64(m.tick), uint64(view.Tick()), "tick number")
	require.Equal(t, fzOutboxes, view.Outboxes())

	for i, name := range fzOutboxNames {
		box, ok := view.OutboxByName(name)
		require.True(t, ok)
		require.Equal(t, name, view.Outbox(i).Entry().Name)
		require.Equal(t, len(m.outbox[i]), box.Len(), "outbox %s: want %v", name, m.outbox[i])

		for j, want := range m.outbox[i] {
			got := box.Message(j)
			require.Equal(t, want.id, got.ID, "outbox %s message %d", name, j)
			require.Equal(t, want.to, got.To, "outbox %s message %s", name, want.id)
			requireBody(t, got, want)
		}
	}

	mail := cardinal.OutboxOf[fzMail](s)
	require.Len(t, mail, len(m.outbox[0]))

	for j, want := range m.outbox[0] {
		require.Equal(t, cardinal.Posted[fzMail]{ID: want.id, To: want.to, Body: fzMail{V: want.v}}, mail[j])
	}
}

// requireBody checks that a message holds the body the model derives for it.
func requireBody(t *testing.T, got cardinal.OutboxMessage, want mPost) {
	t.Helper()

	if got.Entry.Name == fzOutboxNames[0] {
		require.Equal(t, want.v, (*fzMail)(got.Body).V, "message %s", want.id)
		return
	}

	require.True(t, sameParcel(*(*fzParcel)(got.Body), want.v), "message %s", want.id)
}

func checkSingletons(t *testing.T, s *cardinal.Shard, m *fzModel) {
	t.Helper()

	state, _ := cardinal.GetSingleton[fzState](s)
	require.Equal(t, m.stateN, state.N)
	require.True(t, slices.Equal(m.stateLog, slices.Collect(state.Log.Values())))

	sigLog, _ := cardinal.GetSingleton[fzSigLog](s)
	require.True(t, slices.Equal(m.sigLog, slices.Collect(sigLog.Seen.Values())),
		"signals received: want %v, got %v", m.sigLog, slices.Collect(sigLog.Seen.Values()))

	keep, _ := cardinal.GetSingleton[fzKeep](s)
	require.Equal(t, fzKeep{N: m.keepN, Inits: m.inits}, keep, "the PerShard singleton")
}

// checkQueues reads the run's queue through the view and the shard's through QueueItems.
func checkQueues(t *testing.T, s *cardinal.Shard, m *fzModel) {
	t.Helper()

	view := s.View()
	require.Equal(t, fzQueues, view.Queues())

	for i, name := range fzQueueNames {
		queue, ok := view.QueueByName(name)
		require.True(t, ok)
		require.Equal(t, name, view.Queue(i).Entry().Name)
		require.Equal(t, len(m.queues[i]), queue.Len(), "queue %s: want %v", name, m.queues[i])
	}

	jobs, _ := view.QueueByName(fzQueueNames[0])
	for i, want := range m.queues[0] {
		require.Equal(t, want, (*fzJob)(jobs.Item(i)).V, "queue %s item %d", fzQueueNames[0], i)
	}

	shardJobs := cardinal.QueueItems[fzShardJob](s)
	require.Len(t, shardJobs, len(m.queues[1]))

	for i, want := range m.queues[1] {
		require.Equal(t, want, shardJobs[i].V, "queue %s item %d", fzQueueNames[1], i)
	}
}

func sortedEntities(rows []cardinal.Row) []cardinal.Entity {
	out := rowEntities(rows)
	slices.Sort(out)

	return out
}

func sorted(entities []cardinal.Entity) []cardinal.Entity {
	out := slices.Clone(entities)
	slices.Sort(out)

	return out
}

// checkChanges compares a tick's ChangeSet with the model's diff across the tick: which rows of
// each table were inserted, updated and deleted and what the changed rows now hold, which
// singletons changed, what each queue lost at the front and gained at the back, which events were
// emitted in what order, which entities were spawned and destroyed, and whether the run was reset.
func checkChanges(t *testing.T, res cardinal.TickResult, before, after *fzModel, commit fzCommit) {
	t.Helper()

	cs := res.Changes
	require.Equal(t, res.Tick, cs.Tick)
	require.Equal(t, commit.reset, cs.Reset, "ChangeSet.Reset")

	checkTableChanges(t, cs, before, after, commit.urgent)

	var wantSingletons []string
	if before.stateN != after.stateN || !slices.Equal(before.stateLog, after.stateLog) {
		wantSingletons = append(wantSingletons, "fz.fzState")
	}

	if !slices.Equal(before.sigLog, after.sigLog) {
		wantSingletons = append(wantSingletons, "fz.fzSigLog")
	}

	if before.keepN != after.keepN || before.inits != after.inits {
		wantSingletons = append(wantSingletons, "fz.fzKeep")
	}

	var gotSingletons []string
	for _, change := range cs.Singletons {
		gotSingletons = append(gotSingletons, change.Name)
	}

	require.Equal(t, wantSingletons, gotSingletons, "changed singletons")

	checkQueueChanges(t, cs, before, after, commit)
	checkOutboxChanges(t, cs, before, after)

	require.True(t, slices.Equal(commit.evs, cardinal.EventsOf[fzEv](cs)),
		"events: want %v, got %v", commit.evs, cardinal.EventsOf[fzEv](cs))

	spawned, destroyed := diffAlive(before, after, commit.reset)
	require.True(t, slices.Equal(spawned, sorted(cs.Spawned)), "spawned: want %v, got %v", spawned, cs.Spawned)
	require.True(t, slices.Equal(destroyed, sorted(cs.Destroyed)),
		"destroyed: want %v, got %v", destroyed, cs.Destroyed)
}

func checkTableChanges(
	t *testing.T, cs cardinal.ChangeSet, before, after *fzModel, urgent map[cardinal.Entity]bool,
) {
	t.Helper()

	want := map[string]tableDiff{
		"fz.fzA": diffA(before, after, urgent),
		"fz.fzB": diffRows(before.b.rows, after.b.rows, mB.equal),
	}

	seen := 0

	for _, change := range cs.Tables {
		diff, known := want[change.Name]
		require.True(t, known, "unexpected table %s in the ChangeSet", change.Name)
		require.False(t, diff.empty(), "table %s is in the ChangeSet with nothing changed", change.Name)

		seen++

		require.True(t, slices.Equal(diff.inserted, sortedEntities(change.Inserted)),
			"%s inserted: want %v, got %v", change.Name, diff.inserted, sortedEntities(change.Inserted))
		require.True(t, slices.Equal(diff.updated, sortedEntities(change.Updated)),
			"%s updated: want %v, got %v", change.Name, diff.updated, sortedEntities(change.Updated))
		require.True(t, slices.Equal(diff.deleted, sorted(change.Deleted)),
			"%s deleted: want %v, got %v", change.Name, diff.deleted, sorted(change.Deleted))
		require.True(t, slices.Equal(diff.urgent, sorted(change.Urgent)),
			"%s urgent: want %v, got %v", change.Name, diff.urgent, sorted(change.Urgent))

		for _, row := range slices.Concat(change.Inserted, change.Updated) {
			if change.Name == "fz.fzA" {
				require.Equal(t, after.a.rows[row.Entity].v, (*fzA)(row.Ptr).V, "changed fzA row %s", row.Entity)
			} else {
				require.True(
					t,
					after.b.rows[row.Entity].equal(modelB(*(*fzB)(row.Ptr))),
					"changed fzB row %s",
					row.Entity,
				)
			}
		}
	}

	for _, diff := range want {
		if !diff.empty() {
			seen--
		}
	}

	require.Zero(t, seen, "a changed table is missing from the ChangeSet")
}

// checkOutboxChanges compares what a ChangeSet says was posted and acknowledged with the model:
// the tick's posts in posting order, numbered from 0 with no gap, each with its destination, type
// and body, and the IDs of the messages that left the outboxes.
func checkOutboxChanges(t *testing.T, cs cardinal.ChangeSet, before, after *fzModel) {
	t.Helper()

	posted := postedBy(after, cs.Tick)
	require.Len(t, cs.Outbox, len(posted), "posted: the model has %v", posted)

	for i, want := range posted {
		got := cs.Outbox[i]
		require.Equal(t, cardinal.OutboxID{Tick: cs.Tick, Seq: uint32(i)}, got.ID, "posted message %d", i)
		require.Equal(t, want.id, got.ID)
		require.Equal(t, want.to, got.To, "posted message %s", want.id)
		require.Equal(t, cardinal.KindOutbox, got.Entry.Kind)
		require.True(t, slices.ContainsFunc(after.outbox[slices.Index(fzOutboxNames[:], got.Entry.Name)],
			func(p mPost) bool { return p.id == got.ID }), "posted message %s is of the wrong type", want.id)
		requireBody(t, got, want)
	}

	acked := ackedBetween(before, after)
	require.True(t, slices.Equal(acked, cs.OutboxAcked), "acknowledged: want %v, got %v", acked, cs.OutboxAcked)
}

func checkQueueChanges(t *testing.T, cs cardinal.ChangeSet, before, after *fzModel, commit fzCommit) {
	t.Helper()

	reported := map[string]cardinal.QueueChange{}
	for _, change := range cs.Queues {
		reported[change.Name] = change
	}

	require.Len(t, cs.Queues, len(reported), "a queue is in the ChangeSet twice")

	for i, name := range fzQueueNames {
		// A reset empties the run's queue and leaves the shard's alone.
		diff := diffQueue(before.queues[i], after.queues[i], commit.taken[i], commit.reset && i == 0)
		change, found := reported[name]

		require.Equal(t, diff.popped > 0 || len(diff.pushed) > 0, found,
			"queue %s: the model has %d popped and %v pushed", name, diff.popped, diff.pushed)

		if !found {
			continue
		}

		require.Equal(t, diff.popped, change.Popped, "queue %s popped", name)
		require.Equal(t, len(diff.pushed), change.Pushed, "queue %s pushed", name)

		for j, want := range diff.pushed {
			got := (*fzJob)(change.At(j)).V
			if i == 1 {
				got = (*fzShardJob)(change.At(j)).V
			}

			require.Equal(t, want, got, "queue %s pushed item %d", name, j)
		}
	}
}

// FuzzShardVsModel checks the shard against the reference model in model_test.go. The fuzz input
// is decoded into a starting population and a run of ticks. A tick is made of operations: spawn
// under one of three owners, spawn as a child, destroy with the whole subtree, set, write through
// a Mut pointer (taken before Each, inside a command, or in an earlier command), delete, signal,
// emit, singleton writes, urgent marks, queue pushes, queue drains that take none, some or all of
// what is queued, posts to two outboxes, and a reset of the run. They run before Each, inside
// commands that are accepted, rejected, fail internally or are never reached, after Each, and in a
// second command system. Any of them may panic. A tick may also carry acknowledgements: of a
// message an outbox holds, of one already acknowledged, of one the same tick posts, of one that
// never existed, and from a sender that is not the host. Inputs go in by value and as pointers.
// Between ticks the state is edited from outside.
//
// An input whose first byte has bits 4 and 5 clear uses the outbox operations; any other decodes
// exactly as it did before they existed, so the inputs recorded in testdata keep their meaning.
// One whose first byte has bit 7 set and bit 6 clear also draws Write.Update operations (see
// updateMode); a first byte such as 0x80 selects both.
//
// After every tick it requires that:
//   - the state equals the model: entity slots with parents and spawn numbers, free-list order,
//     rows in dense order, singletons, queues, outboxes with every message's ID and destination,
//     and the children and owner lists;
//   - the ChangeSet equals the model's diff across the tick, a reset tick's included: what it
//     lists as posted is the tick's posts numbered from 0 with no gap, and what it lists as
//     acknowledged is what left the outboxes;
//   - a second shard fed the same inputs has the same digest;
//   - the incremental digest equals one computed from scratch;
//   - every reply is the one the model expects;
//   - a rejected or unreached command leaves no trace, and an aborted tick leaves the state, the
//     tick number and the digest as they were: neither posts a message, uses up an ID or
//     acknowledges anything;
//   - a reset leaves what a new shard holds plus the PerShard state and the outboxes, and the next
//     tick starts with the Init system.
//
// Inside the tick, after every operation, the system checks what it reads against the model: the
// row, the tables' lengths and iteration order, the entity's parent, children and owner, the rows
// of its children and of its parent's children through Of, everything its owner owns, and the rows
// Removed yields with the values they last held.
func FuzzShardVsModel(f *testing.F) {
	for _, seed := range fuzzSeeds() {
		f.Add(seed)
	}

	for _, seed := range fuzzOutboxSeeds() {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		runShardVsModel(t, data)
	})
}

// fuzzSeeds returns a fixed set of pseudo-random inputs, so a plain go test already covers a
// broad mix of operations.
func fuzzSeeds() [][]byte {
	rng := rand.New(rand.NewPCG(1, 2))
	seeds := make([][]byte, 48)

	for i := range seeds {
		seed := make([]byte, 64+rng.IntN(448))
		for j := range seed {
			seed[j] = byte(rng.Uint32())
		}

		seeds[i] = seed
	}

	return seeds
}

// TestShardVsModelRandom runs the fuzz harness over more pseudo-random inputs than the seed corpus
// holds.
func TestShardVsModelRandom(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(7, 11))
	rounds := 400

	if testing.Short() {
		rounds = 40
	}

	for range rounds {
		data := make([]byte, 32+rng.IntN(480))
		for j := range data {
			data[j] = byte(rng.Uint32())
		}

		runShardVsModel(t, data)
	}
}

// TestShardVsModelScopedUpdate runs the fuzz harness over pseudo-random inputs in update mode:
// Write.Update among the operations, inside commands that are accepted, rejected or panic, beside
// Mut pointers held across commands, in the second command system, and nested.
func TestShardVsModelScopedUpdate(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(13, 17))
	rounds := 400

	if testing.Short() {
		rounds = 40
	}

	for range rounds {
		data := make([]byte, 32+rng.IntN(480))
		for j := range data {
			data[j] = byte(rng.Uint32())
		}

		data[0] = data[0]&^0xc0 | 0x80

		runShardVsModel(t, data)
	}
}

// fuzzOutboxSeeds returns pseudo-random inputs that all use the outbox operations: see outboxMode.
func fuzzOutboxSeeds() [][]byte {
	rng := rand.New(rand.NewPCG(3, 5))
	seeds := make([][]byte, 32)

	for i := range seeds {
		seeds[i] = outboxInput(rng, 64+rng.IntN(448))
	}

	return seeds
}

// outboxInput returns n pseudo-random bytes whose first puts the input in outbox mode.
func outboxInput(rng *rand.Rand, n int) []byte {
	data := make([]byte, n)
	for j := range data {
		data[j] = byte(rng.Uint32())
	}

	data[0] &^= 0x30

	return data
}

// TestShardVsModelOutbox runs the fuzz harness over pseudo-random inputs that all post and
// acknowledge. One input in four of TestShardVsModelRandom does; here every one does.
func TestShardVsModelOutbox(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(13, 17))
	rounds := 400

	if testing.Short() {
		rounds = 40
	}

	for range rounds {
		runShardVsModel(t, outboxInput(rng, 32+rng.IntN(480)))
	}
}
