package world_test

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/worldtest"
)

type posComp struct{ X, Y int32 }
type velComp struct{ DX, DY int32 }
type hpComp struct{ Current, Max int32 }
type tagComp struct{ Label string }
type listComp struct{ Items world.List[int] }
type counterSingleton struct{ Value int }

type damageReq struct {
	Target world.Entity
	Amount int32
}

type didDamage struct {
	Target world.Entity
	Amount int32
}

type spawnAndFailCmd struct {
	FailAfter bool
	Victim    world.Entity
}

type mutGrowCmd struct {
	Existing world.Entity
	Count    int
}

type deleteAndResetCmd struct {
	Target world.Entity
	NewHP  int32
}

type panicCmd struct {
	ShouldPanic bool
}

type sliceMutCmd struct {
	Target world.Entity
	Fail   bool
}

type moveSystem struct {
	Pos world.Write[posComp]
	Vel world.Read[velComp]
}

func (s moveSystem) Run(world.Tick) {
	for e, v := range s.Vel.All() {
		p := s.Pos.Mut(e)
		if p == nil {
			continue
		}

		p.X += v.DX
		p.Y += v.DY
	}
}

type regenSystem struct {
	HP   world.Write[hpComp]
	Tags world.Read[tagComp]
	Done world.Emit[didDamage]
}

func (s regenSystem) Run(world.Tick) {
	for e := range s.Tags.All() {
		cur, ok := s.HP.Get(e)
		if !ok || cur.Current >= cur.Max {
			continue
		}

		hp := s.HP.Mut(e)
		hp.Current++

		s.Done.Send(didDamage{Target: e, Amount: -1})
	}
}

type spawnRollbackSystem struct {
	Cmds    world.Cmds[spawnAndFailCmd]
	HP      world.Write[hpComp]
	Tags    world.Write[tagComp]
	Counter world.WriteSingleton[counterSingleton]
	Reqs    world.Send[damageReq]
	Events  world.Emit[didDamage]
	World   world.Entities
}

func (s spawnRollbackSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[spawnAndFailCmd]) error {
		spawned := s.World.Spawn(c.Sender)
		s.HP.Set(spawned, hpComp{Current: 42, Max: 42})
		s.Tags.Set(spawned, tagComp{Label: "temp"})
		s.Counter.Mut().Value += 10
		s.Reqs.Send(damageReq{Target: spawned, Amount: 5})
		s.Events.Send(didDamage{Target: spawned, Amount: 5})

		if !c.Body.Victim.IsZero() {
			if hp := s.HP.Mut(c.Body.Victim); hp != nil {
				hp.Current -= 10
			}

			s.World.Destroy(c.Body.Victim)
		}

		if c.Body.FailAfter {
			return world.Reject("rolled back")
		}

		return nil
	})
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

type panicSystem struct {
	Cmds world.Cmds[panicCmd]
}

func (s panicSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[panicCmd]) error {
		if c.Body.ShouldPanic {
			panic("boom")
		}

		return nil
	})
}

type sliceMutSystem struct {
	Cmds   world.Cmds[sliceMutCmd]
	Slices world.Write[listComp]
}

func (s sliceMutSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[sliceMutCmd]) error {
		sc := s.Slices.Mut(c.Body.Target)
		if sc == nil {
			return world.Reject("missing")
		}

		sc.Items.Set(0, 999)
		sc.Items.Append(888)

		if c.Body.Fail {
			return world.Reject("undo slice mutation")
		}

		return nil
	})
}

type countReqSystem struct {
	Reqs    world.Recv[damageReq]
	Counter world.WriteSingleton[counterSingleton]
}

func (s countReqSystem) Run(world.Tick) {
	for range s.Reqs.All() {
		s.Counter.Mut().Value++
	}
}

