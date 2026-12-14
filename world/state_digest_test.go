package world_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

func rvPlainModule() world.ModuleDef {
	return world.Module("rv", world.Component[rvHP]())
}

// TestDigestCollidesAcrossEntitySlots: the digest must tell apart any two states of
// the entity store ("generations ... are state: they are part of ... the digest"). slotTerm mixes
// the slot index and the generation/state word with one XOR before the first multiply
// (entities.go, slotTerm: mix(hashK2^idx, gen<<8|state)), so slot i at generation g has the same
// term as slot i^0x100 at generation g^1, and a free slot 0 has the same term as an unowned live
// slot 1. The terms are summed, so two shards whose slots trade those values share a digest.
func TestDigestCollidesAcrossEntitySlots(t *testing.T) {
	t.Parallel()

	t.Run("two free slots 256 apart at other generations", func(t *testing.T) {
		t.Parallel()

		build := func(recycle bool) *world.World {
			s := rvShard(t, rvPlainModule())

			var first, last world.Entity

			for i := range 257 {
				e := rvSpawn(t, s, "p:a")

				switch i {
				case 0:
					first = e
				case 256:
					last = e
				}
			}

			s.Destroy(first)
			s.Destroy(last)

			if recycle {
				// Take both slots again and free them again, in the same order: the free list is
				// the same, both generations are one higher.
				again256 := rvSpawn(t, s, "p:a")
				again0 := rvSpawn(t, s, "p:a")
				require.Equal(t, rvEnt(256, 2), again256)
				require.Equal(t, rvEnt(0, 2), again0)

				s.Destroy(again0)
				s.Destroy(again256)
			}

			return s
		}

		x, y := build(false), build(true)

		// The two states differ: the same slots are free, at different generations.
		require.Equal(t, x.View().FreeList(), y.View().FreeList())
		require.Equal(t, uint32(2), x.View().EntitySlot(0).Generation)
		require.Equal(t, uint32(3), y.View().EntitySlot(0).Generation)
		require.Equal(t, uint32(2), x.View().EntitySlot(256).Generation)
		require.Equal(t, uint32(3), y.View().EntitySlot(256).Generation)
		require.NotEqual(t, rvStateOf(x), rvStateOf(y))

		assert.NotEqual(t, x.Digest(), y.Digest(),
			"two shards whose free slots hold different generations have the same digest")

		// And they do not behave alike: the next spawn gets a different ID in each.
		nextX, nextY := rvSpawn(t, x, "p:a"), rvSpawn(t, y, "p:a")
		require.NotEqual(t, nextX, nextY)
	})

	t.Run("a free slot and an unowned live slot trade generations", func(t *testing.T) {
		t.Parallel()

		// X: slot 0 free at generation 2, slot 1 alive at generation 3, owner "".
		x := rvShard(t, rvPlainModule())
		a := rvSpawn(t, x, "")
		b := rvSpawn(t, x, "")
		x.Destroy(a)
		x.Destroy(b)
		b2 := rvSpawn(t, x, "")
		require.Equal(t, rvEnt(1, 2), b2)
		x.Destroy(b2)
		require.Equal(t, rvEnt(1, 3), rvSpawn(t, x, ""))

		// Y: slot 0 free at generation 3, slot 1 alive at generation 2, owner "".
		y := rvShard(t, rvPlainModule())
		a = rvSpawn(t, y, "")
		b = rvSpawn(t, y, "")
		y.Destroy(a)
		y.Destroy(b)
		require.Equal(t, rvEnt(1, 2), rvSpawn(t, y, ""))
		a2 := rvSpawn(t, y, "")
		require.Equal(t, rvEnt(0, 2), a2)
		y.Destroy(a2)

		require.Equal(t, []uint32{0}, x.View().FreeList())
		require.Equal(t, []uint32{0}, y.View().FreeList())
		require.True(t, x.Alive(rvEnt(1, 3)))
		require.True(t, y.Alive(rvEnt(1, 2)))
		require.NotEqual(t, rvStateOf(x), rvStateOf(y))

		assert.NotEqual(t, x.Digest(), y.Digest(),
			"a shard holding entity 1v3 and one holding entity 1v2 have the same digest")
	})
}

