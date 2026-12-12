package cardinaltest_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
)

type htScore struct{ Points int32 }

type htTally struct {
	Ticks int
	Total int32
}

type htAdd struct {
	Target cardinal.Entity
	Points int32
}

type htBonus struct{ Points int32 }

type htScored struct {
	Who    cardinal.Entity
	Points int32
}

type htNote struct{ Total int32 }

// htAddSystem handles the htAdd command.
type htAddSystem struct {
	Cmds   cardinal.Cmds[htAdd]
	Scores cardinal.Write[htScore]
	Out    cardinal.Emit[htScored]
}

func (s htAddSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[htAdd]) error {
		if !s.Scores.Update(c.Body.Target, func(score *htScore) { score.Points += c.Body.Points }) {
			return cardinal.Reject("no score to add to")
		}

		s.Out.Send(htScored{Who: c.Body.Target, Points: c.Body.Points})

		return nil
	})
}

// htBonusSystem adds every bonus the host injected to every score, and tells the tally system.
type htBonusSystem struct {
	In     cardinal.Recv[htBonus]
	Scores cardinal.Write[htScore]
	Notes  cardinal.Send[htNote]
}

func (s htBonusSystem) Run(cardinal.Tick) {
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
	Notes cardinal.Recv[htNote]
	Tally cardinal.WriteSingleton[htTally]
}

func (s htTallySystem) Run(cardinal.Tick) {
	tally := s.Tally.Mut()
	tally.Ticks++

	for note := range s.Notes.All() {
		tally.Total += note.Total
	}
}

