package worldtest_test

import (
	"fmt"
	"math"
	"runtime"
	"testing"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type htScore struct{ Points int32 }

type htTally struct {
	Ticks int
	Total int32
}

type htAdd struct {
	Target world.Entity
	Points int32
}

type htBonus struct{ Points int32 }

type htScored struct {
	Who    world.Entity
	Points int32
}

type htNote struct{ Total int32 }

// htAddSystem handles the htAdd command.
type htAddSystem struct {
	Cmds   world.Cmds[htAdd]
	Scores world.Write[htScore]
	Out    world.Emit[htScored]
}

func (s htAddSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[htAdd]) error {
		if !s.Scores.Update(c.Body.Target, func(score *htScore) { score.Points += c.Body.Points }) {
			return world.Reject("no score to add to")
		}

		s.Out.Send(htScored{Who: c.Body.Target, Points: c.Body.Points})

		return nil
	})
}

// htBonusSystem adds every bonus the host injected to every score, and tells the tally system.
type htBonusSystem struct {
	In     world.Recv[htBonus]
	Scores world.Write[htScore]
	Notes  world.Send[htNote]
}

func (s htBonusSystem) Run(world.Tick) {
	var total int32

	for bonus := range s.In.All() {
		for e := range s.Scores.All() {
			s.Scores.Mut(e).Points += bonus.Points
			total += bonus.Points
		}
	}

	s.Notes.Send(htNote{Total: total})
}

type htTallySystem struct {
	Notes world.Recv[htNote]
	Tally world.WriteSingleton[htTally]
}

func (s htTallySystem) Run(world.Tick) {
	tally := s.Tally.Mut()
	tally.Ticks++

	for note := range s.Notes.All() {
		tally.Total += note.Total
	}
}

func htModule() world.ModuleDef {
	return world.Module("ht",
		world.Component[htScore](world.Public),
		world.Singleton[htTally](),
		world.Command[htAdd](),
		world.Signal[htBonus](world.External),
		world.Signal[htNote](),
		world.Event[htScored](),
		world.System(htAddSystem{}),
		world.System(htBonusSystem{}),
		world.System(htTallySystem{}),
	)
}

// fatalRecorder is a [testing.TB] that records Fatalf instead of failing, so a test can check that
// the harness would have failed.
type fatalRecorder struct {
	testing.TB

	message string
}

type fatalSignal struct{}

func (r *fatalRecorder) Helper() {}

func (r *fatalRecorder) Fatalf(format string, args ...any) {
	r.message = fmt.Sprintf(format, args...)

	panic(fatalSignal{})
}

// fatalMessage runs f with a recording [testing.TB] and returns what f passed to Fatalf, or "".
func fatalMessage(t *testing.T, f func(tb testing.TB)) string {
	t.Helper()

	rec := &fatalRecorder{TB: t}

	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(fatalSignal); !ok {
					panic(r)
				}
			}
		}()

		f(rec)
	}()

	return rec.message
}

func TestSendAndTick(t *testing.T) {
	t.Parallel()
	w := worldtest.New(t, htModule())
	lee := w.Player("lee")
	target := w.Spawn(lee, htScore{})
	before := w.TickNum()
	queued := w.Send(lee, htAdd{Target: target, Points: 3})

	err := w.SendAndTick(lee, htAdd{})
	require.True(t, world.IsRejection(err))
	require.NoError(t, queued.Err())
	require.Equal(t, before+1, w.TickNum())
	require.Equal(t, []htScored{{Who: target, Points: 3}}, worldtest.Events[htScored](w))

	require.NoError(t, w.SendAndTick(lee, &htAdd{Target: target, Points: 2}))
	require.Equal(t, before+2, w.TickNum())
	row, ok := worldtest.Get[htScore](w, target)
	require.True(t, ok)
	require.Equal(t, htScore{Points: 5}, row)
}

