package world_test

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type rngState struct{ R world.RNG }

type rollCmd struct{ Fail, Panic bool }

type rolled struct{ N uint64 }

type rollSystem struct {
	Cmds world.Cmds[rollCmd]
	RNG  world.WriteSingleton[rngState]
	Out  world.Emit[rolled]
}

func (s rollSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[rollCmd]) error {
		s.Out.Send(rolled{N: s.RNG.Mut().R.Uint64()})

		switch {
		case c.Body.Panic:
			panic("roll")
		case c.Body.Fail:
			return world.Reject("no roll")
		}

		return nil
	})
}

// TestRNG: the generator is the PCG of math/rand/v2, and its state is ordinary state: a rejected
// command or an aborted tick gives back the numbers it drew.
func TestRNG(t *testing.T) {
	t.Parallel()

	reference := rand.NewPCG(11, 22)
	rng := world.NewRNG(11, 22)

	want := make([]uint64, 6)
	for i := range want {
		want[i] = reference.Uint64()
		assert.Equal(t, want[i], rng.Uint64())
	}

	var zero world.RNG

	assert.Equal(t, rand.NewPCG(0, 0).Uint64(), zero.Uint64(), "the zero value is seeded with zeros")

	rng.Seed(11, 22)
	assert.Equal(t, want[0], rng.Uint64())

	// The helpers stay inside their ranges and are a function of the seed.
	a, b := world.NewRNG(5, 6), world.NewRNG(5, 6)

	for range 2000 {
		n := a.IntN(7)
		require.Equal(t, n, b.IntN(7))
		require.True(t, n >= 0 && n < 7)

		r := a.Range(-3, 3)
		require.Equal(t, r, b.Range(-3, 3))
		require.True(t, r >= -3 && r <= 3)

		f := a.Float64()
		require.InDelta(t, f, b.Float64(), 0)
		require.True(t, f >= 0 && f < 1)

		u := a.Uint64N(10)
		require.Equal(t, u, b.Uint64N(10))
		require.Less(t, u, uint64(10))

		i := a.Int64N(10)
		require.Equal(t, i, b.Int64N(10))
		require.True(t, i >= 0 && i < 10)

		require.Equal(t, a.Chance(0.5), b.Chance(0.5))
	}

	assert.False(t, a.Chance(0))
	assert.True(t, a.Chance(1))

	mod := world.Module("dice",
		world.Singleton[rngState](),
		world.Command[rollCmd](),
		world.Event[rolled](),
		world.System(rollSystem{}),
	)

	w := worldtest.New(t, mod)
	alice := w.Player("alice")
	worldtest.SetSingleton(w, rngState{R: world.NewRNG(11, 22)})

	w.Send(alice, rollCmd{})
	w.Send(alice, rollCmd{Fail: true}) // draws want[1], and gives it back
	w.Send(alice, rollCmd{})
	w.Tick()
	assert.Equal(t, []rolled{{N: want[0]}, {N: want[1]}}, worldtest.Events[rolled](w))

	w.Send(alice, rollCmd{})
	w.Send(alice, rollCmd{Panic: true})

	_, err := w.TickErr()
	require.ErrorIs(t, err, world.ErrTickAborted)

	w.Send(alice, rollCmd{})
	w.Tick()
	assert.Equal(t, []rolled{{N: want[2]}}, worldtest.Events[rolled](w), "the aborted tick drew nothing")
}

func TestRNGChanceNaNDoesNotAdvance(t *testing.T) {
	t.Parallel()

	r1 := world.NewRNG(11, 22)
	r2 := world.NewRNG(11, 22)

	assert.False(t, r1.Chance(math.NaN()))
	assert.False(t, r1.Chance(0))
	assert.False(t, r1.Chance(-0.5))
	assert.True(t, r1.Chance(1))
	assert.True(t, r1.Chance(math.Inf(1)))
	assert.False(t, r1.Chance(math.Inf(-1)))
	assert.Equal(t, r2, r1, "boundary and NaN inputs must not advance RNG state")
	assert.Equal(t, r2.Uint64(), r1.Uint64())
}
