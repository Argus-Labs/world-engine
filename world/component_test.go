package world_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type mutGrowCmd struct {
	Existing world.Entity
	Count    int
}

type deleteAndResetCmd struct {
	Target world.Entity
	NewHP  int32
}

type mutGrowSystem struct {
	Cmds  world.Cmds[mutGrowCmd]
	HP    world.Write[hpComp]
	World world.Entities
}

func (s mutGrowSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[mutGrowCmd]) error {
		ptr := s.HP.Mut(c.Body.Existing)
		if ptr == nil {
			return world.Reject("missing")
		}

		// Force multiple page allocations while holding ptr.
		for range c.Body.Count {
			e := s.World.Spawn("sys")
			s.HP.Set(e, hpComp{Current: 1, Max: 1})
		}

		ptr.Current += 77

		return nil
	})
}

type deleteResetSystem struct {
	Cmds world.Cmds[deleteAndResetCmd]
	HP   world.Write[hpComp]
}

func (s deleteResetSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[deleteAndResetCmd]) error {
		s.HP.Delete(c.Body.Target)

		if s.HP.Has(c.Body.Target) {
			panic("deleted row must appear absent immediately")
		}

		s.HP.Set(c.Body.Target, hpComp{Current: c.Body.NewHP, Max: c.Body.NewHP})

		return nil
	})
}

func TestMutPointerStableAcrossTableGrowth(t *testing.T) {
	mod := world.Module("grow",
		world.Component[hpComp](world.Public),
		world.Command[mutGrowCmd](),
		world.System(mutGrowSystem{}),
	)

	w := worldtest.New(t, mod)
	e := w.Spawn("p1", hpComp{Current: 10, Max: 100})

	res := w.Send(w.Player("p1"), mutGrowCmd{Existing: e, Count: 300})
	w.Tick()

	require.NoError(t, res.Err())

	hp, ok := worldtest.Get[hpComp](w, e)
	require.True(t, ok)
	assert.Equal(t, int32(87), hp.Current)
}

func TestDeleteThenSetInSameSystem(t *testing.T) {
	mod := world.Module("reset",
		world.Component[hpComp](world.Public),
		world.Command[deleteAndResetCmd](),
		world.System(deleteResetSystem{}),
	)

	w := worldtest.New(t, mod)
	e := w.Spawn("p1", hpComp{Current: 10, Max: 10})

	res := w.Send(w.Player("p1"), deleteAndResetCmd{Target: e, NewHP: 99})
	w.Tick()

	require.NoError(t, res.Err())

	hp, ok := worldtest.Get[hpComp](w, e)
	require.True(t, ok)
	assert.Equal(t, int32(99), hp.Current)
}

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
