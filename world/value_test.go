package world_test

import (
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

type vcInner struct{ Tags []string }

type vcSlice struct{ Inner vcInner }

type vcMap struct{ M map[string]int }

type vcPtr struct{ P *int }

type vcIface struct{ V any }

type vcFunc struct{ F func() }

type vcChan struct{ C chan int }

type vcUintptr struct{ U uintptr }

type vcComplex struct{ C complex128 }

type vcInList struct{ Items world.List[vcPtr] }

type vcInMap struct{ Items world.Map[string, vcMap] }

type vcInArray struct{ Arr [2]vcIface }

type vcTime struct{ When time.Time }

type vcHidden struct {
	Shown  int
	secret int //nolint:unused // Never read: it is there for registration to refuse.
}

type vcHiddenDeep struct{ Inner vcHidden }

type vcHiddenInList struct{ Items world.List[vcHidden] }

type vcHiddenInMap struct {
	Items world.Map[string, vcHidden]
}

type vcHiddenInArray struct{ Arr [2]vcHidden }

type vcEmbedded struct{ Shown int }

// vcHiddenEmbedded embeds a struct of unexported type: the embedded field is itself unexported.
type vcHiddenEmbedded struct{ vcEmbedded }

type vcBlank struct {
	A int8
	_ [7]byte
	B int64
}

type vcNamedInt int32

type vcTree struct {
	Label string
	Kids  world.List[vcTree]
}

// vcGood holds every kind a state type may hold.
type vcGood struct {
	B     bool
	I     int
	I8    int8
	I16   int16
	I32   int32
	I64   int64
	U     uint
	U8    uint8
	U16   uint16
	U32   uint32
	U64   uint64
	F32   float32
	F64   float64
	S     string
	Named vcNamedInt
	E     world.Entity
	ID    world.Identity
	At    world.TickNum
	RNG   world.RNG
	Arr   [3]posComp
	List  world.List[world.List[string]]
	Map   world.Map[string, world.List[posComp]]
	Tree  vcTree
}

// TestValueClosedState: a state or message type may hold only values, so that copying one copies
// everything it means. Anything else is refused at startup with the path to the offending field.
func TestValueClosedState(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		part world.Part
		path string
		why  string
	}{
		{world.Component[vcSlice](), "world_test.vcSlice.Inner.Tags", "use world.List"},
		{world.Component[vcMap](), "world_test.vcMap.M", "use world.Map"},
		{world.Component[vcPtr](), "world_test.vcPtr.P", "a pointer"},
		{world.Singleton[vcIface](), "world_test.vcIface.V", "an interface"},
		{world.Singleton[vcFunc](), "world_test.vcFunc.F", "a func"},
		{world.Signal[vcChan](), "world_test.vcChan.C", "a channel"},
		{world.Command[vcUintptr](), "world_test.vcUintptr.U", "not a supported scalar"},
		{world.Event[vcComplex](), "world_test.vcComplex.C", "not a supported scalar"},
		{world.Component[vcInList](), "world_test.vcInList.Items[].P", "a pointer"},
		{world.Component[vcInMap](), "world_test.vcInMap.Items[].M", "use world.Map"},
		{world.Component[vcInArray](), "world_test.vcInArray.Arr[].V", "an interface"},
		{world.Queue[vcPtr](), "world_test.vcPtr.P", "a pointer"},
	} {
		_, err := world.New(world.Module("vc", tc.part))
		require.ErrorIs(t, err, world.ErrNotValueClosed, tc.path)
		require.ErrorIs(t, err, world.ErrInvalidType, tc.path)
		require.ErrorContains(t, err, tc.path+" is ")
		require.ErrorContains(t, err, tc.why)
	}

	// A field no codec can read is refused too, with its path, wherever it sits. time.Time used to
	// be refused for the pointer it holds; its first field is unexported, which is found first.
	for _, tc := range []struct {
		part world.Part
		path string
	}{
		{world.Component[vcHidden](), "world_test.vcHidden.secret"},
		{world.Singleton[vcHiddenDeep](), "world_test.vcHiddenDeep.Inner.secret"},
		{world.Signal[vcHiddenInList](), "world_test.vcHiddenInList.Items[].secret"},
		{world.Command[vcHiddenInMap](), "world_test.vcHiddenInMap.Items[].secret"},
		{world.Event[vcHiddenInArray](), "world_test.vcHiddenInArray.Arr[].secret"},
		{world.Queue[vcHiddenEmbedded](), "world_test.vcHiddenEmbedded.vcEmbedded"},
		{world.Component[vcTime](), "world_test.vcTime.When.wall"},
	} {
		_, err := world.New(world.Module("vc", tc.part))
		require.ErrorIs(t, err, world.ErrUnexportedStateField, tc.path)
		require.ErrorIs(t, err, world.ErrInvalidType, tc.path)
		require.NotErrorIs(t, err, world.ErrNotValueClosed, tc.path)
		require.ErrorContains(t, err, tc.path+" (")
	}

	// A blank field is padding, not state.
	_, err := world.New(world.Module("vc", world.Component[vcBlank]()))
	require.NoError(t, err)

	// Every allowed kind, in every role.
	_, err = world.New(world.Module("vc",
		world.Component[vcGood](),
		world.Singleton[vcTree](),
		world.Signal[vcNamedHolder](world.External),
		world.Event[posComp](),
	))
	require.NoError(t, err)

	// A registered type is a named value type.
	_, err = world.New(world.Module("vc", world.Component[struct{ X int }]()))
	require.ErrorIs(t, err, world.ErrInvalidType)
	require.ErrorContains(t, err, "named type")

	_, err = world.New(world.Module("vc", world.Singleton[*vcGood]()))
	require.ErrorIs(t, err, world.ErrInvalidType)
	require.NotErrorIs(t, err, world.ErrNotValueClosed)
}

type vcNamedHolder struct{ N vcNamedInt }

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
