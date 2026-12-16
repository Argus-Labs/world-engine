package world_test

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

func TestGenerationalEntityIDsAndCascadeDestroy(t *testing.T) {
	mod := world.Module("core",
		world.Component[hpComp](world.Public),
		world.Component[tagComp](world.Private),
	)

	w := worldtest.New(t, mod)
	alice := w.Player("alice")
	e1 := w.Spawn(alice, hpComp{Current: 100, Max: 100}, tagComp{Label: "first"})

	assert.True(t, w.Alive(e1))
	assert.Equal(t, alice, w.Owner(e1))

	w.Destroy(e1)
	assert.False(t, w.Alive(e1))

	_, okHP := worldtest.Get[hpComp](w, e1)
	_, okTag := worldtest.Get[tagComp](w, e1)

	assert.False(t, okHP)
	assert.False(t, okTag)

	// Next spawn reuses the slot with an incremented generation, so e1 never aliases e2.
	e2 := w.Spawn(alice, hpComp{Current: 50, Max: 50})
	assert.NotEqual(t, e1, e2)
	assert.False(t, w.Alive(e1))
	assert.True(t, w.Alive(e2))

	_, okOld := worldtest.Get[hpComp](w, e1)
	assert.False(t, okOld)

	hp2, okNew := worldtest.Get[hpComp](w, e2)
	require.True(t, okNew)
	assert.Equal(t, int32(50), hp2.Current)
}

const (
	rvStepDelete uint8 = iota
	rvStepDestroy
	rvStepSpawn
)

type rvStep struct {
	Kind uint8
	E    world.Entity
}

type rvScript struct{ Steps world.List[rvStep] }

type rvSpawned struct{ E world.Entity }

type rvScriptSystem struct {
	Cmds world.Cmds[rvScript]
	HP   world.Write[rvHP]
	Ents world.Entities
	Out  world.Emit[rvSpawned]
}

func (s rvScriptSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[rvScript]) error {
		for step := range c.Body.Steps.Values() {
			switch step.Kind {
			case rvStepDelete:
				s.HP.Delete(step.E)
			case rvStepDestroy:
				s.Ents.Destroy(step.E)
			case rvStepSpawn:
				e := s.Ents.Spawn("p:new")
				s.HP.Set(e, rvHP{V: 100})
				s.Out.Send(rvSpawned{E: e})
			}
		}

		return nil
	})
}

