// Ported to Go from Box2D v3.2.0 (https://github.com/erincatto/box2d) — file include/box2d/id.h.

package box2d

import (
	"testing"

	tassert "github.com/stretchr/testify/assert"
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

// TestOracleContactID_CReference checks b2StoreContactId (include/box2d/id.h)
// against the C layout directly on ContactID's fields.
func TestOracleContactID_CReference(t *testing.T) {
	t.Parallel()

	// Running the C on values = {0x89ABCDEF, 0x0000BEEF, 0xDEADBEEF} yields
	// index1 = -1985229329, world0 = 48879, padding = 0,
	// generation = 3735928559; PackContactID reproduces the exact three words.
	id := ContactID{
		index1:     -1985229329,
		world0:     48879,
		padding:    0,
		generation: 3735928559,
	}
	tassert.Equal(t, [3]uint32{0x89ABCDEF, 0x0000BEEF, 0xDEADBEEF}, PackContactID(id), "contact id C reference")

	// The zero value of the Go struct packs to three zero words.
	tassert.Equal(t, [3]uint32{0, 0, 0}, PackContactID(ContactID{}), "zero contact id")

	// Padding is ignored when packing.
	padded := ContactID{index1: 7, world0: 0x2345, padding: -1, generation: 9}
	tassert.Equal(t, [3]uint32{7, 0x2345, 9}, PackContactID(padded), "padding ignored")

	// Slot 0 must carry index1 SPECIFICALLY, slot 1 world0, and slot 2
	// generation. PackContactID's doc promises slot 0 as a compact table key
	// (physics2d's contact gather indexes its seen-stamp table by it), so pin
	// the exact field-to-slot order here.
	tassert.Equal(t, [3]uint32{7, 5, 0},
		PackContactID(ContactID{index1: 7, world0: 5, generation: 0}),
		"slot 0 is index1, slot 1 is world0")
	tassert.Equal(t, [3]uint32{0, 5, 7},
		PackContactID(ContactID{index1: 0, world0: 5, generation: 7}),
		"slot 2 is generation, not index1")
}