func TestWorldReadsAndWrites(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, htModule())
	alice := w.Player("alice")
	assert.Equal(t, world.PlayerIdentity("alice"), alice)

	a := w.Spawn(alice, htScore{Points: 1})
	b := w.Spawn(alice)

	assert.True(t, w.Alive(a))
	assert.True(t, worldtest.Has[htScore](w, a))
	assert.False(t, worldtest.Has[htScore](w, b))

	worldtest.Set(w, b, htScore{Points: 5})
	got, ok := worldtest.Get[htScore](w, b)
	require.True(t, ok)
	assert.Equal(t, htScore{Points: 5}, got)

	worldtest.Delete[htScore](w, b)
	_, ok = worldtest.Get[htScore](w, b)
	assert.False(t, ok)

	worldtest.SetSingleton(w, htTally{Ticks: 10})
	assert.Equal(t, 10, worldtest.GetSingleton[htTally](w).Ticks)

	assert.Equal(t, world.TickNum(0), w.TickNum())
	w.TickN(3)
	assert.Equal(t, world.TickNum(3), w.TickNum())
	assert.Equal(t, 13, worldtest.GetSingleton[htTally](w).Ticks)

	// A command, its reply, its event and its ChangeSet.
	ok1 := w.Send(alice, htAdd{Target: a, Points: 4})
	bad := w.Send(alice, htAdd{Target: b, Points: 4})
	w.Tick()

	require.NoError(t, ok1.Err())
	require.True(t, world.IsRejection(bad.Err()))
	assert.Equal(t, []htScored{{Who: a, Points: 4}}, worldtest.Events[htScored](w))
	require.Len(t, w.Changes().Tables, 1)
	assert.Equal(t, "ht.htScore", w.Changes().Tables[0].Name)

	w.Tick()
	assert.Empty(t, worldtest.Events[htScored](w), "events belong to the tick that emitted them")

	w.Destroy(a)
	assert.False(t, w.Alive(a))
	assert.False(t, worldtest.Has[htScore](w, a))

	// TickErr hands back the tick's result.
	res, err := w.TickErr()
	require.NoError(t, err)
	assert.Equal(t, w.TickNum(), res.Tick)
}

func TestSendSignalAndSignals(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, htModule())
	a := w.Spawn("p:a", htScore{Points: 1})
	b := w.Spawn("p:b", htScore{Points: 2})

	worldtest.SendSignal(w, htBonus{Points: 10})
	w.Tick()

	gotA, _ := worldtest.Get[htScore](w, a)
	gotB, _ := worldtest.Get[htScore](w, b)

	assert.Equal(t, int32(11), gotA.Points)
	assert.Equal(t, int32(12), gotB.Points)
	assert.Equal(t, []htNote{{Total: 20}}, worldtest.Signals[htNote](w))
	assert.Equal(t, int32(20), worldtest.GetSingleton[htTally](w).Total)

	// A whole tick takes only an External signal: the sender of any other runs in it.
	msg := fatalMessage(t, func(tb testing.TB) {
		tb.Helper()

		whole := worldtest.New(tb, htModule())
		worldtest.SendSignal(whole, htNote{})
		whole.Tick()
	})
	assert.Contains(t, msg, "worldtest.SendSignal(worldtest_test.htNote)")

	// What is not a signal at all cannot be queued as one.
	msg = fatalMessage(t, func(tb testing.TB) {
		tb.Helper()

		worldtest.SendSignal(worldtest.New(tb, htModule()), htScore{})
	})
	assert.Contains(t, msg, "not a declared signal")

	msg = fatalMessage(t, func(tb testing.TB) {
		tb.Helper()

		worldtest.New(tb, htModule()).Send("p:a", htNote{})
	})
	assert.NotEmpty(t, msg, "Send takes registered commands only")
}