func TestGenerationalEntityIDsAndCascadeDestroy(t *testing.T) {
	mod := world.Module("core",
		world.Component[hpComp](world.Public),
		world.Component[tagComp](world.Private),
	)

	w := worldtest.New(t, mod)
	alice := w.Player("alice")
	e1 := w.Spawn(alice, hpComp{Current: 100, Max: 100}, tagComp{Label: "first"})

	assert.True(t, w.Alive(e1))
	assert.Equal(t, alice, w.World().Owner(e1))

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

func TestMutPointerStableAcrossTableGrowth(t *testing.T) {
	mod := world.Module("grow",
		world.Component[hpComp](world.Public),
		world.Command[mutGrowCmd](),
		world.System[mutGrowSystem](),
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
		world.System[deleteResetSystem](),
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

func TestCommandSavepointRollsBackEverything(t *testing.T) {
	mod := world.Module("sp",
		world.Component[hpComp](world.Public),
		world.Component[tagComp](world.Private),
		world.Singleton[counterSingleton](world.Private),
		world.Signal[damageReq](),
		world.Command[spawnAndFailCmd](),
		world.Event[didDamage](),
		world.System[spawnRollbackSystem](),
		world.System[countReqSystem](),
	)

	w := worldtest.New(t, mod)
	victim := w.Spawn("bob", hpComp{Current: 100, Max: 100})

	// Failing command spawns, writes, mutates singleton, emits signal & event, destroys victim.
	resFail := w.Send(w.Player("alice"), spawnAndFailCmd{FailAfter: true, Victim: victim})
	w.Tick()

	require.Error(t, resFail.Err())
	assert.True(t, world.IsRejection(resFail.Err()))

	// Victim is untouched and still alive.
	assert.True(t, w.Alive(victim))
	hp, ok := worldtest.Get[hpComp](w, victim)
	require.True(t, ok)
	assert.Equal(t, int32(100), hp.Current)

	// Singleton, signal downstream counter, emitted events, and ChangeSet all show zero trace.
	assert.Equal(t, 0, worldtest.GetSingleton[counterSingleton](w).Value)
	assert.Empty(t, worldtest.Events[didDamage](w))
	assert.Empty(t, w.Changes().Tables)
	assert.Empty(t, w.Changes().Singletons)
	assert.Empty(t, w.Changes().Events)

	// Now send a succeeding command in the next tick to prove state remained completely consistent.
	resOK := w.Send(w.Player("alice"), spawnAndFailCmd{FailAfter: false, Victim: victim})
	w.Tick()

	require.NoError(t, resOK.Err())
	assert.False(t, w.Alive(victim))
	assert.Equal(t, 11, worldtest.GetSingleton[counterSingleton](w).Value)
	assert.Len(t, worldtest.Events[didDamage](w), 1)
}

func TestCommandSavepointRollsBackSliceFields(t *testing.T) {
	mod := world.Module("slices",
		world.Component[listComp](world.Private),
		world.Command[sliceMutCmd](),
		world.System[sliceMutSystem](),
	)

	w := worldtest.New(t, mod)
	e := w.Spawn("p1", listComp{Items: world.ListOf(1, 2, 3)})

	res := w.Send(w.Player("p1"), sliceMutCmd{Target: e, Fail: true})
	w.Tick()

	require.Error(t, res.Err())

	got, ok := worldtest.Get[listComp](w, e)
	require.True(t, ok)
	assert.Equal(t, []int{1, 2, 3}, slices.Collect(got.Items.Values()))
}

func TestPanicRollsBackWholeTickAcrossSystems(t *testing.T) {
	mod := world.Module("panicmod",
		world.Component[hpComp](world.Public),
		world.Component[tagComp](world.Private),
		world.Singleton[counterSingleton](world.Private),
		world.Signal[damageReq](),
		world.Command[spawnAndFailCmd](),
		world.Command[panicCmd](),
		world.Event[didDamage](),
		world.System[spawnRollbackSystem](),
		world.System[countReqSystem](),
		world.System[panicSystem](),
	)

	w := worldtest.New(t, mod)
	victim := w.Spawn("bob", hpComp{Current: 100, Max: 100}, tagComp{Label: "keep"})

	// System 1 succeeds (spawns an entity, destroys victim, flushes cascade!), System 2 runs,
	// and System 3 panics: the ENTIRE tick must roll back.
	r1 := w.Send(w.Player("alice"), spawnAndFailCmd{FailAfter: false, Victim: victim})
	r2 := w.Send(w.Player("alice"), panicCmd{ShouldPanic: true})
	_, err := w.TickErr()

	require.ErrorIs(t, err, world.ErrTickAborted)
	require.ErrorIs(t, r1.Err(), world.ErrTickAborted)
	require.ErrorIs(t, r2.Err(), world.ErrTickAborted)
	assert.Equal(t, world.TickNum(0), w.TickNum())

	// Victim and BOTH its components are fully restored after the flushed cascade was rolled back.
	assert.True(t, w.Alive(victim))
	hp, okHP := worldtest.Get[hpComp](w, victim)
	require.True(t, okHP)
	assert.Equal(t, int32(100), hp.Current)

	tag, okTag := worldtest.Get[tagComp](w, victim)
	require.True(t, okTag)
	assert.Equal(t, "keep", tag.Label)

	assert.Equal(t, 0, worldtest.GetSingleton[counterSingleton](w).Value)
	assert.Empty(t, worldtest.Events[didDamage](w))

	// A subsequent normal tick works cleanly after the panic rollback.
	w.Tick()
	assert.Equal(t, world.TickNum(1), w.TickNum())
	assert.True(t, w.Alive(victim))
}

func TestRegistrationErrors(t *testing.T) {
	t.Run("undeclared component", func(t *testing.T) {
		mod := world.Module("bad",
			world.Component[posComp](),
			// velComp missing from manifest
			world.System[moveSystem](),
		)

		_, err := world.NewWithOptions(world.Options{}, mod)
		require.ErrorIs(t, err, world.ErrUndeclaredType)
	})

	t.Run("duplicate type across modules", func(t *testing.T) {
		m1 := world.Module("m1", world.Component[hpComp]())
		m2 := world.Module("m2", world.Component[hpComp]())

		_, err := world.NewWithOptions(world.Options{}, m1, m2)
		require.ErrorIs(t, err, world.ErrDuplicateType)
	})

	t.Run("duplicate module name", func(t *testing.T) {
		m1 := world.Module("dup", world.Component[hpComp]())
		m2 := world.Module("dup", world.Component[tagComp]())

		_, err := world.NewWithOptions(world.Options{}, m1, m2)
		require.ErrorIs(t, err, world.ErrDuplicateModule)
	})

	t.Run("unexported system handle field", func(t *testing.T) {
		mod := world.Module("unexp",
			world.Component[hpComp](),
			world.System[badUnexportedSys](),
		)

		_, err := world.NewWithOptions(world.Options{}, mod)
		require.ErrorIs(t, err, world.ErrUnexportedField)
	})

	t.Run("duplicate command handler", func(t *testing.T) {
		mod := world.Module("dupcmd",
			world.Command[panicCmd](),
			world.System[panicSystem](),
			world.System[secondPanicSystem](),
		)

		_, err := world.NewWithOptions(world.Options{}, mod)
		require.ErrorIs(t, err, world.ErrDuplicateCommandHandler)
	})

	t.Run("pointer component rejected", func(t *testing.T) {
		mod := world.Module("ptr", world.Component[*hpComp]())
		_, err := world.NewWithOptions(world.Options{}, mod)
		require.ErrorIs(t, err, world.ErrInvalidType)
	})
}

type badUnexportedSys struct {
	hp world.Read[hpComp]
}

func (s badUnexportedSys) Run(world.Tick) { _ = s.hp.Len() }

type secondPanicSystem struct {
	Cmds world.Cmds[panicCmd]
}

func (secondPanicSystem) Run(world.Tick) {}

// TestWaveAnalysisAndRepeatability replaces the spike's TestParallelMatchesSequentialExactly. The
// goroutine wave runner is gone, so there is no parallel mode to compare with; what remains is
// the wave analysis in Schedule, and the property the old test stood for: two shards given the
// same manifest and inputs agree on every tick's events, changes and state.
func TestWaveAnalysisAndRepeatability(t *testing.T) {
	// moveSystem writes posComp, reads velComp.
	// regenSystem writes hpComp, reads tagComp, emits didDamage.
	// Disjoint access sets -> the analysis puts both in one wave.
	mod := world.Module("sim",
		world.Component[posComp](world.Public),
		world.Component[velComp](world.Private),
		world.Component[hpComp](world.Public),
		world.Component[tagComp](world.Private),
		world.Event[didDamage](),
		world.System[moveSystem](),
		world.System[regenSystem](),
	)

	first := worldtest.New(t, mod)
	second := worldtest.New(t, mod)

	schedule := first.World().Schedule()
	require.Len(t, schedule, 2)
	assert.Equal(t, "sim.moveSystem", schedule[0].Name)
	assert.Equal(t, "sim.regenSystem", schedule[1].Name)
	assert.Equal(t, schedule[0].Wave, schedule[1].Wave)
	assert.Equal(t, []string{"sim.posComp"}, schedule[0].Writes)
	assert.Equal(t, []string{"sim.velComp"}, schedule[0].Reads)
	assert.Equal(t, []string{"sim.didDamage"}, schedule[1].Emits)

	const n = 200

	firstEntities := make([]world.Entity, n)
	secondEntities := make([]world.Entity, n)

	for i := range n {
		p := posComp{X: int32(i), Y: int32(-i)}
		v := velComp{DX: int32(i%5 + 1), DY: int32(i%3 - 1)}
		h := hpComp{Current: int32(i % 50), Max: 100}
		tg := tagComp{Label: "unit"}
		firstEntities[i] = first.Spawn("world", p, v, h, tg)
		secondEntities[i] = second.Spawn("world", p, v, h, tg)
	}

	for range 25 {
		first.Tick()
		second.Tick()

		assert.Equal(t, worldtest.Events[didDamage](first), worldtest.Events[didDamage](second))
		assert.Equal(t, first.Digest(), second.Digest())

		fc, sc := first.Changes(), second.Changes()
		assert.Equal(t, fc.Tick, sc.Tick)
		require.Len(t, sc.Tables, len(fc.Tables))

		for i := range fc.Tables {
			assert.Equal(t, fc.Tables[i].Name, sc.Tables[i].Name)
			assert.Equal(t, rowEntities(fc.Tables[i].Updated), rowEntities(sc.Tables[i].Updated))
			assert.Equal(t, fc.Tables[i].Deleted, sc.Tables[i].Deleted)
		}

		require.Len(t, sc.Events, len(fc.Events))

		for i := range fc.Events {
			assert.Equal(t, fc.Events[i].Name, sc.Events[i].Name)
			assert.Equal(t, fc.Events[i].Values(), sc.Events[i].Values())
		}
	}

	for i := range n {
		fp, _ := worldtest.Get[posComp](first, firstEntities[i])
		sp, _ := worldtest.Get[posComp](second, secondEntities[i])
		assert.Equal(t, fp, sp)

		fh, _ := worldtest.Get[hpComp](first, firstEntities[i])
		sh, _ := worldtest.Get[hpComp](second, secondEntities[i])
		assert.Equal(t, fh, sh)
	}
}

func rowEntities(rows []world.Row) []world.Entity {
	out := make([]world.Entity, len(rows))
	for i, row := range rows {
		out[i] = row.Entity
	}

	return out
}

func TestDirtyChangeSetAndWireIdentity(t *testing.T) {
	mod := world.Module("arena",
		world.Component[hpComp](world.Public),
		world.Component[tagComp](world.Owner),
		world.Event[didDamage](),
		world.System[regenSystem](),
	)

	w := worldtest.New(t, mod)
	e1 := w.Spawn("alice", hpComp{Current: 10, Max: 20}, tagComp{Label: "hurt"})
	e2 := w.Spawn("bob", hpComp{Current: 20, Max: 20}, tagComp{Label: "full"})

	// Check wire identity formatting.
	schema := w.World().Schema()

	names := make([]string, len(schema))
	for i, s := range schema {
		names[i] = s.Name
	}

	assert.True(t, slices.Contains(names, "arena.hpComp"))
	assert.True(t, slices.Contains(names, "arena.tagComp"))
	assert.True(t, slices.Contains(names, "arena.didDamage"))

	w.Tick()

	changes := w.Changes()
	assert.Equal(t, world.TickNum(1), changes.Tick)
	require.Len(t, changes.Tables, 1)
	assert.Equal(t, "arena.hpComp", changes.Tables[0].Name)
	assert.Equal(t, world.Public, changes.Tables[0].Visibility)
	assert.NotEqual(t, e1, e2)
	assert.Empty(t, changes.Tables[0].Inserted)
	assert.Equal(t, []world.Entity{e1}, rowEntities(changes.Tables[0].Updated))
	assert.Equal(t, hpComp{Current: 11, Max: 20}, *(*hpComp)(changes.Tables[0].Updated[0].Ptr))
	assert.Empty(t, changes.Tables[0].Deleted)

	require.Len(t, changes.Events, 1)
	assert.Equal(t, "arena.didDamage", changes.Events[0].Name)
	assert.Equal(t, 1, changes.Events[0].Count)
	assert.Equal(t, []any{didDamage{Target: e1, Amount: -1}}, changes.Events[0].Values())
}

func TestTickPlusRounding(t *testing.T) {
	mod := world.Module("clock", world.Component[hpComp]())
	_, err := world.NewWithOptions(world.Options{TickRate: 20}, mod)
	require.NoError(t, err)

	tk := world.Tick{Number: 10}
	assert.Equal(t, world.TickNum(70), tk.Plus(3*time.Second))
	assert.Equal(t, world.TickNum(11), tk.Plus(1*time.Millisecond))
	assert.Equal(t, world.TickNum(10), tk.Plus(0))
}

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

	// Guard against passing more than one template.
	bad := world.Module("badcfg",
		world.Component[hpComp](),
		world.System(configSys{Multiplier: 1}, configSys{Multiplier: 2}),
	)
	_, err := world.NewWithOptions(world.Options{}, bad)
	require.ErrorIs(t, err, world.ErrInvalidSystem)
	assert.NotErrorIs(t, err, world.ErrDuplicateType)
}
