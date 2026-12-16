package world_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type configSys struct {
	Multiplier int32
	HP         world.Write[hpComp]
}

func (s configSys) Run(world.Tick) {
	for e := range s.HP.All() {
		hp := s.HP.Mut(e)
		hp.Current *= s.Multiplier
	}
}

func TestSystemConfigInjection(t *testing.T) {
	mod := world.Module("cfg",
		world.Component[hpComp](),
		world.System(configSys{Multiplier: 3}),
	)

	w := worldtest.New(t, mod)
	e := w.Spawn("p1", hpComp{Current: 7, Max: 100})
	w.Tick()

	hp, ok := worldtest.Get[hpComp](w, e)
	require.True(t, ok)
	assert.Equal(t, int32(21), hp.Current)
}

type rvPtrHandleSystem struct {
	HP *world.Write[rvHP]
}

func (rvPtrHandleSystem) Run(world.Tick) {}

type rvArrayHandleSystem struct {
	HP [1]world.Write[rvHP]
}

func (s rvArrayHandleSystem) Run(world.Tick) { _ = s.HP[0].Len() }

// New must reject handles it cannot bind before the first tick. These cases
// used to panic at startup or leave a system with an unbound handle.
func TestHandlesTheBinderCannotReach(t *testing.T) {
	t.Parallel()

	t.Run("pointer to a handle", func(t *testing.T) {
		t.Parallel()

		var err error

		escaped := rvPanicOf(func() {
			_, err = world.New(world.Module("rv", world.Component[rvHP](), world.System(rvPtrHandleSystem{})))
		})

		assert.Nil(t, escaped, "New panicked")

		if escaped == nil {
			assert.Error(t, err)
		}
	})

	t.Run("handle inside an array", func(t *testing.T) {
		t.Parallel()

		s, err := world.New(world.Module("rv", world.Component[rvHP](), world.System(rvArrayHandleSystem{})))
		if err != nil {
			return // refused at startup: correct
		}

		_, err = s.Tick()
		assert.NoError(t, err, "New accepted the system and left its handle unbound")
	})

	t.Run("handle inside nested config struct slice", func(t *testing.T) {
		t.Parallel()

		_, err := world.New(world.Module("rv", world.Component[rvHP](), world.System(rvNestedSliceHandleSystem{})))
		require.ErrorIs(t, err, world.ErrInvalidSystem)
	})

	t.Run("handle as map key", func(t *testing.T) {
		t.Parallel()

		_, err := world.New(world.Module("rv", world.Component[rvHP](), world.System(rvMapKeyHandleSystem{})))
		require.ErrorIs(t, err, world.ErrInvalidSystem)
	})

	t.Run("recursive config types do not overflow", func(t *testing.T) {
		t.Parallel()

		_, err := world.New(world.Module("rv", world.Component[rvHP](), world.System(rvRecursiveConfigSystem{})))
		require.NoError(t, err)
	})
}

type rvNestedSliceCfg struct {
	Readers []world.Read[rvHP]
}

type rvNestedSliceHandleSystem struct {
	Cfg rvNestedSliceCfg
}

func (rvNestedSliceHandleSystem) Run(world.Tick) {}

type rvMapKeyHandleSystem struct {
	Index map[world.Read[rvHP]]int
}

func (rvMapKeyHandleSystem) Run(world.Tick) {}

type (
	rvRecSlice []rvRecSlice
	rvRecMap   map[string]rvRecMap
	rvRecPtr   *rvRecPtr
)

type rvRecNode struct {
	Next *rvRecNode
}

type rvRecursiveConfigSystem struct {
	S rvRecSlice
	M rvRecMap
	P rvRecPtr
	N rvRecNode
}

func (rvRecursiveConfigSystem) Run(world.Tick) {}