// TestCompactionAndSlotReuseOrderByHand pins dense order and entity IDs to values
// worked out by hand from the plan, not from another run of the implementation: "Compact
// tombstoned rows by swap-remove in tombstone order", then free the slots; "An ID is never reused
// inside a tick"; a freed slot comes back one generation later. The order in which freed slots are
// reused is the one view.go documents: the last entry of the free list is the next one taken.
func TestCompactionAndSlotReuseOrderByHand(t *testing.T) {
	t.Parallel()

	s := rvShard(t, world.Module("rv",
		world.Component[rvHP](),
		world.Command[rvScript](),
		world.Event[rvSpawned](),
		world.System(rvScriptSystem{}),
	))

	var e [6]world.Entity
	for i := range e {
		e[i] = rvSpawn(t, s, "p:a", rvHP{V: int64(i)})
		require.Equal(t, rvEnt(uint32(i), 1), e[i])
	}

	run := func(steps ...rvStep) (world.ChangeSet, []world.Entity) {
		res, err := s.Tick(rvInputs(rvScript{Steps: world.ListOf(steps...)})...)
		require.NoError(t, err)
		require.Equal(t, []world.ReplyCode{world.CodeOK}, rvCodes(res))
		require.Equal(t, s.Digest(), s.RecomputeDigest())

		var spawned []world.Entity
		for _, ev := range world.EventsOf[rvSpawned](res.Changes) {
			spawned = append(spawned, ev.E)
		}

		return res.Changes, spawned
	}

	dense := func() []world.Entity { return slices.Clone(s.View().Table(0).Entities()) }
	del := func(e world.Entity) rvStep { return rvStep{Kind: rvStepDelete, E: e} }
	destroy := func(e world.Entity) rvStep { return rvStep{Kind: rvStepDestroy, E: e} }
	spawn := rvStep{Kind: rvStepSpawn}

	// [e0 e1 e2 e3 e4 e5], delete e1, e4, e0 in that order:
	//   e1 out, last (e5) takes its place: [e0 e5 e2 e3 e4]
	//   e4 out, it is last:                [e0 e5 e2 e3]
	//   e0 out, last (e3) takes its place: [e3 e5 e2]
	cs, _ := run(del(e[1]), del(e[4]), del(e[0]))
	assert.Equal(t, []world.Entity{e[3], e[5], e[2]}, dense())
	require.Len(t, cs.Tables, 1)
	assert.ElementsMatch(t, []world.Entity{e[1], e[4], e[0]}, cs.Tables[0].Deleted)
	assert.Empty(t, cs.Destroyed, "deleting a row does not destroy its entity")
	assert.Empty(t, s.View().FreeList())

	// Destroy e2, e5, e3 and spawn once, all in one tick. No slot is free yet, so the spawn takes a
	// new slot, 6. During the tick the table is [e3 e5 e2 n6]; the rows go in destroy order:
	//   e2 out, last (n6) takes its place: [e3 e5 n6]
	//   e5 out, last (n6) takes its place: [e3 n6]
	//   e3 out, last (n6) takes its place: [n6]
	// and the slots are freed in destroy order: free list [2 5 3].
	cs, spawned := run(destroy(e[2]), destroy(e[5]), spawn, destroy(e[3]))
	n6 := rvEnt(6, 1)
	assert.Equal(t, []world.Entity{n6}, spawned, "an ID freed in this tick is not reused in it")
	assert.Equal(t, []world.Entity{n6}, dense())
	assert.Equal(t, []uint32{2, 5, 3}, s.View().FreeList())
	assert.Equal(t, []world.Entity{n6}, cs.Spawned)
	assert.ElementsMatch(t, []world.Entity{e[2], e[5], e[3]}, cs.Destroyed)

	for _, old := range []world.Entity{e[2], e[5], e[3]} {
		assert.False(t, s.Alive(old))
		assert.Equal(t, uint32(2), s.View().EntitySlot(int(old.Index())).Generation)
	}

	// Four spawns: the free list from its end, one generation on, then a new slot.
	_, spawned = run(spawn, spawn, spawn, spawn)
	assert.Equal(t, []world.Entity{rvEnt(3, 2), rvEnt(5, 2), rvEnt(2, 2), rvEnt(7, 1)}, spawned)
	assert.Empty(t, s.View().FreeList())
	assert.Equal(t, []world.Entity{n6, rvEnt(3, 2), rvEnt(5, 2), rvEnt(2, 2), rvEnt(7, 1)}, dense())

	// Destroy 5v2, spawn (a new slot, 8), and destroy that one too, in one tick. The entity that
	// lived and died inside the tick is reported nowhere, and its slot still moves on a generation.
	// [n6 3v2 5v2 2v2 7v1 8v1]: 5v2 out, last (8v1) in: [n6 3v2 8v1 2v2 7v1]; 8v1 out, last (7v1) in.
	cs, spawned = run(destroy(rvEnt(5, 2)), spawn, destroy(rvEnt(8, 1)))
	assert.Equal(t, []world.Entity{rvEnt(8, 1)}, spawned)
	assert.Empty(t, cs.Spawned)
	assert.Equal(t, []world.Entity{rvEnt(5, 2)}, cs.Destroyed)
	assert.Equal(t, []uint32{5, 8}, s.View().FreeList())
	require.Len(t, cs.Tables, 1)
	assert.Empty(t, cs.Tables[0].Inserted)
	assert.Equal(t, []world.Entity{rvEnt(5, 2)}, cs.Tables[0].Deleted)
	assert.Equal(t, []world.Entity{n6, rvEnt(3, 2), rvEnt(7, 1), rvEnt(2, 2)}, dense())

	_, spawned = run(spawn, spawn)
	assert.Equal(t, []world.Entity{rvEnt(8, 2), rvEnt(5, 3)}, spawned)
}

// TestEntityGenerationInLowWord: an Entity is index<<32 | generation, generations start at 1.
// The spike had the generation in the high word.
func TestEntityGenerationInLowWord(t *testing.T) {
	mod := world.Module("m", world.Component[hpComp]())
	w := worldtest.New(t, mod)

	first := w.Spawn("owner")
	second := w.Spawn("owner")

	assert.Equal(t, uint64(1), uint64(first)&0xFFFFFFFF, "generation 1 is the low word")
	assert.Equal(t, uint64(0), uint64(first)>>32, "index 0 is the high word")
	assert.Equal(t, world.Entity(1<<32|1), second)

	assert.Equal(t, uint32(1), second.Index())
	assert.Equal(t, uint32(1), second.Generation())
	assert.Equal(t, "1v1", second.String())
	assert.False(t, second.IsZero())
	assert.True(t, world.Entity(0).IsZero())
	assert.False(t, w.Alive(world.Entity(0)), "the zero Entity is never valid")

	// A reused slot keeps its index and gets the next generation.
	w.Destroy(second)
	third := w.Spawn("owner")
	assert.Equal(t, uint32(1), third.Index())
	assert.Equal(t, uint32(2), third.Generation())
	assert.Equal(t, "1v2", third.String())
	assert.False(t, w.Alive(second))

	// Truncating to 32 bits keeps the generation, so two entities collide at once, not on reuse.
	assert.Equal(t, uint32(first), uint32(second))
}

