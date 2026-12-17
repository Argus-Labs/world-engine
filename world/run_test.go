package world_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

type firstTick struct {
	Count world.WriteSingleton[counterSingleton]
}

func (s firstTick) Run(world.Tick) {
	s.Count.Mut().Value++
}

func TestNewInMemory(t *testing.T) {
	t.Parallel()

	mod := world.Module("game", world.Singleton[counterSingleton](), world.Init(firstTick{}))
	w, err := world.New(world.Define(world.Options{}, []world.ModuleDef{mod}, func(...world.ModuleDef) {
		t.Fatal("manual play started the server")
	}))
	require.NoError(t, err)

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

	step, err = w.Tick(world.Input{Seq: 4}, world.Input{Seq: 7})
	require.NoError(t, err)
	require.Len(t, step.Replies, 2)
	assert.Equal(t, uint64(4), step.Replies[0].Seq)
	assert.Equal(t, uint64(7), step.Replies[1].Seq)
}

func TestNewValidatesBeforeUse(t *testing.T) {
	t.Parallel()

	mods := []world.ModuleDef{world.Module("dup"), world.Module("dup")}
	def := world.Define(world.Options{}, mods, func(...world.ModuleDef) {})
	w, err := world.New(def)
	require.ErrorIs(t, err, world.ErrDuplicateModule)
	assert.Nil(t, w)

	_, err = world.NewWithOptions(world.Options{}, mods...)
	require.ErrorIs(t, err, world.ErrDuplicateModule)
}

func TestDefinitionOwnsServerIndependentlyOfModules(t *testing.T) {
	t.Parallel()

	mods := []world.ModuleDef{world.Module("sessions"), world.Module("game", world.Singleton[counterSingleton]())}

	var served []string

	server := func(all ...world.ModuleDef) {
		for _, mod := range all {
			served = append(served, mod.Name)
		}

		all[0] = world.Module("changed")
	}

	def := world.Define(world.Options{}, mods, server)
	mods[0] = world.Module("other")
	def.Modules()[0] = world.Module("replaced")

	for range 2 {
		w, err := world.New(def)
		require.NoError(t, err)
		require.Len(t, w.Schema(), 1)
		assert.Empty(t, w.Schedule())
		assert.Empty(t, w.InitSchedule())
		assert.Zero(t, w.TickNum())
		require.NoError(t, w.Run())
	}

	assert.Equal(t, []string{"sessions", "game", "sessions", "game"}, served)

	manual, err := world.New(def)
	require.NoError(t, err)
	_, err = manual.Tick()
	require.NoError(t, err)
	require.ErrorIs(t, manual.Run(), world.ErrWorldStarted)

	edited, err := world.New(def)
	require.NoError(t, err)
	require.NoError(t, world.SetSingleton(edited, counterSingleton{Value: 9}))
	require.ErrorIs(t, edited.Run(), world.ErrWorldStarted)
	assert.Len(t, served, 4)
}

type failStartup struct{}

func (failStartup) Run(world.Tick) { panic("startup failed") }

func TestDefinitionDoesNotStartSimulationDuringInspection(t *testing.T) {
	t.Parallel()

	mod := world.Module("test", world.Init(failStartup{}))
	def := world.Define(world.Options{}, []world.ModuleDef{mod}, func(...world.ModuleDef) {})
	w, err := world.New(def)
	require.NoError(t, err)
	require.Len(t, w.InitSchedule(), 1)
	require.NoError(t, w.Run())

	local, err := world.New(def)
	require.NoError(t, err)
	_, err = local.Spawn(world.HostIdentity)
	require.ErrorIs(t, err, world.ErrInitFailed)
	_, err = local.Tick()
	require.ErrorIs(t, err, world.ErrInitFailed)
}

func TestStandaloneModuleRetainsItsDeclarations(t *testing.T) {
	t.Parallel()

	opts := []world.Option{world.Public}
	parts := []world.Part{world.Singleton[counterSingleton](opts...)}
	mod := world.Module("solo", parts...)
	opts[0] = world.Private
	parts[0] = nil

	w, err := world.New(mod)
	require.NoError(t, err)
	require.Len(t, w.Schema(), 1)
	assert.Equal(t, world.Public, w.Schema()[0].Visibility)
	require.NoError(t, world.SetSingleton(w, counterSingleton{Value: 3}))

	other, err := world.New(mod)
	require.NoError(t, err)

	value, ok := world.GetSingleton[counterSingleton](other)
	require.True(t, ok)
	assert.Zero(t, value.Value)
}

func TestManifestValidation(t *testing.T) {
	t.Parallel()

	for _, m := range []world.Manifest{nil, (*world.Definition)(nil), (*world.ModuleDef)(nil), world.Definition{}} {
		_, err := world.New(m)
		require.ErrorIs(t, err, world.ErrInvalidManifest)

		_, _, err = world.SimulationConfig(m)
		require.ErrorIs(t, err, world.ErrInvalidManifest)
	}

	mod := world.Module("game")
	settings := world.Options{Stages: []world.StageName{"first"}}
	def := world.Define(settings, []world.ModuleDef{mod}, func(...world.ModuleDef) {})
	opts, mods, err := world.SimulationConfig(&def)
	require.NoError(t, err)

	opts.Stages[0] = "changed"
	mods[0].Name = "changed"

	opts, mods, err = world.SimulationConfig(def)
	require.NoError(t, err)
	assert.Equal(t, world.StageName("first"), opts.Stages[0])
	assert.Equal(t, "game", mods[0].Name)
}

func TestMainAndRunUseSeparateEntryPoints(t *testing.T) {
	t.Parallel()

	var called bool

	def := world.Define(world.Options{}, []world.ModuleDef{world.Module("game")}, func(mods ...world.ModuleDef) {
		require.Equal(t, "game", mods[0].Name)

		called = true
	}).WithRunner(func(mods ...world.ModuleDef) error {
		mods[0] = world.Module("other")

		return world.ErrInvalidOption
	})
	w, err := world.New(def)
	require.NoError(t, err)
	require.ErrorIs(t, w.Run(), world.ErrInvalidOption)
	require.False(t, called)

	world.Main(def)
	require.True(t, called)
}
