package world_test

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type goldInner struct {
	A int8
	B int64
	L world.List[uint16]
}

type goldRow struct {
	Name  string
	Pos   [2]float32
	Tags  world.List[string]
	Stats world.Map[string, int64]
	Big   world.Map[uint32, goldInner]
}

type goldWorld struct {
	Seed    world.RNG
	History world.List[int64]
}

// goldJob is a queued item, and goldIdler the system a queue must have to drain it. It never does.
type goldJob struct {
	Name string
	At   world.TickNum
}

type goldIdler struct {
	Jobs world.Drain[goldJob]
}

func (goldIdler) Run(world.Tick) {}

func goldModule(reversed bool) world.ModuleDef {
	parts := []world.Part{
		world.Component[goldRow](),
		world.Component[hpComp](),
		world.Singleton[goldWorld](),
		world.Singleton[counterSingleton](),
		world.Queue[goldJob](),
		world.System(goldIdler{}),
	}

	if reversed {
		slices.Reverse(parts)
	}

	return world.Module("gold", parts...)
}

func goldRowFor(i int) goldRow {
	row := goldRow{Name: fmt.Sprintf("row-%d", i), Pos: [2]float32{float32(i), -0.5}}

	for j := range i * 3 {
		row.Tags.Append(fmt.Sprintf("t%d", j))
	}

	// Large enough that the Maps are cut into several chunks.
	for j := range 300 {
		row.Stats.Set(fmt.Sprintf("k%04d", j), int64(i*1000+j))
	}

	for j := range 200 {
		row.Big.Set(
			uint32(j*7),
			goldInner{A: int8(j % 100), B: int64(j) << 20, L: world.ListOf(uint16(j), uint16(i))},
		)
	}

	return row
}

// goldShard builds a fixed state: five entities, two of them destroyed and one slot reused, a
// child with a child of its own, large collections, a row that holds a NaN and a negative zero, a
// queue that holds three items, and three ticks. With reversed set the types are registered in
// the opposite order and the NaN has other bits; the state is the same.
func goldShard(t *testing.T, reversed bool) *world.World {
	t.Helper()

	shard, err := world.New(goldModule(reversed))
	require.NoError(t, err)

	entities := make([]world.Entity, 5)

	for i := range entities {
		entities[i], err = shard.Spawn(
			world.PlayerIdentity(fmt.Sprintf("p%d", i)),
			goldRowFor(i),
			hpComp{Current: int32(i), Max: 9},
		)
		require.NoError(t, err)
	}

	shard.Destroy(entities[1])
	shard.Destroy(entities[3])

	nan := math.Float32frombits(0x7fc00000)
	if reversed {
		nan = math.Float32frombits(0xffa00001)
	}

	_, err = shard.Spawn(world.HostIdentity, hpComp{Current: 50, Max: 50},
		goldRow{Name: "odd floats", Pos: [2]float32{nan, float32(math.Copysign(0, -1))}})
	require.NoError(t, err)

	child, err := shard.SpawnChild(entities[4], hpComp{Current: 7, Max: 7})
	require.NoError(t, err)

	_, err = shard.SpawnChild(child, goldRowFor(1))
	require.NoError(t, err)

	for i := range 3 {
		require.NoError(t, world.PushQueue(shard, goldJob{Name: fmt.Sprintf("job-%d", i), At: world.TickNum(i)}))
	}

	gw := goldWorld{Seed: world.NewRNG(1, 2)}
	for range 1100 {
		gw.History.Append(gw.Seed.Int64N(1 << 40))
	}

	require.NoError(t, world.SetSingleton(shard, gw))
	require.NoError(t, world.SetSingleton(shard, counterSingleton{Value: -3}))

	for range 3 {
		_, err = shard.Tick()
		require.NoError(t, err)
	}

	return shard
}

// TestDigestGolden pins the digest of a fixed state. The digest is what replicas compare, so its
// value for a given state is part of the protocol: it must be the same in every process (a Map's
// storage is laid out with a seed drawn per process, which must not show) and must not change by
// accident. A deliberate change to the digest changes this constant.
func TestDigestGolden(t *testing.T) {
	t.Parallel()

	shard := goldShard(t, false)

	assert.Equal(t, uint64(0x3cf7226630d7dfe0), shard.Digest(), "got %#x", shard.Digest())
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())

	// The digest does not depend on the order the types were registered in, or on which NaN a
	// float holds.
	assert.Equal(t, shard.Digest(), goldShard(t, true).Digest())
}

