// Ported to Go from Box2D v3.2.0 (https://github.com/erincatto/box2d) — file include/box2d/id.h.

package box2d

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBodyID_PackUnpack(t *testing.T) {
	t.Parallel()

	id := BodyID{index1: 42, world0: 3, generation: 5}
	x := PackBodyID(id)
	require.Equal(t, id, UnpackBodyID(x))

	negative := BodyID{index1: -1, world0: 7, generation: 9}
	require.Equal(t, negative, UnpackBodyID(PackBodyID(negative)))
}

func TestShapeID_PackUnpack(t *testing.T) {
	t.Parallel()

	id := ShapeID{index1: 12345, world0: 2, generation: 99}
	x := PackShapeID(id)
	require.Equal(t, id, UnpackShapeID(x))

	null := ShapeID{}
	require.True(t, null.IsNull())
	require.False(t, id.IsNull())
}

func TestChainID_Pack(t *testing.T) {
	t.Parallel()

	id := ChainID{index1: 999, world0: 1, generation: 12}
	want := (uint64(999) << 32) | (uint64(1) << 16) | uint64(12)
	require.Equal(t, want, PackChainID(id))

	negative := ChainID{index1: -1, world0: 7, generation: 9}
	wantNeg := (uint64(0xFFFFFFFF) << 32) | (uint64(7) << 16) | uint64(9)
	require.Equal(t, wantNeg, PackChainID(negative))

	require.Zero(t, PackChainID(ChainID{}))
}

func TestJointID_PackUnpack(t *testing.T) {
	t.Parallel()

	id := JointID{index1: -123, world0: 5, generation: 255}
	x := PackJointID(id)
	require.Equal(t, id, UnpackJointID(x))

	null := JointID{}
	require.True(t, null.IsNull())
	require.False(t, null.IsNonNull())
}
