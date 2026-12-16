package world_test

import (
	"errors"
	"fmt"
	"iter"
	"slices"

	"github.com/argus-labs/world-engine/world"
)

var errFuzzInternal = errors.New("fuzz: internal failure")

// fzHandles is everything a fuzz system writes with. Both fuzz systems hold one, the first as a
// named field and the second embedded, so the binder is exercised both ways.
type fzHandles struct {
	A         world.Write[fzA]
	B         world.Write[fzB]
	GoneA     world.Removed[fzA]
	GoneB     world.Removed[fzB]
	State     world.WriteSingleton[fzState]
	Keep      world.WriteSingleton[fzKeep]
	Sig       world.Send[fzSig]
	Ev        world.Emit[fzEv]
	Jobs      world.Push[fzJob]
	ShardJobs world.Push[fzShardJob]
	Mail      world.Post[fzMail]
	Parcels   world.Post[fzParcel]
	Reset     world.Reset
	World     world.Entities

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
	Pre  world.Recv[fzPre]
	Post world.Recv[fzPost]
	Cmds world.Cmds[fzCmd]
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

func (s fzSystem) Run(world.Tick) {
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

	s.Cmds.Each(func(c world.Cmd[fzCmd]) error {
		return s.H.command(c.Body.Ops, c.Body.Outcome, locals)
	})
}

// fzSecond is a second command system that runs after the first and writes the same tables: its
// savepoints must cope with rows the first system already wrote this tick. It is also the system
// that drains both queues, before Each and inside commands.
type fzSecond struct {
	fzHandles

	Pre           world.Recv[fzPre2]
	Cmds          world.Cmds[fzCmd2]
	TakeJobs      world.Drain[fzJob]
	TakeShardJobs world.Drain[fzShardJob]
}

func (s fzSecond) Run(world.Tick) {
	locals := fzLocals{drain: s.drain}

	for pre := range s.Pre.All() {
		s.exec(pre.Ops, &locals)
	}

	s.each(&locals)
}

func (s fzSecond) each(locals *fzLocals) {
	defer swallow()

	s.Cmds.Each(func(c world.Cmd[fzCmd2]) error {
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
	A     world.Write[fzA]
	B     world.Write[fzB]
	State world.WriteSingleton[fzState]
	Keep  world.WriteSingleton[fzKeep]
	Jobs  world.Push[fzJob]
	World world.Entities

	NaNs int
}

func (s fzInit) Run(world.Tick) {
	root := s.World.Spawn(fzOwner)
	s.A.Set(root, fzA{V: fzInitA})
	s.B.Set(s.World.SpawnChild(root), bValueFor(fzInitB, s.NaNs))

	s.State.Mut().N = fzInitState
	s.Jobs.Push(fzJob{V: fzInitJob})
	s.Keep.Mut().Inits++
}

// command runs one command's script and ends the way its outcome says.
func (h *fzHandles) command(ops world.List[fzOp], outcome uint8, locals *fzLocals) error {
	h.exec(ops, locals)

	switch outcome {
	case outcomeReject:
		return world.Reject("fuzz says no")
	case outcomeError:
		return errFuzzInternal
	case outcomePanic:
		panic(fzCommandPanic)
	case outcomeSwallow:
		panic(fzSwallowed{})
	}

	return nil
}

func (h *fzHandles) exec(ops world.List[fzOp], locals *fzLocals) {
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
		if got := h.World.SpawnChild(op.E); got != world.Entity(op.W) {
			panic(fmt.Sprintf("fuzz: spawned child %s of %s, the model predicted %s", got, op.E, world.Entity(op.W)))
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
		if orderHash(slices.Values(children)) != op.V || h.World.Parent(op.E) != world.Entity(op.W) {
			panic(fmt.Sprintf("fuzz: %s has children %v and parent %s, the model has parent %s and other children",
				op.E, children, h.World.Parent(op.E), world.Entity(op.W)))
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
func keys[V any](rows iter.Seq2[world.Entity, V]) iter.Seq[world.Entity] {
	return func(yield func(world.Entity) bool) {
		for e := range rows {
			if !yield(e) {
				return
			}
		}
	}
}

// fzSink records the signals it received in a singleton, so the stream becomes checkable state.
type fzSink struct {
	In  world.Recv[fzSig]
	Log world.WriteSingleton[fzSigLog]
}

func (s fzSink) Run(world.Tick) {
	var seen world.List[int64]
	for sig := range s.In.All() {
		seen.Append(sig.V)
	}

	s.Log.Mut().Seen = seen
}

// fzQueueNames are the wire names of the two queues, by queue number.
var fzQueueNames = [fzQueues]string{"fz.fzJob", "fz.fzShardJob"}

// fzOutboxNames are the wire names of the two outboxes, by outbox number.
var fzOutboxNames = [fzOutboxes]string{"fz.fzMail", "fz.fzParcel"}

func fuzzModule() world.ModuleDef { return fuzzModuleFor(0) }

// fuzzModuleFor is the fuzz module with systems that write their NaNs in the given flavour.
func fuzzModuleFor(nans int) world.ModuleDef {
	return world.Module("fz",
		world.Component[fzA](world.Public, world.SyncEvery(3)),
		world.Component[fzB](world.Owner),
		world.Singleton[fzState](world.Public),
		world.Singleton[fzSigLog](),
		world.Singleton[fzKeep](world.PerWorld),
		world.Queue[fzJob](),
		world.Queue[fzShardJob](world.PerWorld),
		world.Outbox[fzMail](),
		world.Outbox[fzParcel](),
		world.Signal[fzPre](world.External),
		world.Signal[fzPost](world.External),
		world.Signal[fzPre2](world.External),
		world.Signal[fzSig](),
		world.Command[fzCmd](),
		world.Command[fzCmd2](),
		world.Event[fzEv](world.About(func(e fzEv) world.Entity { return e.E })),
		world.Init(fzInit{NaNs: nans}),
		world.System(fzSystem{H: fzHandles{NaNs: nans}}),
		world.System(fzSecond{NaNs: nans}),
		world.System(fzSink{}),
	)
}
