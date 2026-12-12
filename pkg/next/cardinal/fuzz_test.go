package cardinal_test

import (
	"errors"
	"fmt"
	"iter"
	"maps"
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
	A     cardinal.Write[fzA]
	B     cardinal.Write[fzB]
	State cardinal.WriteSingleton[fzState]
	Sig   cardinal.Send[fzSig]
	Ev    cardinal.Emit[fzEv]
	World cardinal.Entities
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
}

func (s fzSystem) Run(cardinal.Tick) {
	var locals fzLocals

	skipEach := false

	for pre := range s.Pre.All() {
		s.H.exec(pre.Ops, &locals)

		skipEach = skipEach || pre.SkipEach
	}

	if !skipEach {
		s.Cmds.Each(func(c cardinal.Cmd[fzCmd]) error {
			return s.H.command(c.Body.Ops, c.Body.Outcome, &locals)
		})
	}

	for post := range s.Post.All() {
		s.H.exec(post.Ops, &locals)
	}
}

// fzSecond is a second command system that runs after the first and writes the same tables: its
// savepoints must cope with rows the first system already wrote this tick.
type fzSecond struct {
	fzHandles

	Cmds cardinal.Cmds[fzCmd2]
}

func (s fzSecond) Run(cardinal.Tick) {
	var locals fzLocals

	s.Cmds.Each(func(c cardinal.Cmd[fzCmd2]) error {
		return s.command(c.Body.Ops, c.Body.Outcome, &locals)
	})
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
		panic("fuzz: command panic")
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
		if got := h.World.Spawn(fzOwner); got != op.E {
			panic(fmt.Sprintf("fuzz: spawned %s, the model predicted %s", got, op.E))
		}
	case opDestroy:
		h.World.Destroy(op.E)
	case opSetA:
		h.A.Set(op.E, fzA{V: op.V})
	case opSetB:
		h.B.Set(op.E, bValue(op.V))
	case opMutB:
		if row := h.B.Mut(op.E); row != nil {
			growB(row, op.V)
		}
	case opTakeA:
		locals.ptrs[op.P] = h.A.Mut(op.E)
	case opWriteA:
		locals.ptrs[op.P].V = op.V
	case opDeleteA:
		h.A.Delete(op.E)
	case opDeleteB:
		h.B.Delete(op.E)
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
	case opUrgentA:
		h.A.Urgent(op.E)
	case opPanic:
		panic("fuzz: op panic")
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

func fuzzModule() cardinal.ModuleDef {
	return cardinal.Module("fz",
		cardinal.Component[fzA](cardinal.Public, cardinal.SyncEvery(3)),
		cardinal.Component[fzB](cardinal.Owner),
		cardinal.Singleton[fzState](cardinal.Public),
		cardinal.Singleton[fzSigLog](),
		cardinal.Signal[fzPre](cardinal.External),
		cardinal.Signal[fzPost](cardinal.External),
		cardinal.Signal[fzSig](),
		cardinal.Command[fzCmd](),
		cardinal.Command[fzCmd2](),
		cardinal.Event[fzEv](cardinal.About(func(e fzEv) cardinal.Entity { return e.E })),
		cardinal.System[fzSystem](),
		cardinal.System[fzSecond](),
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
	abort  bool // the tick being built will panic
	// updates makes decode draw Write.Update operations too: see updateMode.
	updates bool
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

// decode reads one operation and its arguments from the fuzz bytes.
func (d *fzDriver) decode() fzOp {
	kinds := fzKinds[:]
	if d.updates {
		kinds = fzUpdateKinds
	}

	op := fzOp{Kind: kinds[int(d.r.byte())%len(kinds)]}

	switch op.Kind {
	case opSpawn, opPanic, opStateTake:
	case opTakeA:
		op.P, op.E = d.r.byte()%fzPtrSlots, d.entity()
	case opWriteA:
		op.P, op.V = d.r.byte()%fzPtrSlots, d.value()
	case opDestroy, opDeleteA, opDeleteB, opUrgentA:
		op.E = d.entity()
	case opSetA, opSetB, opMutB, opEmit, opUpdateA, opUpdateB, opUpdateNested:
		op.E, op.V = d.entity(), d.value()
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
// write through a pointer the model says is no longer good. It reports true after a panic, which
// nothing follows.
func (d *fzDriver) step(script []fzOp, op fzOp) ([]fzOp, bool) {
	if !d.apply(&op) {
		return script, false
	}

	script = append(script, op)
	if op.Kind == opPanic {
		d.abort = true
		return script, true
	}

	return append(script, d.expectations(op.E)...), false
}

func (d *fzDriver) expectations(e cardinal.Entity) []fzOp {
	m := d.m
	a, hasA := m.a.rows[e]
	b, hasB := m.b.rows[e]

	return []fzOp{
		{Kind: opExpectA, E: e, V: a.v, P: flag(hasA)},
		{Kind: opExpectB, E: e, V: int64(len(b.items)), P: flag(hasB)},
		{Kind: opExpectAlive, E: e, P: flag(m.alive(e))},
		{Kind: opExpectLen, V: int64(len(m.a.rows)), W: int64(len(m.b.rows))},
		{Kind: opExpectOrder, V: orderHash(m.a.visible()), W: orderHash(m.b.visible())},
	}
}

func flag(b bool) uint8 {
	if b {
		return 1
	}

	return 0
}

// apply runs one operation on the model. It fills in what only the model knows: the ID a spawn
// will return. It reports false for an operation the system must not run.
func (d *fzDriver) apply(op *fzOp) bool {
	m := d.m

	switch op.Kind {
	case opSpawn:
		op.E = d.note(m.spawn())
		d.known = append(d.known, op.E)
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

// applyStream handles signals, events and the singleton.
func (d *fzDriver) applyStream(op *fzOp) bool {
	m := d.m

	switch op.Kind {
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
	}

	return true
}

// fzTick is one tick's inputs with what the model expects of them.
type fzTick struct {
	inputs []cardinal.Input
	codes  []cardinal.ReplyCode
	abort  bool
}

func (t *fzTick) add(sender cardinal.Identity, body any, code cardinal.ReplyCode) {
	t.inputs = append(t.inputs, cardinal.Input{Sender: sender, Seq: uint64(len(t.inputs)), Body: body})
	t.codes = append(t.codes, code)
}

// begin starts a tick: the systems hold no pointers yet.
func (d *fzDriver) begin() {
	d.start = d.m.clone()
	d.ptrs, d.state, d.abort = [fzPtrSlots]mPtr{}, false, false
}

// command builds one command and settles what the model keeps of it: a command its system will not
// reach, or will reject, leaves the model as it was before the command.
func (d *fzDriver) command(skipEach bool, build func() (cardinal.List[fzOp], uint8)) (
	cardinal.List[fzOp], uint8, cardinal.ReplyCode,
) {
	saved, savedPtrs, savedState, savedAbort := d.m.clone(), d.ptrs, d.state, d.abort
	ops, outcome := build()

	if outcome == outcomePanic {
		d.abort = true
	}

	code := cardinal.CodeOK

	switch {
	case skipEach:
		code = cardinal.CodeUnhandled
		// The system never ran the script: the model, the pointers it would have taken and the
		// panic it would have raised all go back.
		d.m, d.ptrs, d.state, d.abort = saved, savedPtrs, savedState, savedAbort
	case outcome == outcomeReject:
		code = cardinal.CodeRejected
		// A rejection undoes the writes. The system still holds the pointers it took.
		d.m = saved
	case outcome == outcomeError:
		code = cardinal.CodeInternal
		d.m = saved
	}

	return ops, outcome, code
}

var fzPlayer = cardinal.PlayerIdentity("fz")

// tick decodes one tick from two header bytes: which inputs it has, how many commands each
// command system gets, and whether the first system will skip Each.
//
// The model runs the scripts in the order the systems will: the first system's script before
// Each, its commands, its script after Each, then the second system's commands.
func (d *fzDriver) tick() fzTick {
	header, second := d.r.byte(), d.r.byte()
	hasPre := header&1 != 0
	skipEach := hasPre && header>>6 == 3
	decoded := func() (cardinal.List[fzOp], uint8) { return d.script(), d.r.byte() % outcomes }

	var out fzTick

	d.begin()

	if hasPre {
		out.add(cardinal.HostIdentity, fzPre{Ops: d.script(), SkipEach: skipEach}, cardinal.CodeOK)
	}

	for range int(header>>1) & 3 {
		ops, outcome, code := d.command(skipEach, decoded)
		out.add(fzPlayer, fzCmd{Ops: ops, Outcome: outcome}, code)
	}

	if header&8 != 0 {
		// A command from a sender that is not a player: refused before any system sees it.
		out.add(cardinal.HostIdentity, fzCmd{Outcome: outcomePanic}, cardinal.CodeForbidden)
	}

	if header&16 != 0 {
		out.add(cardinal.HostIdentity, fzPost{Ops: d.script()}, cardinal.CodeOK)
	}

	if header&32 != 0 {
		// Bodies no module registered, and an external signal from a player.
		switch second >> 6 {
		case 0:
			out.add(fzPlayer, fzUnknown{}, cardinal.CodeUnknown)
		case 1:
			out.add(fzPlayer, nil, cardinal.CodeUnknown)
		case 2:
			out.add(fzPlayer, &fzCmd{Outcome: outcomePanic}, cardinal.CodeUnknown)
		default:
			out.add(fzPlayer, fzPre{SkipEach: true}, cardinal.CodeForbidden)
		}
	}

	// The second system starts with no pointers of its own.
	d.ptrs, d.state = [fzPtrSlots]mPtr{}, false

	for range int(second) & 3 {
		ops, outcome, code := d.command(false, decoded)
		out.add(fzPlayer, fzCmd2{Ops: ops, Outcome: outcome}, code)
	}

	out.abort = d.abort

	return out
}

// fzSpec describes a tick by hand: the first system's script before Each, its commands, its
// script after Each, and the second system's commands.
type fzSpec struct {
	pre      []fzOp
	skipEach bool
	cmds     []fzCmdSpec
	post     []fzOp
	cmds2    []fzCmdSpec
}

type fzCmdSpec struct {
	outcome uint8
	ops     []fzOp
}

// build turns a hand-written description into a tick, running the model as tick does.
func (d *fzDriver) build(spec fzSpec) fzTick {
	var out fzTick

	d.begin()

	if spec.pre != nil || spec.skipEach {
		out.add(cardinal.HostIdentity, fzPre{Ops: d.scripted(spec.pre...), SkipEach: spec.skipEach}, cardinal.CodeOK)
	}

	for _, cmd := range spec.cmds {
		ops, outcome, code := d.command(spec.skipEach, func() (cardinal.List[fzOp], uint8) {
			return d.scripted(cmd.ops...), cmd.outcome
		})
		out.add(fzPlayer, fzCmd{Ops: ops, Outcome: outcome}, code)
	}

	if spec.post != nil {
		out.add(cardinal.HostIdentity, fzPost{Ops: d.scripted(spec.post...)}, cardinal.CodeOK)
	}

	d.ptrs, d.state = [fzPtrSlots]mPtr{}, false

	for _, cmd := range spec.cmds2 {
		ops, outcome, code := d.command(false, func() (cardinal.List[fzOp], uint8) {
			return d.scripted(cmd.ops...), cmd.outcome
		})
		out.add(fzPlayer, fzCmd2{Ops: ops, Outcome: outcome}, code)
	}

	out.abort = d.abort

	return out
}

// fzHarness is two shards and the model, all fed the same inputs.
type fzHarness struct {
	first, second *cardinal.Shard
	d             *fzDriver
}

func newFzHarness(t *testing.T, data []byte) *fzHarness {
	t.Helper()

	first, err := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
	require.NoError(t, err)

	second, err := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
	require.NoError(t, err)

	return &fzHarness{
		first:  first,
		second: second,
		d:      &fzDriver{r: &fzReader{data: data}, m: newModel(), known: []cardinal.Entity{0}},
	}
}

// prefill gives both shards and the model a starting population of count entities. Some have no
// fzA row and some no fzB row, so the two tables hold their rows in different orders.
func (h *fzHarness) prefill(t *testing.T, count int) []cardinal.Entity {
	t.Helper()

	d := h.d
	spawned := make([]cardinal.Entity, 0, count)

	for i := range count {
		v := int64(i)
		want := d.m.spawn()

		for _, s := range []*cardinal.Shard{h.first, h.second} {
			var (
				e   cardinal.Entity
				err error
			)

			if i%3 == 0 {
				e, err = s.Spawn(fzOwner, bValue(v))
			} else {
				e, err = s.Spawn(fzOwner, fzA{V: v}, bValue(v))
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
		kind, e, v := d.r.byte()%4, d.entity(), d.value()

		for _, s := range []*cardinal.Shard{h.first, h.second} {
			switch kind {
			case 0:
				got, err := s.Spawn(fzOwner, fzA{V: v})
				require.NoError(t, err)

				e = got
			case 1:
				s.Destroy(e)
			case 2:
				if s.Alive(e) {
					require.NoError(t, cardinal.Set(s, e, bValue(v)))
				} else {
					require.ErrorIs(t, cardinal.Set(s, e, bValue(v)), cardinal.ErrInvalidEntity)
				}
			case 3:
				require.NoError(t, cardinal.Delete[fzA](s, e))
			}
		}

		switch kind {
		case 0:
			want := d.m.spawn()
			require.Equal(t, want, e, "setup spawn")

			d.m.setA(want, v)
			d.known = append(d.known, want)
		case 1:
			d.m.destroy(e)
		case 2:
			d.m.setB(e, modelB(bValue(v)))
		case 3:
			d.m.a.del(e)
		}

		d.m.commitSetup()
	}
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

		// An aborted tick never ran: the model goes back to where the tick started.
		d.m = d.start

		require.Equal(t, digestBefore, h.first.Digest(), "an aborted tick changed the digest")
		require.Equal(t, tickBefore, h.first.TickNum(), "an aborted tick advanced the tick number")
	} else {
		require.NoError(t, err)
		require.NoError(t, errSecond)

		urgent, evs := maps.Clone(d.m.urgent), d.m.evs
		d.m.commit()

		checkChanges(t, res, d.start, d.m, urgent, evs)
		checkReplies(t, res, step)
		require.Equal(t, tickBefore+1, res.Tick)
		require.Equal(t, res.Digest, h.first.Digest())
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

	h := newFzHarness(t, data)

	first := h.d.r.byte()
	h.d.updates = updateMode(first)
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

// checkState compares everything a shard's View exposes with the model: every entity slot, the
// free list in order, every row of both tables in dense order, and both singletons.
func checkState(t *testing.T, s *cardinal.Shard, m *fzModel) {
	t.Helper()

	view := s.View()
	require.Equal(t, len(m.slots), view.EntitySlots())

	for i, want := range m.slots {
		got := view.EntitySlot(i)
		require.Equal(t, want.gen, got.Generation, "slot %d generation", i)
		require.Equal(t, want.alive, got.Alive, "slot %d alive", i)
		require.Equal(t, want.owner, got.Owner, "slot %d owner", i)
		require.False(t, got.Retired)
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

	state, _ := cardinal.GetSingleton[fzState](s)
	require.Equal(t, m.stateN, state.N)
	require.True(t, slices.Equal(m.stateLog, slices.Collect(state.Log.Values())))

	sigLog, _ := cardinal.GetSingleton[fzSigLog](s)
	require.True(t, slices.Equal(m.sigLog, slices.Collect(sigLog.Seen.Values())),
		"signals received: want %v, got %v", m.sigLog, slices.Collect(sigLog.Seen.Values()))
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
// singletons changed, which events were emitted in what order, and which entities were spawned
// and destroyed.
func checkChanges(
	t *testing.T, res cardinal.TickResult, before, after *fzModel, urgent map[cardinal.Entity]bool, evs []fzEv,
) {
	t.Helper()

	cs := res.Changes
	require.Equal(t, res.Tick, cs.Tick)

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

	var wantSingletons []string
	if before.stateN != after.stateN || !slices.Equal(before.stateLog, after.stateLog) {
		wantSingletons = append(wantSingletons, "fz.fzState")
	}

	if !slices.Equal(before.sigLog, after.sigLog) {
		wantSingletons = append(wantSingletons, "fz.fzSigLog")
	}

	var gotSingletons []string
	for _, change := range cs.Singletons {
		gotSingletons = append(gotSingletons, change.Name)
	}

	require.Equal(t, wantSingletons, gotSingletons, "changed singletons")

	require.True(t, slices.Equal(evs, cardinal.EventsOf[fzEv](cs)),
		"events: want %v, got %v", evs, cardinal.EventsOf[fzEv](cs))

	spawned, destroyed := diffAlive(before, after)
	require.True(t, slices.Equal(spawned, sorted(cs.Spawned)), "spawned: want %v, got %v", spawned, cs.Spawned)
	require.True(t, slices.Equal(destroyed, sorted(cs.Destroyed)),
		"destroyed: want %v, got %v", destroyed, cs.Destroyed)
}

// FuzzShardVsModel checks the shard against the reference model in model_test.go. The fuzz input
// is decoded into a starting population and a run of ticks. A tick is made of operations: spawn,
// destroy, set, write through a Mut pointer (taken before Each, inside a command, or in an
// earlier command), delete, signal, emit, singleton writes and urgent marks. They run before
// Each, inside commands that are accepted, rejected, fail internally or are never reached, after
// Each, and in a second command system. Any of them may panic. Between ticks the state is edited
// from outside.
//
// After every tick it requires that:
//   - the state equals the model: entity slots, free-list order, rows in dense order, singletons;
//   - the ChangeSet equals the model's diff across the tick;
//   - a second shard fed the same inputs has the same digest;
//   - the incremental digest equals one computed from scratch;
//   - every reply is the one the model expects;
//   - a rejected or unreached command leaves no trace, and an aborted tick leaves the state, the
//     tick number and the digest as they were.
//
// Inside the tick, after every operation, the system checks what it reads against the model.
func FuzzShardVsModel(f *testing.F) {
	for _, seed := range fuzzSeeds() {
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