// TestDigestCoversState: the digest moves when anything that is state moves, including things no
// row holds: an owner, the order of the free list, a generation, the order of rows in a table.
func TestDigestCoversState(t *testing.T) {
	t.Parallel()

	mod := world.Module("d", world.Component[hpComp](), world.Singleton[counterSingleton]())

	build := func(edit func(w *worldtest.Harness, e []world.Entity)) uint64 {
		w := worldtest.New(t, mod)
		e := make([]world.Entity, 4)

		for i := range e {
			e[i] = w.Spawn("owner", hpComp{Current: int32(i)})
		}

		edit(w, e)

		return w.Digest()
	}

	base := build(func(*worldtest.Harness, []world.Entity) {})
	assert.Equal(t, base, build(func(*worldtest.Harness, []world.Entity) {}), "the same state, the same digest")

	cases := map[string]func(w *worldtest.Harness, e []world.Entity){
		"a row's value": func(w *worldtest.Harness, e []world.Entity) {
			worldtest.Set(w, e[2], hpComp{Current: 2, Max: 1})
		},
		"a singleton": func(w *worldtest.Harness, _ []world.Entity) {
			worldtest.SetSingleton(w, counterSingleton{Value: 1})
		},
		"the tick number": func(w *worldtest.Harness, _ []world.Entity) { w.Tick() },
		"a row removed":   func(w *worldtest.Harness, e []world.Entity) { worldtest.Delete[hpComp](w, e[3]) },
		"an entity with no rows": func(w *worldtest.Harness, _ []world.Entity) {
			w.Spawn("owner")
		},
	}

	seen := map[uint64]string{base: "base"}

	for name, edit := range cases {
		digest := build(edit)
		assert.NotContains(t, seen, digest, "%s gives the digest of %s", name, seen[digest])

		seen[digest] = name
	}

	// Rows in another order: delete the first row, so the last takes its place, then put it back.
	swapped := build(func(w *worldtest.Harness, e []world.Entity) {
		worldtest.Delete[hpComp](w, e[0])
		worldtest.Set(w, e[0], hpComp{Current: 0})
	})
	assert.NotEqual(t, base, swapped, "the dense order is state")

	// The free list in another order.
	freeAB := build(func(w *worldtest.Harness, e []world.Entity) { w.Destroy(e[1]); w.Destroy(e[2]) })
	freeBA := build(func(w *worldtest.Harness, e []world.Entity) { w.Destroy(e[2]); w.Destroy(e[1]) })
	assert.NotEqual(t, freeAB, freeBA, "the free-list order is state: it decides the next ID")

	// An owner: two worlds that differ only in who owns the last entity.
	owned := func(owner world.Identity) uint64 {
		w := worldtest.New(t, mod)
		w.Spawn(owner, hpComp{Current: 1})

		return w.Digest()
	}
	assert.NotEqual(t, owned("p:a"), owned("p:b"))

	// A generation: a slot freed and taken again holds the same rows under a new ID.
	regen := build(func(w *worldtest.Harness, e []world.Entity) {
		w.Destroy(e[3])
		again := w.Spawn("owner", hpComp{Current: 3})
		require.Equal(t, e[3].Index(), again.Index())
		require.Equal(t, uint32(2), again.Generation())
	})
	assert.NotEqual(t, base, regen)
}

// Combining the index and generation with XOR before mixing used to give
// slot i at generation g the same hash as slot i^0x100 at generation g^1.
// The digest must distinguish states that swap those slots.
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

// The same operation can produce different NaN bits on amd64 and arm64.
// Build both patterns on every architecture and check that the digest and
// change tracking treat them as the same value, just as the encoder does.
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

// TestOutboxDigestCoversTheMessage: two outboxes are the same state only if they hold the same
// messages under the same IDs for the same destinations.
func TestOutboxDigestCoversTheMessage(t *testing.T) {
	t.Parallel()

	digest := func(ticks ...[]any) uint64 {
		shard := obShard(t)
		for _, bodies := range ticks {
			obTick(t, shard, bodies...)
		}

		// Bring every shard to the same tick number, so that only the outboxes can differ.
		for shard.TickNum() < 4 {
			obTick(t, shard)
		}

		return shard.Digest()
	}

	base := digest([]any{obSend{To: obHome, Text: "a"}})

	assert.Equal(t, base, digest([]any{obSend{To: obHome, Text: "a"}}))
	assert.NotEqual(t, base, digest([]any{obSend{To: obHome, Text: "b"}}), "another body")
	assert.NotEqual(t, base, digest([]any{obSend{To: obAway, Text: "a"}}), "another destination")
	assert.NotEqual(t, base, digest(nil, []any{obSend{To: obHome, Text: "a"}}), "another tick")
	assert.NotEqual(
		t,
		base,
		digest([]any{obSend{To: obHome, Bill: 1}, obSend{To: obHome, Text: "a"}}, []any{obAck(1, 0)}),
		"another sequence number",
	)
	assert.NotEqual(t, base, digest([]any{obSend{To: obHome, Text: "a"}}, []any{obAck(1, 0)}), "acknowledged")
}