// TestResultErrBeforeItsTick: a Result has no reply until its command's tick has run. Asking
// earlier fails the test: a nil error there would read as "the command succeeded" in a test that
// forgot to tick.
func TestResultErrBeforeItsTick(t *testing.T) {
	t.Parallel()

	msg := fatalMessage(t, func(tb testing.TB) {
		tb.Helper()

		w := worldtest.New(tb, htModule())
		res := w.Send("p:a", htAdd{Points: 1})

		_ = res.Err()
	})
	assert.Contains(t, msg, "before the command's tick has run")

	// Once the tick has run the reply is there, for a command that failed and for one that did not.
	w := worldtest.New(t, htModule())
	a := w.Spawn("p:a", htScore{})
	rejected := w.Send("p:a", htAdd{Points: 1})
	accepted := w.Send("p:a", htAdd{Target: a, Points: 1})

	w.Tick()

	require.True(t, world.IsRejection(rejected.Err()))
	require.NoError(t, accepted.Err())

	// The next command's Result is its own: the tick above did not settle it.
	msg = fatalMessage(t, func(tb testing.TB) {
		tb.Helper()

		later := worldtest.New(tb, htModule())
		later.Tick()

		res := later.Send("p:a", htAdd{Points: 1})

		_ = res.Err()
	})
	assert.Contains(t, msg, "before the command's tick has run")
}

// htReading is an event that holds a float and a List.
type htReading struct {
	Value float64
	Trail world.List[float64]
}

// htSensorSystem emits a reading whose value is not a number, as a division of zero by zero is.
type htSensorSystem struct {
	Out world.Emit[htReading]
}

func (s htSensorSystem) Run(tick world.Tick) {
	s.Out.Send(htReading{Value: math.NaN(), Trail: world.ListOf(math.NaN(), float64(tick.Number))})
}

// TestTwinCheckComparesEventsAsValues: the twin check compares events the way the world compares
// state, so an event that holds a NaN is the same event on both worlds. Compared with ==, as
// [reflect.DeepEqual] does, no NaN equals another and every such tick would fail the check.
func TestTwinCheckComparesEventsAsValues(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, world.Module("sensor",
		world.Event[htReading](),
		world.System(htSensorSystem{}),
	))

	w.TickN(3)

	readings := worldtest.Events[htReading](w)
	require.Len(t, readings, 1)
	assert.True(t, math.IsNaN(readings[0].Value))
	assert.Equal(t, 2, readings[0].Trail.Len())
}

// TestRunSystem: one system runs, against prepared state, with the inputs queued for it.
func TestRunSystem(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, htModule())
	a := w.Spawn("p:a", htScore{Points: 1})

	// htBonusSystem alone: it applies the bonus and sends its note, and the tally system, which
	// would have counted the tick, does not run.
	worldtest.SendSignal(w, htBonus{Points: 3})
	worldtest.RunSystem[htBonusSystem](w)

	got, _ := worldtest.Get[htScore](w, a)
	assert.Equal(t, int32(4), got.Points)
	assert.Equal(t, []htNote{{Total: 3}}, worldtest.Signals[htNote](w))
	assert.Zero(t, worldtest.GetSingleton[htTally](w).Ticks)
	assert.Equal(t, world.TickNum(1), w.TickNum(), "RunSystem is a tick")

	// A command system alone: its command is handled; one for another system would not be.
	res := w.Send("p:a", htAdd{Target: a, Points: 6})
	worldtest.RunSystem[htAddSystem](w)
	require.NoError(t, res.Err())

	got, _ = worldtest.Get[htScore](w, a)
	assert.Equal(t, int32(10), got.Points)
	assert.Equal(t, []htScored{{Who: a, Points: 6}}, worldtest.Events[htScored](w))

	unhandled := w.Send("p:a", htAdd{Target: a, Points: 1})
	worldtest.RunSystem[htTallySystem](w)
	require.ErrorIs(t, unhandled.Err(), world.ErrUnhandled)
	assert.Equal(t, 1, worldtest.GetSingleton[htTally](w).Ticks)

	// A system that receives a signal which is not External can be fed one, in place of the
	// system that would have sent it.
	worldtest.SendSignal(w, htNote{Total: 5})
	worldtest.SendSignal(w, htNote{Total: 2})
	worldtest.RunSystem[htTallySystem](w)

	tally := worldtest.GetSingleton[htTally](w)
	assert.Equal(t, int32(7), tally.Total)
	assert.Equal(t, 2, tally.Ticks)

	msg := fatalMessage(t, func(tb testing.TB) {
		tb.Helper()

		worldtest.RunSystem[htLeakySystem](worldtest.New(tb, htModule()))
	})
	assert.Contains(t, msg, "no such system")
}