func htModule() cardinal.ModuleDef {
	return cardinal.Module("ht",
		cardinal.Component[htScore](cardinal.Public),
		cardinal.Singleton[htTally](),
		cardinal.Command[htAdd](),
		cardinal.Signal[htBonus](cardinal.External),
		cardinal.Signal[htNote](),
		cardinal.Event[htScored](),
		cardinal.System[htAddSystem](),
		cardinal.System[htBonusSystem](),
		cardinal.System[htTallySystem](),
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

func TestWorldReadsAndWrites(t *testing.T) {
	t.Parallel()

	w := cardinaltest.New(t, htModule())
	alice := w.Player("alice")
	assert.Equal(t, cardinal.PlayerIdentity("alice"), alice)

	a := w.Spawn(alice, htScore{Points: 1})
	b := w.Spawn(alice)

	assert.True(t, w.Alive(a))
	assert.True(t, cardinaltest.Has[htScore](w, a))
	assert.False(t, cardinaltest.Has[htScore](w, b))

	cardinaltest.Set(w, b, htScore{Points: 5})
	got, ok := cardinaltest.Get[htScore](w, b)
	require.True(t, ok)
	assert.Equal(t, htScore{Points: 5}, got)

	cardinaltest.Delete[htScore](w, b)
	_, ok = cardinaltest.Get[htScore](w, b)
	assert.False(t, ok)

	cardinaltest.SetSingleton(w, htTally{Ticks: 10})
	assert.Equal(t, 10, cardinaltest.GetSingleton[htTally](w).Ticks)

	assert.Equal(t, cardinal.TickNum(0), w.TickNum())
	w.TickN(3)
	assert.Equal(t, cardinal.TickNum(3), w.TickNum())
	assert.Equal(t, 13, cardinaltest.GetSingleton[htTally](w).Ticks)
	assert.Equal(t, w.Shard().Digest(), w.Digest())

	// A command, its reply, its event and its ChangeSet.
	ok1 := w.Send(alice, htAdd{Target: a, Points: 4})
	bad := w.Send(alice, htAdd{Target: b, Points: 4})
	w.Tick()

	require.NoError(t, ok1.Err())
	require.True(t, cardinal.IsRejection(bad.Err()))
	assert.Equal(t, []htScored{{Who: a, Points: 4}}, cardinaltest.Events[htScored](w))
	require.Len(t, w.Changes().Tables, 1)
	assert.Equal(t, "ht.htScore", w.Changes().Tables[0].Name)

	w.Tick()
	assert.Empty(t, cardinaltest.Events[htScored](w), "events belong to the tick that emitted them")

	w.Destroy(a)
	assert.False(t, w.Alive(a))
	assert.False(t, cardinaltest.Has[htScore](w, a))

	// TickErr hands back the tick's result.
	res, err := w.TickErr()
	require.NoError(t, err)
	assert.Equal(t, w.TickNum(), res.Tick)
}

func TestSendSignalAndSignals(t *testing.T) {
	t.Parallel()

	w := cardinaltest.New(t, htModule())
	a := w.Spawn("p:a", htScore{Points: 1})
	b := w.Spawn("p:b", htScore{Points: 2})

	cardinaltest.SendSignal(w, htBonus{Points: 10})
	w.Tick()

	gotA, _ := cardinaltest.Get[htScore](w, a)
	gotB, _ := cardinaltest.Get[htScore](w, b)

	assert.Equal(t, int32(11), gotA.Points)
	assert.Equal(t, int32(12), gotB.Points)
	assert.Equal(t, []htNote{{Total: 20}}, cardinaltest.Signals[htNote](w))
	assert.Equal(t, int32(20), cardinaltest.GetSingleton[htTally](w).Total)

	// Only an External signal can be injected.
	msg := fatalMessage(t, func(tb testing.TB) {
		cardinaltest.SendSignal(cardinaltest.New(tb, htModule()), htNote{})
	})
	assert.Contains(t, msg, "not a signal declared External")

	msg = fatalMessage(t, func(tb testing.TB) {
		cardinaltest.New(tb, htModule()).Send("p:a", htNote{})
	})
	assert.NotEmpty(t, msg, "Send takes registered commands only")
}

// TestRunSystem: one system runs, against prepared state, with the inputs queued for it.
func TestRunSystem(t *testing.T) {
	t.Parallel()

	w := cardinaltest.New(t, htModule())
	a := w.Spawn("p:a", htScore{Points: 1})

	// htBonusSystem alone: it applies the bonus and sends its note, and the tally system, which
	// would have counted the tick, does not run.
	cardinaltest.SendSignal(w, htBonus{Points: 3})
	cardinaltest.RunSystem[htBonusSystem](w)

	got, _ := cardinaltest.Get[htScore](w, a)
	assert.Equal(t, int32(4), got.Points)
	assert.Equal(t, []htNote{{Total: 3}}, cardinaltest.Signals[htNote](w))
	assert.Zero(t, cardinaltest.GetSingleton[htTally](w).Ticks)
	assert.Equal(t, cardinal.TickNum(1), w.TickNum(), "RunSystem is a tick")

	// A command system alone: its command is handled; one for another system would not be.
	res := w.Send("p:a", htAdd{Target: a, Points: 6})
	cardinaltest.RunSystem[htAddSystem](w)
	require.NoError(t, res.Err())

	got, _ = cardinaltest.Get[htScore](w, a)
	assert.Equal(t, int32(10), got.Points)
	assert.Equal(t, []htScored{{Who: a, Points: 6}}, cardinaltest.Events[htScored](w))

	unhandled := w.Send("p:a", htAdd{Target: a, Points: 1})
	cardinaltest.RunSystem[htTallySystem](w)
	require.ErrorIs(t, unhandled.Err(), cardinal.ErrUnhandled)
	assert.Equal(t, 1, cardinaltest.GetSingleton[htTally](w).Ticks)

	msg := fatalMessage(t, func(tb testing.TB) {
		cardinaltest.RunSystem[htLeakySystem](cardinaltest.New(tb, htModule()))
	})
	assert.Contains(t, msg, "no such system")
}

func TestSnapshotRestore(t *testing.T) {
	t.Parallel()

	w := cardinaltest.New(t, htModule())
	a := w.Spawn("p:a", htScore{Points: 1})
	w.TickN(2)

	snap := w.Snapshot()
	digest := w.Digest()

	replay := func() uint64 {
		w.Send("p:a", htAdd{Target: a, Points: 5})
		cardinaltest.SendSignal(w, htBonus{Points: 1})
		w.Tick()
		w.Destroy(a)
		w.Tick()

		return w.Digest()
	}

	first := replay()

	assert.False(t, w.Alive(a))

	w.Restore(snap)
	assert.Equal(t, digest, w.Digest())
	assert.Equal(t, cardinal.TickNum(2), w.TickNum())
	assert.True(t, w.Alive(a))

	got, _ := cardinaltest.Get[htScore](w, a)
	assert.Equal(t, htScore{Points: 1}, got)

	// The same inputs from the same snapshot end in the same state. The shadow shard was put back
	// too: otherwise the next tick's determinism check would fail.
	assert.Equal(t, first, replay())
}

// htHidden is state a system keeps outside the shard: the bug the harness exists to catch.
var htHidden int

type htLeakySystem struct {
	Tally cardinal.WriteSingleton[htTally]
}

func (s htLeakySystem) Run(cardinal.Tick) {
	htHidden++
	s.Tally.Mut().Ticks = htHidden
}

func htLeakyModule() cardinal.ModuleDef {
	return cardinal.Module("leaky", cardinal.Singleton[htTally](), cardinal.System[htLeakySystem]())
}

// TestHarnessCatchesHiddenState: every world runs its ticks on a second shard too. A system that
// depends on anything but its inputs and the shard's state makes the two disagree, and the test
// fails at that tick.
func TestHarnessCatchesHiddenState(t *testing.T) {
	msg := fatalMessage(t, func(tb testing.TB) {
		cardinaltest.New(tb, htLeakyModule()).Tick()
	})
	assert.Contains(t, msg, "determinism check failed at tick 1")

	// With the shadow off the same world runs.
	msg = fatalMessage(t, func(tb testing.TB) {
		w := cardinaltest.New(tb, htLeakyModule())
		w.DisableShadow()
		w.TickN(3)
	})
	assert.Empty(t, msg)

	// RequireDeterministic compares two whole runs, shadow or not.
	leaky := func(tb testing.TB) func() *cardinaltest.World {
		return func() *cardinaltest.World {
			w := cardinaltest.New(tb, htLeakyModule())
			w.DisableShadow()

			return w
		}
	}

	msg = fatalMessage(t, func(tb testing.TB) {
		cardinaltest.RequireDeterministic(tb, 3, leaky(tb), nil)
	})
	assert.Contains(t, msg, "RequireDeterministic")
	assert.Contains(t, msg, "differ at tick 1")
}

func TestRequireDeterministic(t *testing.T) {
	t.Parallel()

	var target cardinal.Entity

	build := func() *cardinaltest.World {
		w := cardinaltest.NewWithOptions(t, cardinal.ShardOptions{TickRate: 30}, htModule())
		target = w.Spawn("p:a", htScore{Points: 1})
		w.Spawn("p:b", htScore{Points: 2})

		return w
	}

	steps := 0

	cardinaltest.RequireDeterministic(t, 20, build, func(w *cardinaltest.World, tick int) {
		steps++

		w.Send("p:a", htAdd{Target: target, Points: int32(tick)})

		if tick%3 == 0 {
			cardinaltest.SendSignal(w, htBonus{Points: 2})
		}
	})

	assert.Equal(t, 40, steps, "step runs once per world per tick")
}
