package world_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type rvJuggle struct {
	Target world.Entity
	Fail   bool
}

// rvJuggleSystem takes a row pointer before Each and keeps writing through it while commands
// delete the row and set it again.
type rvJuggleSystem struct {
	Cmds world.Cmds[rvJuggle]
	HP   world.Write[rvHP]
}

func (s rvJuggleSystem) Run(world.Tick) {
	var held *rvHP

	s.Cmds.Each(func(c world.Cmd[rvJuggle]) error {
		if held == nil {
			held = s.HP.Mut(c.Body.Target)
		}

		if c.Body.Fail {
			held.V = 1000

			s.HP.Delete(c.Body.Target)

			held.V = 2000

			return world.Reject("rv: no")
		}

		s.HP.Delete(c.Body.Target)

		held.V = 3000 // a write to a deleted row
		s.HP.Set(c.Body.Target, rvHP{V: 5})
		held.V++ // the row is back in the same place: the pointer writes to it

		return nil
	})
}

// TestPointerSurvivesDeleteAndSetInOneTick: the fuzz model stops writing through a
// pointer once its row was deleted. The implementation keeps a deleted row in place until commit,
// so a pointer taken earlier still names the row after Delete and Set. Writes through it are
// tracked, and a rejected command restores them.
func TestPointerSurvivesDeleteAndSetInOneTick(t *testing.T) {
	t.Parallel()

	mod := world.Module(
		"rv",
		world.Component[rvHP](),
		world.Command[rvJuggle](),
		world.System(rvJuggleSystem{}),
	)
	s := rvShard(t, mod)
	other := rvSpawn(t, s, "p:a", rvHP{V: 1})
	e := rvSpawn(t, s, "p:a", rvHP{V: 2})
	last := rvSpawn(t, s, "p:a", rvHP{V: 3})

	res, err := s.Tick(rvInputs(
		rvJuggle{Target: e, Fail: true},
		rvJuggle{Target: e},
		rvJuggle{Target: e, Fail: true},
	)...)
	require.NoError(t, err)
	require.Equal(t,
		[]world.ReplyCode{world.CodeRejected, world.CodeOK, world.CodeRejected},
		rvCodes(res))

	hp, ok := world.Get[rvHP](s, e)
	require.True(t, ok)
	assert.Equal(t, int64(6), hp.V)

	require.Len(t, res.Changes.Tables, 1)
	change := res.Changes.Tables[0]
	assert.Empty(t, change.Inserted)
	assert.Empty(t, change.Deleted)
	require.Len(t, change.Updated, 1)
	assert.Equal(t, e, change.Updated[0].Entity)
	assert.Equal(t, rvHP{V: 6}, *(*rvHP)(change.Updated[0].Ptr))
	assert.Equal(t, []world.Entity{other, e, last}, s.View().Table(0).Entities(), "the row kept its place")
	assert.Equal(t, s.Digest(), s.RecomputeDigest())

	// The same state reached by a plain write has the same digest.
	plain := rvShard(t, mod)
	rvSpawn(t, plain, "p:a", rvHP{V: 1})
	rvSpawn(t, plain, "p:a", rvHP{V: 6})
	rvSpawn(t, plain, "p:a", rvHP{V: 3})

	_, err = plain.Tick()
	require.NoError(t, err)
	assert.Equal(t, plain.Digest(), s.Digest())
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