func TestCheckpointRestore(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, htModule())
	a := w.Spawn("p:a", htScore{Points: 1})
	w.TickN(2)

	snap := w.Checkpoint()
	digest := w.Digest()

	replay := func() uint64 {
		w.Send("p:a", htAdd{Target: a, Points: 5})
		worldtest.SendSignal(w, htBonus{Points: 1})
		w.Tick()
		w.Destroy(a)
		w.Tick()

		return w.Digest()
	}

	first := replay()

	assert.False(t, w.Alive(a))

	w.Restore(snap)
	assert.Equal(t, digest, w.Digest())
	assert.Equal(t, world.TickNum(2), w.TickNum())
	assert.True(t, w.Alive(a))

	got, _ := worldtest.Get[htScore](w, a)
	assert.Equal(t, htScore{Points: 1}, got)

	// The same inputs from the same snapshot end in the same state. The shadow world was put back
	// too: otherwise the next tick's determinism check would fail.
	assert.Equal(t, first, replay())
}

// htHidden is state a system keeps outside the world: the bug the harness exists to catch.
var htHidden int

type htLeakySystem struct {
	Tally world.WriteSingleton[htTally]
}

func (s htLeakySystem) Run(world.Tick) {
	htHidden++
	s.Tally.Mut().Ticks = htHidden
}

func htLeakyModule() world.ModuleDef {
	return world.Module("leaky", world.Singleton[htTally](), world.System(htLeakySystem{}))
}

// TestHarnessCatchesHiddenState: every world runs its ticks on a second world too. A system that
// depends on anything but its inputs and the world's state makes the two disagree, and the test
// fails at that tick.
func TestHarnessCatchesHiddenState(t *testing.T) {
	msg := fatalMessage(t, func(tb testing.TB) {
		tb.Helper()

		worldtest.New(tb, htLeakyModule()).Tick()
	})
	assert.Contains(t, msg, "determinism check failed at tick 1")

	// With the shadow off the same world runs.
	msg = fatalMessage(t, func(tb testing.TB) {
		tb.Helper()

		w := worldtest.New(tb, htLeakyModule())
		w.DisableShadow()
		w.TickN(3)
	})
	assert.Empty(t, msg)

	// RequireDeterministic compares two whole runs, shadow or not.
	leaky := func(tb testing.TB) func() *worldtest.Harness {
		tb.Helper()

		return func() *worldtest.Harness {
			w := worldtest.New(tb, htLeakyModule())
			w.DisableShadow()

			return w
		}
	}

	msg = fatalMessage(t, func(tb testing.TB) {
		tb.Helper()

		worldtest.RequireDeterministic(tb, 3, leaky(tb), nil)
	})
	assert.Contains(t, msg, "RequireDeterministic")
	assert.Contains(t, msg, "differ at tick 1")
}

func TestRequireDeterministic(t *testing.T) {
	t.Parallel()

	var target world.Entity

	build := func() *worldtest.Harness {
		w := worldtest.NewWithOptions(t, world.Options{TickRate: 30}, htModule())
		target = w.Spawn("p:a", htScore{Points: 1})
		w.Spawn("p:b", htScore{Points: 2})

		return w
	}

	steps := 0

	worldtest.RequireDeterministic(t, 20, build, func(w *worldtest.Harness, tick int) {
		steps++

		w.Send("p:a", htAdd{Target: target, Points: int32(tick)})

		if tick%3 == 0 {
			worldtest.SendSignal(w, htBonus{Points: 2})
		}
	})

	assert.Equal(t, 40, steps, "step runs once per world per tick")
}

type htItem struct{ Name string }

type htOrder struct{ Item string }

type htTake struct{ Bag world.Entity }

// htPacker takes one queued order per command and puts it in the bag as a child entity.
type htPacker struct {
	Cmds   world.Cmds[htTake]
	Orders world.Drain[htOrder]
	Items  world.Write[htItem]
	World  world.Entities
}

func (s htPacker) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[htTake]) error {
		for order := range s.Orders.All() {
			s.Items.Set(s.World.SpawnChild(c.Body.Bag), htItem{Name: order.Item})
			return nil
		}

		return world.Reject("nothing ordered")
	})
}

