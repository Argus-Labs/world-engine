package world_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
)

type firstTick struct {
	Count world.WriteSingleton[counterSingleton]
}

func (s firstTick) Run(world.Tick) {
	s.Count.Mut().Value++
}

func TestNewInMemory(t *testing.T) {
	t.Parallel()

	mod := world.Module("game", world.Singleton[counterSingleton](), world.Init[firstTick]())
	w := world.New(mod)

	// Reading state before the first step must expose the initialized world.
	count, ok := world.GetSingleton[counterSingleton](w)
	require.True(t, ok)
	assert.Equal(t, 1, count.Value)
	require.NoError(t, world.SetSingleton(w, counterSingleton{Value: 5}))

	step, err := w.Tick()
	require.NoError(t, err)
	assert.Equal(t, world.TickNum(1), step.Tick)

	count, ok = world.GetSingleton[counterSingleton](w)
	require.True(t, ok)
	assert.Equal(t, 5, count.Value)
	assert.Equal(t, w.RecomputeDigest(), step.Digest)

	_, err = w.Tick(world.TickInput{}, world.TickInput{})
	require.Error(t, err)
	assert.Equal(t, world.TickNum(1), w.TickNum())
}

func TestNewTickReportsInvalidManifest(t *testing.T) {
	t.Parallel()

	w := world.New(world.Module("dup"), world.Module("dup"))

	for range 2 {
		_, err := w.Tick()
		require.ErrorIs(t, err, world.ErrDuplicateModule)
	}
}

func TestRunUsesOnlyThisWorldsServer(t *testing.T) {
	t.Parallel()

	mods := []world.ModuleDef{world.Module("sessions"), world.Module("game")}

	var served []string

	server := func(all ...world.ModuleDef) {
		for _, mod := range all {
			served = append(served, mod.Name)
		}
	}

	bound := world.WithServer(server, mods...)
	w := world.New(bound...)
	bound[1] = world.Module("other")

	w.Run()
	assert.Equal(t, []string{"sessions", "game"}, served)
	assert.Panics(t, world.New(mods...).Run)

	// A manual tick does not start the server. Switching modes afterwards
	// would silently throw that tick away.
	manual := world.New(bound...)
	_, err := manual.Tick()
	require.NoError(t, err)
	assert.Panics(t, manual.Run)
	assert.Panics(t, world.New(append(bound, bound...)...).Run)
	assert.Equal(t, []string{"sessions", "game"}, served)
}
