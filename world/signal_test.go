package world_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type sigPing struct{ N int }

type sigExt struct{ N int }

// sigTrace is a singleton the signal systems write what they saw into.
type sigTrace struct{ Lines world.List[string] }

// pingFirst receives host-injected sigExt and sends two pings.
type pingFirst struct {
	Ext   world.Recv[sigExt]
	Out   world.Send[sigPing]
	Trace world.WriteSingleton[sigTrace]
}

func (s pingFirst) Run(world.Tick) {
	s.Trace.Set(sigTrace{})

	for x := range s.Ext.All() {
		s.Trace.Mut().Lines.Append(fmt.Sprintf("first ext %d", x.N))
	}

	s.Out.Send(sigPing{N: 1})
	s.Out.Send(sigPing{N: 2})
}

// pingMiddle receives pings and sends one more of the same type.
type pingMiddle struct {
	In    world.Recv[sigPing]
	Out   world.Send[sigPing]
	Trace world.WriteSingleton[sigTrace]
}

func (s pingMiddle) Run(world.Tick) {
	record := func(when string) {
		for p := range s.In.All() {
			s.Trace.Mut().Lines.Append(fmt.Sprintf("middle %s %d", when, p.N))
		}
	}

	record("before")
	s.Out.Send(sigPing{N: 3})
	record("after")

	if s.In.Len() != 2 {
		panic("a system saw its own send")
	}
}

type pingLast struct {
	In    world.Recv[sigPing]
	Trace world.WriteSingleton[sigTrace]
}

func (s pingLast) Run(world.Tick) {
	for p := range s.In.All() {
		s.Trace.Mut().Lines.Append(fmt.Sprintf("last %d", p.N))
	}
}

func pingModule() world.ModuleDef {
	return world.Module("sig",
		world.Singleton[sigTrace](),
		world.Signal[sigPing](),
		world.Signal[sigExt](world.External),
		world.System(pingFirst{}),
		world.System(pingMiddle{}),
		world.System(pingLast{}),
	)
}

func traceLines(w *worldtest.Harness) []string {
	return slices.Collect(worldtest.GetSingleton[sigTrace](w).Lines.Values())
}

// TestSignalOrdering: a signal reaches the systems scheduled after its sender, once the sender
// has returned; a system never sees its own sends; the stream is in schedule order, then send
// order; and nothing crosses a tick.
func TestSignalOrdering(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, pingModule())
	w.Tick()

	assert.Equal(t, []string{
		"middle before 1", "middle before 2",
		"middle after 1", "middle after 2", // its own ping 3 is not there
		"last 1", "last 2", "last 3",
	}, traceLines(w))
	assert.Equal(t, []sigPing{{N: 1}, {N: 2}, {N: 3}}, worldtest.Signals[sigPing](w))

	// The same again next tick: nothing was carried over.
	w.Tick()
	assert.Len(t, traceLines(w), 7)

	// A host-injected signal is there from the start of the tick, for that tick only.
	worldtest.SendSignal(w, sigExt{N: 9})
	worldtest.SendSignal(w, sigExt{N: 8})
	w.Tick()
	assert.Equal(t, []string{"first ext 9", "first ext 8"}, traceLines(w)[:2])
	assert.Len(t, traceLines(w), 9)

	w.Tick()
	assert.Len(t, traceLines(w), 7)
}

type lonelySender struct {
	Out world.Send[sigPing]
}

func (lonelySender) Run(world.Tick) {}

type lonelyReceiver struct {
	In world.Recv[sigPing]
}

func (lonelyReceiver) Run(world.Tick) {}

type extReceiver struct {
	In world.Recv[sigExt]
}

func (extReceiver) Run(world.Tick) {}

// selfTalker sends and receives the same signal: it cannot be its own sender or its own receiver.
type selfTalker struct {
	In  world.Recv[sigPing]
	Out world.Send[sigPing]
}

func (selfTalker) Run(world.Tick) {}

// TestSignalStartupChecks: a signal that could be lost is a startup error, not a silent drop.
func TestSignalStartupChecks(t *testing.T) {
	t.Parallel()

	build := func(parts ...world.Part) error {
		_, err := world.New(world.Module("sig", parts...))
		return err
	}

	ping := world.Signal[sigPing]()
	ext := world.Signal[sigExt](world.External)

	t.Run("sent, never received", func(t *testing.T) {
		t.Parallel()

		err := build(ping, world.System(lonelySender{}))
		require.ErrorIs(t, err, world.ErrSignalNeverRead)
		require.ErrorContains(t, err, "sig.sigPing")
		require.ErrorContains(t, err, "sig.lonelySender")
	})

	t.Run("received only by an earlier system", func(t *testing.T) {
		t.Parallel()

		// The receiver runs first, so it never sees what the sender sends.
		err := build(ping, world.System(lonelyReceiver{}), world.System(lonelySender{}))
		require.ErrorIs(t, err, world.ErrSignalNeverSent)
	})

	t.Run("received, never sent", func(t *testing.T) {
		t.Parallel()

		err := build(ping, world.System(lonelyReceiver{}))
		require.ErrorIs(t, err, world.ErrSignalNeverSent)
		assert.ErrorContains(t, err, "sig.lonelyReceiver")
	})

	t.Run("a system is not its own receiver", func(t *testing.T) {
		t.Parallel()

		err := build(ping, world.System(lonelySender{}), world.System(selfTalker{}))
		require.ErrorIs(t, err, world.ErrSignalNeverRead)
		assert.ErrorContains(t, err, "sig.selfTalker")
	})

	t.Run("an External signal needs no sender", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, build(ext, world.System(extReceiver{})))
	})

	t.Run("sender then receiver", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, build(ping, world.System(lonelySender{}), world.System(lonelyReceiver{})))
	})

	t.Run("stages decide who is later", func(t *testing.T) {
		t.Parallel()

		// Declared receiver first, but its stage runs second.
		mod := world.Module("sig", ping,
			world.Stage("late", world.System(lonelyReceiver{})),
			world.Stage("early", world.System(lonelySender{})),
		)

		_, err := world.NewWithOptions(world.Options{Stages: []world.StageName{"early", "late"}}, mod)
		require.NoError(t, err)

		_, err = world.NewWithOptions(world.Options{Stages: []world.StageName{"late", "early"}}, mod)
		require.ErrorIs(t, err, world.ErrSignalNeverSent)
	})
}