// TestChildrenAndQueues: the harness seeds children and queued items, on both of its worlds, and
// reads them back.
func TestChildrenAndQueues(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, world.Module("ht",
		world.Component[htItem](),
		world.Queue[htOrder](),
		world.Command[htTake](),
		world.System(htPacker{}),
	))

	alice := w.Player("alice")
	bag := w.Spawn(alice)
	sword := w.SpawnChild(bag, htItem{Name: "sword"})

	assert.Equal(t, bag, w.Parent(sword))
	assert.Equal(t, []world.Entity{sword}, w.Children(bag))
	assert.Equal(t, []world.Entity{bag, sword}, w.OwnedBy(alice))

	worldtest.PushQueue(w, htOrder{Item: "shield"})
	worldtest.PushQueue(w, htOrder{Item: "potion"})
	assert.Equal(t, []htOrder{{Item: "shield"}, {Item: "potion"}}, worldtest.QueueItems[htOrder](w))

	// A command may be sent as a pointer.
	first := w.Send(alice, htTake{Bag: bag})
	second := w.Send(alice, &htTake{Bag: bag})
	third := w.Send(alice, htTake{Bag: bag})

	w.Tick()

	require.NoError(t, first.Err())
	require.NoError(t, second.Err())
	assert.True(t, world.IsRejection(third.Err()))
	assert.Empty(t, worldtest.QueueItems[htOrder](w))

	children := w.Children(bag)
	require.Len(t, children, 3)

	potion, _ := worldtest.Get[htItem](w, children[2])
	assert.Equal(t, "potion", potion.Name)

	w.Destroy(bag)
	assert.False(t, w.Alive(children[2]))
	assert.Empty(t, w.OwnedBy(alice))
}

type htLetter struct{ Text string }

type htWrite struct{ Text string }

// htScribe posts a letter for every htWrite command, to the world the command came from.
type htScribe struct {
	Writes  world.Cmds[htWrite]
	Letters world.Post[htLetter]
}

func (s htScribe) Run(world.Tick) {
	s.Writes.Each(func(c world.Cmd[htWrite]) error {
		from, ok := c.Sender.Address()
		if !ok || c.Body.Text == "" {
			return world.Reject("nothing to write, or no one to write to")
		}

		s.Letters.To(from, htLetter{Text: c.Body.Text})

		return nil
	})
}

// TestPostedOutboxAndAck: a test sends a command as another world, reads what the tick posted
// with Posted and what is still owed with Outbox, and acknowledges a message with Ack. The second
// world checks every posted message on the way.
func TestPostedOutboxAndAck(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, world.Module("ht",
		world.Outbox[htLetter](),
		world.Command[htWrite](world.From(world.Shards)),
		world.System(htScribe{}),
	))

	lobby := world.ShardAddress("game", "lobby")

	first := w.Send(lobby.Identity(), htWrite{Text: "one"})
	empty := w.Send(lobby.Identity(), htWrite{})
	second := w.Send(lobby.Identity(), htWrite{Text: "two"})
	w.Tick()

	require.NoError(t, first.Err())
	require.True(t, world.IsRejection(empty.Err()))
	require.NoError(t, second.Err())

	one := world.Posted[htLetter]{ID: world.OutboxID{Tick: 1, Seq: 0}, To: lobby, Body: htLetter{Text: "one"}}
	two := world.Posted[htLetter]{ID: world.OutboxID{Tick: 1, Seq: 1}, To: lobby, Body: htLetter{Text: "two"}}

	assert.Equal(t, []world.Posted[htLetter]{one, two}, worldtest.Posted[htLetter](w))
	assert.Equal(t, []world.Posted[htLetter]{one, two}, worldtest.Outbox[htLetter](w))

	w.Ack(one.ID)
	w.Tick()

	assert.Empty(t, worldtest.Posted[htLetter](w), "the tick posted nothing")
	assert.Equal(t, []world.Posted[htLetter]{two}, worldtest.Outbox[htLetter](w))
	assert.Equal(t, []world.OutboxID{one.ID}, w.Changes().OutboxAcked)

	// A snapshot holds the outbox too.
	snap := w.Checkpoint()

	w.Ack(two.ID)
	w.Tick()
	assert.Empty(t, worldtest.Outbox[htLetter](w))

	w.Restore(snap)
	assert.Equal(t, []world.Posted[htLetter]{two}, worldtest.Outbox[htLetter](w))
}

