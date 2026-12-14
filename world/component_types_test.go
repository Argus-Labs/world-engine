package world_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

type rvNamedList world.List[int32]

type rvHoldsNamedList struct{ L rvNamedList }

type rvBox[T any] struct{ V T }

type rvHoldsBox struct{ B rvBox[*int] }

type rvHoldsUnsafe struct{ P unsafe.Pointer }

type rvHoldsPtrArray struct{ A [2]*int }

type rvHoldsListOfFunc struct {
	L world.List[rvBox[func()]]
}

type rvHoldsBlankPtr struct {
	V int64
	_ *int
}

type rvLoop struct {
	Kids world.Map[string, rvLoopPair]
}

type rvLoopPair [2]rvLoop

// TestValueClosedCorners: shapes the value-closed walk could have let through, and
// odd shapes it must accept.
func TestValueClosedCorners(t *testing.T) {
	t.Parallel()

	for name, part := range map[string]world.Part{
		"a named type whose underlying type is List":   world.Component[rvHoldsNamedList](),
		"a generic struct instantiated with a pointer": world.Component[rvHoldsBox](),
		"unsafe.Pointer":                   world.Component[rvHoldsUnsafe](),
		"an array of pointers":             world.Singleton[rvHoldsPtrArray](),
		"a List of a generic of a func":    world.Command[rvHoldsListOfFunc](),
		"a pointer in a blank field":       world.Event[rvHoldsBlankPtr](),
		"a List registered with a pointer": world.Component[world.List[*int]](),
	} {
		_, err := world.New(world.Module("rv", part))
		require.ErrorIs(t, err, world.ErrNotValueClosed, name)
	}

	// Accepted: a zero-size component, a type that reaches itself through a Map and an array, and
	// a bare List as a component.
	s, err := world.New(world.Module("rv",
		world.Component[rvMark](),
		world.Component[rvLoop](),
		world.Component[rvLoopPair](),
		world.Component[world.List[int32]](),
	))
	require.NoError(t, err)

	var leaf rvLoop

	leaf.Kids.Set("x", rvLoopPair{})

	var root rvLoop

	root.Kids.Set("leaf", rvLoopPair{leaf, {}})

	e := rvSpawn(t, s, "p:a", rvMark{}, root, rvLoopPair{root, leaf}, world.ListOf[int32](1, 2, 3))
	assert.Equal(t, s.Digest(), s.RecomputeDigest())

	got, ok := world.Get[rvLoop](s, e)
	require.True(t, ok)
	assert.Equal(t, root, got)

	// The digest sees a change two levels down.
	before := s.Digest()

	leaf.Kids.Set("x", rvLoopPair{{}, leaf})
	root.Kids.Set("leaf", rvLoopPair{leaf, {}})
	require.NoError(t, world.Set(s, e, root))
	assert.NotEqual(t, before, s.Digest())
	assert.Equal(t, s.Digest(), s.RecomputeDigest())
}

type rvMarkCmd struct {
	Target world.Entity
	Fail   bool
}

type rvMarked struct{}

type rvMarkSystem struct {
	Cmds world.Cmds[rvMarkCmd]
	Mark world.Write[rvMark]
	Out  world.Emit[rvMarked]
}

func (s rvMarkSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[rvMarkCmd]) error {
		if s.Mark.Has(c.Body.Target) {
			s.Mark.Delete(c.Body.Target)
		} else {
			s.Mark.Set(c.Body.Target, rvMark{})
			*s.Mark.Mut(c.Body.Target) = rvMark{}
		}

		s.Out.Send(rvMarked{})

		if c.Body.Fail {
			return world.Reject("rv: no")
		}

		return nil
	})
}

// TestZeroSizeComponentAndEvent: a component and an event with no fields work as
// presence flags through every path: insert, delete, rollback, ChangeSet, digest, checkpoint, Load.
func TestZeroSizeComponentAndEvent(t *testing.T) {
	t.Parallel()

	mod := world.Module("rv",
		world.Component[rvMark](),
		world.Command[rvMarkCmd](),
		world.Event[rvMarked](),
		world.System(rvMarkSystem{}),
	)
	s := rvShard(t, mod)

	var ents []world.Entity
	for range 130 {
		ents = append(ents, rvSpawn(t, s, "p:a"))
	}

	in := []world.Input{}
	for i, e := range ents {
		in = append(in,
			world.Input{Sender: "p:a", Seq: uint64(i), Body: rvMarkCmd{Target: e, Fail: i%5 == 0}})
	}

	res, err := s.Tick(in...)
	require.NoError(t, err)
	require.Len(t, res.Changes.Tables, 1)
	assert.Len(t, res.Changes.Tables[0].Inserted, 104)
	assert.Len(t, world.EventsOf[rvMarked](res.Changes), 104)
	assert.Equal(t, 104, s.View().Table(0).Len())
	assert.True(t, world.Has[rvMark](s, ents[1]))
	assert.False(t, world.Has[rvMark](s, ents[0]))
	assert.Equal(t, s.Digest(), s.RecomputeDigest())

	checkpoint := s.Checkpoint()
	marked := rvStateOf(s)

	// The same commands again: the marked ones are unmarked, the failing ones stay unmarked.
	res, err = s.Tick(in...)
	require.NoError(t, err)
	require.Len(t, res.Changes.Tables, 1)
	assert.Len(t, res.Changes.Tables[0].Deleted, 104)
	assert.Zero(t, s.View().Table(0).Len())
	assert.Equal(t, s.Digest(), s.RecomputeDigest())

	require.NoError(t, s.Restore(checkpoint))
	assert.Equal(t, marked, rvStateOf(s))

	twin := rvShard(t, mod)
	require.NoError(t, twin.Load(s.View()))
	assert.Equal(t, marked, rvStateOf(twin))
	assert.Equal(t, s.Digest(), twin.Digest())
}

type rvPtrHandleSystem struct {
	HP *world.Write[rvHP]
}

func (rvPtrHandleSystem) Run(world.Tick) {}

type rvArrayHandleSystem struct {
	HP [1]world.Write[rvHP]
}

func (s rvArrayHandleSystem) Run(world.Tick) { _ = s.HP[0].Len() }

// TestHandlesTheBinderCannotReach: New "validates manifests, binds systems".
// A handle the binder cannot fill must be a startup error. A pointer to a handle makes New
// panic (system.go bindHandleField calls a value method on the nil pointer [reflect.Zero] made). A
// handle inside an array is silently left unbound, and the system then panics on every tick.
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
}