type rvFloats struct {
	F64 float64
	F32 float32
	Arr [2]float64
	L   world.List[float64]
}

type rvFloatState struct{ F float64 }

type rvSetFloats struct {
	Target world.Entity
	V      rvFloats
}

type rvSetFloatsSystem struct {
	Cmds  world.Cmds[rvSetFloats]
	T     world.Write[rvFloats]
	State world.WriteSingleton[rvFloatState]
}

func (s rvSetFloatsSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[rvSetFloats]) error {
		s.T.Set(c.Body.Target, c.Body.V)
		s.State.Set(rvFloatState{F: c.Body.V.F64})

		return nil
	})
}

// TestDigestAndDirtyRuleSeeNaNBits: plan 2.6 says "The encoder writes one canonical
// NaN", and experiment M0-E3 concluded "The digest must not hash raw NaN bits": 0.0/0.0, Inf-Inf
// and Sqrt(-1) give 0xfff8000000000000 on amd64 and 0x7ff8000000000000 on arm64, so the same game
// logic stores different bits on the two architectures. The type plan hashes and compares floats
// by their raw bits (typeplan.go collect: floats are opMem), so two shards that hold "a NaN" in
// the same place have different digests, and overwriting one NaN with another is reported as a
// change that the wire, which carries one canonical NaN, cannot show.
//
// The two NaNs are built from their bits, so this runs the same on any architecture.
func TestDigestAndDirtyRuleSeeNaNBits(t *testing.T) {
	t.Parallel()

	const (
		amd64NaN = 0xfff8000000000000 // what 0.0/0.0 gives on amd64
		arm64NaN = 0x7ff8000000000000 // and on arm64
	)

	nans := func(bits64 uint64, bits32 uint32) rvFloats {
		f := math.Float64frombits(bits64)

		return rvFloats{F64: f, F32: math.Float32frombits(bits32), Arr: [2]float64{1, f}, L: world.ListOf(2, f)}
	}

	onAMD, onARM := nans(amd64NaN, 0xffc00000), nans(arm64NaN, 0x7fc00000)

	mod := world.Module("rv",
		world.Component[rvFloats](),
		world.Singleton[rvFloatState](),
		world.Command[rvSetFloats](),
		world.System(rvSetFloatsSystem{}),
	)

	a, b := rvShard(t, mod), rvShard(t, mod)
	e := rvSpawn(t, a, "p:a", onAMD)
	require.Equal(t, e, rvSpawn(t, b, "p:a", onARM))
	require.NoError(t, world.SetSingleton(a, rvFloatState{F: onAMD.F64}))
	require.NoError(t, world.SetSingleton(b, rvFloatState{F: onARM.F64}))

	// The bits went in as written: the two rows really hold different NaNs.
	gotA, _ := world.Get[rvFloats](a, e)
	gotB, _ := world.Get[rvFloats](b, e)

	require.Equal(t, uint64(amd64NaN), math.Float64bits(gotA.F64))
	require.Equal(t, uint64(arm64NaN), math.Float64bits(gotB.F64))
	require.Equal(t, uint32(0xffc00000), math.Float32bits(gotA.F32))
	require.Equal(t, uint32(0x7fc00000), math.Float32bits(gotB.F32))

	assert.Equal(t, a.Digest(), b.Digest(),
		"the same state, with the NaN each architecture generates, has two digests")

	// One NaN over another is not a change the wire can carry.
	res, err := a.Tick(rvInputs(rvSetFloats{Target: e, V: onARM})...)
	require.NoError(t, err)
	require.Equal(t, []world.ReplyCode{world.CodeOK}, rvCodes(res))
	assert.Empty(t, res.Changes.Tables, "a NaN written over a NaN was reported as a changed row")
	assert.Empty(t, res.Changes.Singletons, "a NaN written over a NaN was reported as a changed singleton")

	// Negative zero is a different value on the wire, and must stay one here.
	zero, negZero := rvShard(t, mod), rvShard(t, mod)
	rvSpawn(t, zero, "p:a", rvFloats{})
	rvSpawn(t, negZero, "p:a", rvFloats{F64: math.Copysign(0, -1)})
	require.NotEqual(t, zero.Digest(), negZero.Digest(), "+0 and -0 differ on the wire")
}