func TestHarnessInspectionDoesNotChangeEitherWorld(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, htModule())
	id := h.Player("inspect")
	e := h.Spawn(id, htScore{Points: 12})
	assert.Equal(t, id, h.Owner(e))

	schema := h.Schema()
	require.NotEmpty(t, schema)
	schema[0].Name = "modified"
	assert.NotEqual(t, "modified", h.Schema()[0].Name)

	schedule := h.Schedule()
	require.NotEmpty(t, schedule)
	schedule[0].Name = "modified"
	assert.NotEqual(t, "modified", h.Schedule()[0].Name)

	h.Tick()
	score, ok := worldtest.Get[htScore](h, e)
	require.True(t, ok)
	assert.Equal(t, int32(12), score.Points)
}

type tickCounter struct{ ticks int }

func (*tickCounter) TickBegin(world.TickNum)                    {}
func (*tickCounter) SystemBegin(int, bool)                      {}
func (*tickCounter) SystemEnd(int, bool)                        {}
func (*tickCounter) CommitBegin()                               {}
func (*tickCounter) CommitEnd()                                 {}
func (c *tickCounter) TickEnd(world.TickNum, world.TickOutcome) { c.ticks++ }

func TestShadowDoesNotReportAnotherTick(t *testing.T) {
	t.Parallel()

	counter := &tickCounter{}
	w := worldtest.NewWithOptions(t, world.Options{Observer: counter}, world.Module("test"))
	w.Tick()
	assert.Equal(t, 1, counter.ticks)
}

type cleanupResource struct {
	invalidations *int
}

func (r *cleanupResource) Invalidate() { *r.invalidations++ }

func (*cleanupResource) Built() bool { return true }

func TestHarnessCleanupInvalidatesResources(t *testing.T) {
	invalidations := 0

	var keep *worldtest.Harness

	t.Run("cleanup runs for primary and disabled shadow", func(t *testing.T) {
		w := worldtest.New(t, world.Module("res",
			world.Resource(func() *cleanupResource {
				return &cleanupResource{invalidations: &invalidations}
			}),
		))
		keep = w
		w.DisableShadow()
		assert.Equal(t, 1, invalidations, "DisableShadow must invalidate shadow immediately")
	})

	runtime.KeepAlive(keep)
	assert.Equal(t, 2, invalidations, "t.Cleanup must invalidate primary without re-invalidating disabled shadow")
}

type pinComp struct{ A, B, C, D uint64 }

func TestHarnessNotPinnedAcrossGC(t *testing.T) {
	const count = 300

	makeAndDiscard := func() weak.Pointer[worldtest.Harness] {
		w := worldtest.New(t, world.Module("pin", world.Component[pinComp]()))
		for range 2000 {
			w.Spawn("p:a", pinComp{})
		}

		w.Tick()

		return weak.Make(w)
	}

	var before, after runtime.MemStats

	runtime.GC()
	runtime.ReadMemStats(&before)

	ptrs := make([]weak.Pointer[worldtest.Harness], 0, count)
	for range count {
		ptrs = append(ptrs, makeAndDiscard())
	}

	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)

	alive := 0

	for _, p := range ptrs {
		if p.Value() != nil {
			alive++
		}
	}

	assert.Zero(t, alive, "discarded harnesses must not be pinned by t.Cleanup across GC")

	// 300 pinned harnesses held ~149 MB; reclaimed harnesses should stay well under 32 MB above baseline.
	if after.HeapAlloc > before.HeapAlloc {
		assert.Less(t, after.HeapAlloc-before.HeapAlloc, uint64(32<<20),
			"live heap grew by %d MB after 300 discarded harnesses", (after.HeapAlloc-before.HeapAlloc)>>20)
	}
}