// TestGenerationRetire: a slot whose generation cannot grow is never used again, so an old ID
// can never come back to life.
func TestGenerationRetire(t *testing.T) {
	t.Parallel()

	src := validSource()
	src.slots[2].Generation = math.MaxUint32
	src.rows["ld.hpComp"] = []fakeRow{{ent(2, math.MaxUint32), hpComp{Current: 2}}}

	shard, err := world.New(loadModule())
	require.NoError(t, err)
	require.NoError(t, shard.Load(src))

	last := ent(2, math.MaxUint32)
	require.True(t, shard.Alive(last))

	shard.Destroy(last)

	slot := shard.View().EntitySlot(2)
	assert.True(t, slot.Retired)
	assert.False(t, slot.Alive)
	assert.Equal(t, uint32(math.MaxUint32), slot.Generation)
	assert.Equal(t, []uint32{3, 1}, shard.View().FreeList(), "a retired slot is not on the free list")
	assert.False(t, shard.Alive(last))
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())

	// The free slots are used, then new ones: slot 2 is skipped for good.
	for _, want := range []world.Entity{ent(1, 2), ent(3, 5), ent(6, 1)} {
		got, spawnErr := shard.Spawn("next")
		require.NoError(t, spawnErr)
		assert.Equal(t, want, got)
	}

	// A retired slot survives a round trip.
	twin, err := world.New(loadModule())
	require.NoError(t, err)
	require.NoError(t, twin.Load(shard.View()))
	assert.True(t, twin.View().EntitySlot(2).Retired)
	assert.Equal(t, shard.Digest(), twin.Digest())
}

type deadWriteSystem struct {
	HP    world.Write[hpComp]
	World world.Entities
}

func (s deadWriteSystem) Run(world.Tick) {
	for e := range s.HP.All() {
		s.World.Destroy(e)
		s.HP.Set(e, hpComp{Current: 1}) // dropped: e is no longer alive
	}

	s.HP.Set(world.Entity(0), hpComp{})    // the zero Entity is never alive
	s.HP.Set(ent(500, 1), hpComp{})        // nor is one that never existed
	s.HP.Delete(ent(500, 1))               // deleting nothing is fine
	s.HP.Urgent(ent(500, 1))               // so is marking nothing
	s.World.Destroy(ent(500, 1))           // and destroying nothing
	_ = s.World.Owner(ent(500, 1))         // an owner of nothing is ""
	_, _ = s.HP.Get(world.Entity(1 << 62)) // a wild index is just absent
}

// TestWritesToDeadEntitiesAreDropped: writing to an entity that is not alive does nothing, and is
// counted so a host can report it.
func TestWritesToDeadEntitiesAreDropped(t *testing.T) {
	t.Parallel()

	shard, err := world.New(world.Module("m", world.Component[hpComp](), world.System(deadWriteSystem{})))
	require.NoError(t, err)

	e, err := shard.Spawn("p", hpComp{Current: 5})
	require.NoError(t, err)

	res, err := shard.Tick()
	require.NoError(t, err)

	assert.Equal(t, uint64(3), shard.DroppedWrites())
	assert.False(t, shard.Alive(e))
	assert.Equal(t, []world.Entity{e}, res.Changes.Destroyed)
	assert.Equal(t, []world.Entity{e}, changeOf(res, "m.hpComp").Deleted)
	assert.Zero(t, shard.View().Table(0).Len())

	// From outside a tick the caller is told.
	require.ErrorIs(t, world.Set(shard, e, hpComp{}), world.ErrInvalidEntity)
	require.ErrorIs(t, world.Set(shard, e, tagComp{}), world.ErrUnregisteredComponent)
	require.ErrorIs(t, world.Delete[tagComp](shard, e), world.ErrUnregisteredComponent)
	require.ErrorIs(t, world.SetSingleton(shard, counterSingleton{}), world.ErrUnregisteredSingleton)

	_, err = shard.Spawn("p", tagComp{})
	require.ErrorIs(t, err, world.ErrUnregisteredComponent)
	assert.Equal(t, 1, shard.View().EntitySlots(), "a spawn with a bad component leaves no entity behind")

	_, ok := world.GetSingleton[counterSingleton](shard)
	assert.False(t, ok)
}

func TestEntityFromSlot(t *testing.T) {
	t.Parallel()

	e := world.EntityFromSlot(12, 3)
	assert.Equal(t, uint32(12), e.Index())
	assert.Equal(t, uint32(3), e.Generation())
	assert.Equal(t, "12v3", e.String())
	assert.False(t, e.IsZero())
	assert.True(t, world.EntityFromSlot(0, 0).IsZero())
}
