package cardinal_test

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
)

type posComp struct{ X, Y int32 }
type velComp struct{ DX, DY int32 }
type hpComp struct{ Current, Max int32 }
type tagComp struct{ Label string }
type sliceComp struct{ Items []int }
type counterSingleton struct{ Value int }

type damageReq struct {
	Target cardinal.Entity
	Amount int32
}

type didDamage struct {
	Target cardinal.Entity
	Amount int32
}

type spawnAndFailCmd struct {
	FailAfter bool
	Victim    cardinal.Entity
}

type mutGrowCmd struct {
	Existing cardinal.Entity
	Count    int
}

type deleteAndResetCmd struct {
	Target cardinal.Entity
	NewHP  int32
}

type panicCmd struct {
	ShouldPanic bool
}

type sliceMutCmd struct {
	Target cardinal.Entity
	Fail   bool
}

type moveSystem struct {
	Pos cardinal.Write[posComp]
	Vel cardinal.Read[velComp]
}

func (s moveSystem) Run(cardinal.Tick) {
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
	HP   cardinal.Write[hpComp]
	Tags cardinal.Read[tagComp]
	Done cardinal.Emit[didDamage]
}

func (s regenSystem) Run(cardinal.Tick) {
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
	Cmds    cardinal.Cmds[spawnAndFailCmd]
	HP      cardinal.Write[hpComp]
	Tags    cardinal.Write[tagComp]
	Counter cardinal.WriteSingleton[counterSingleton]
	Reqs    cardinal.Send[damageReq]
	Events  cardinal.Emit[didDamage]
	World   cardinal.Entities
}

func (s spawnRollbackSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[spawnAndFailCmd]) error {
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
			return cardinal.Reject("rolled back")
		}

		return nil
	})
}

type mutGrowSystem struct {
	Cmds  cardinal.Cmds[mutGrowCmd]
	HP    cardinal.Write[hpComp]
	World cardinal.Entities
}

func (s mutGrowSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[mutGrowCmd]) error {
		ptr := s.HP.Mut(c.Body.Existing)
		if ptr == nil {
			return cardinal.Reject("missing")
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
	Cmds cardinal.Cmds[deleteAndResetCmd]
	HP   cardinal.Write[hpComp]
}

func (s deleteResetSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[deleteAndResetCmd]) error {
		s.HP.Delete(c.Body.Target)

		if s.HP.Has(c.Body.Target) {
			panic("deleted row must appear absent immediately")
		}

		s.HP.Set(c.Body.Target, hpComp{Current: c.Body.NewHP, Max: c.Body.NewHP})

		return nil
	})
}

type panicSystem struct {
	Cmds cardinal.Cmds[panicCmd]
}

func (s panicSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[panicCmd]) error {
		if c.Body.ShouldPanic {
			panic("boom")
		}

		return nil
	})
}

type sliceMutSystem struct {
	Cmds   cardinal.Cmds[sliceMutCmd]
	Slices cardinal.Write[sliceComp]
}

func (s sliceMutSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[sliceMutCmd]) error {
		sc := s.Slices.Mut(c.Body.Target)
		if sc == nil {
			return cardinal.Reject("missing")
		}

		sc.Items[0] = 999
		sc.Items = append(sc.Items, 888)

		if c.Body.Fail {
			return cardinal.Reject("undo slice mutation")
		}

		return nil
	})
}

type countReqSystem struct {
	Reqs    cardinal.Recv[damageReq]
	Counter cardinal.WriteSingleton[counterSingleton]
}

func (s countReqSystem) Run(cardinal.Tick) {
	for range s.Reqs.All() {
		s.Counter.Mut().Value++
	}
}

func TestGenerationalEntityIDsAndCascadeDestroy(t *testing.T) {
	mod := cardinal.Module("core",
		cardinal.Component[hpComp](cardinal.Public),
		cardinal.Component[tagComp](cardinal.Private),
	)

	w := cardinaltest.New(t, mod)
	alice := w.Player("alice")
	e1 := w.Spawn(alice, hpComp{Current: 100, Max: 100}, tagComp{Label: "first"})

	assert.True(t, w.Alive(e1))
	assert.Equal(t, alice, w.Shard().Owner(e1))

	w.Destroy(e1)
	assert.False(t, w.Alive(e1))

	_, okHP := cardinaltest.Get[hpComp](w, e1)
	_, okTag := cardinaltest.Get[tagComp](w, e1)

	assert.False(t, okHP)
	assert.False(t, okTag)

	// Next spawn reuses the slot with an incremented generation, so e1 never aliases e2.
	e2 := w.Spawn(alice, hpComp{Current: 50, Max: 50})
	assert.NotEqual(t, e1, e2)
	assert.False(t, w.Alive(e1))
	assert.True(t, w.Alive(e2))

	_, okOld := cardinaltest.Get[hpComp](w, e1)
	assert.False(t, okOld)

	hp2, okNew := cardinaltest.Get[hpComp](w, e2)
	require.True(t, okNew)
	assert.Equal(t, int32(50), hp2.Current)
}

func TestMutPointerStableAcrossTableGrowth(t *testing.T) {
	mod := cardinal.Module("grow",
		cardinal.Component[hpComp](cardinal.Public),
		cardinal.Command[mutGrowCmd](),
		cardinal.System[mutGrowSystem](),
	)

	w := cardinaltest.New(t, mod)
	e := w.Spawn("p1", hpComp{Current: 10, Max: 100})

	res := w.Send("p1", mutGrowCmd{Existing: e, Count: 300})
	w.Tick()

	require.NoError(t, res.Err())

	hp, ok := cardinaltest.Get[hpComp](w, e)
	require.True(t, ok)
	assert.Equal(t, int32(87), hp.Current)
}

func TestDeleteThenSetInSameSystem(t *testing.T) {
	mod := cardinal.Module("reset",
		cardinal.Component[hpComp](cardinal.Public),
		cardinal.Command[deleteAndResetCmd](),
		cardinal.System[deleteResetSystem](),
	)

	w := cardinaltest.New(t, mod)
	e := w.Spawn("p1", hpComp{Current: 10, Max: 10})

	res := w.Send("p1", deleteAndResetCmd{Target: e, NewHP: 99})
	w.Tick()

	require.NoError(t, res.Err())

	hp, ok := cardinaltest.Get[hpComp](w, e)
	require.True(t, ok)
	assert.Equal(t, int32(99), hp.Current)
}

func TestCommandSavepointRollsBackEverything(t *testing.T) {
	mod := cardinal.Module("sp",
		cardinal.Component[hpComp](cardinal.Public),
		cardinal.Component[tagComp](cardinal.Private),
		cardinal.Singleton[counterSingleton](cardinal.Private),
		cardinal.Signal[damageReq](),
		cardinal.Command[spawnAndFailCmd](),
		cardinal.Event[didDamage](),
		cardinal.System[spawnRollbackSystem](),
		cardinal.System[countReqSystem](),
	)

	w := cardinaltest.New(t, mod)
	victim := w.Spawn("bob", hpComp{Current: 100, Max: 100})

	// Failing command spawns, writes, mutates singleton, emits signal & event, destroys victim.
	resFail := w.Send("alice", spawnAndFailCmd{FailAfter: true, Victim: victim})
	w.Tick()

	require.Error(t, resFail.Err())
	assert.True(t, cardinal.IsRejection(resFail.Err()))

	// Victim is untouched and still alive.
	assert.True(t, w.Alive(victim))
	hp, ok := cardinaltest.Get[hpComp](w, victim)
	require.True(t, ok)
	assert.Equal(t, int32(100), hp.Current)

	// Singleton, signal downstream counter, emitted events, and ChangeSet all show zero trace.
	assert.Equal(t, 0, cardinaltest.GetSingleton[counterSingleton](w).Value)
	assert.Empty(t, cardinaltest.Events[didDamage](w))
	assert.Empty(t, w.Changes().Tables)
	assert.Empty(t, w.Changes().Singletons)
	assert.Empty(t, w.Changes().Events)

	// Now send a succeeding command in the next tick to prove state remained completely consistent.
	resOK := w.Send("alice", spawnAndFailCmd{FailAfter: false, Victim: victim})
	w.Tick()

	require.NoError(t, resOK.Err())
	assert.False(t, w.Alive(victim))
	assert.Equal(t, 11, cardinaltest.GetSingleton[counterSingleton](w).Value)
	assert.Len(t, cardinaltest.Events[didDamage](w), 1)
}

func TestCommandSavepointRollsBackSliceFields(t *testing.T) {
	mod := cardinal.Module("slices",
		cardinal.Component[sliceComp](cardinal.Private),
		cardinal.Command[sliceMutCmd](),
		cardinal.System[sliceMutSystem](),
	)

	w := cardinaltest.New(t, mod)
	e := w.Spawn("p1", sliceComp{Items: []int{1, 2, 3}})

	res := w.Send("p1", sliceMutCmd{Target: e, Fail: true})
	w.Tick()

	require.Error(t, res.Err())

	got, ok := cardinaltest.Get[sliceComp](w, e)
	require.True(t, ok)
	assert.Equal(t, []int{1, 2, 3}, got.Items)
}

func TestPanicRollsBackWholeTickAcrossSystems(t *testing.T) {
	mod := cardinal.Module("panicmod",
		cardinal.Component[hpComp](cardinal.Public),
		cardinal.Component[tagComp](cardinal.Private),
		cardinal.Singleton[counterSingleton](cardinal.Private),
		cardinal.Signal[damageReq](),
		cardinal.Command[spawnAndFailCmd](),
		cardinal.Command[panicCmd](),
		cardinal.Event[didDamage](),
		cardinal.System[spawnRollbackSystem](),
		cardinal.System[countReqSystem](),
		cardinal.System[panicSystem](),
	)

	w := cardinaltest.New(t, mod)
	victim := w.Spawn("bob", hpComp{Current: 100, Max: 100}, tagComp{Label: "keep"})

	// System 1 succeeds (spawns an entity, destroys victim, flushes cascade!), System 2 runs,
	// and System 3 panics: the ENTIRE tick must roll back.
	r1 := w.Send("alice", spawnAndFailCmd{FailAfter: false, Victim: victim})
	r2 := w.Send("alice", panicCmd{ShouldPanic: true})
	_, err := w.TickErr()

	require.ErrorIs(t, err, cardinal.ErrTickPanicked)
	require.ErrorIs(t, r1.Err(), cardinal.ErrTickPanicked)
	require.ErrorIs(t, r2.Err(), cardinal.ErrTickPanicked)
	assert.Equal(t, cardinal.TickNum(0), w.TickNum())

	// Victim and BOTH its components are fully restored after the flushed cascade was rolled back.
	assert.True(t, w.Alive(victim))
	hp, okHP := cardinaltest.Get[hpComp](w, victim)
	require.True(t, okHP)
	assert.Equal(t, int32(100), hp.Current)

	tag, okTag := cardinaltest.Get[tagComp](w, victim)
	require.True(t, okTag)
	assert.Equal(t, "keep", tag.Label)

	assert.Equal(t, 0, cardinaltest.GetSingleton[counterSingleton](w).Value)
	assert.Empty(t, cardinaltest.Events[didDamage](w))

	// A subsequent normal tick works cleanly after the panic rollback.
	w.Tick()
	assert.Equal(t, cardinal.TickNum(1), w.TickNum())
	assert.True(t, w.Alive(victim))
}

func TestRegistrationErrors(t *testing.T) {
	t.Run("undeclared component", func(t *testing.T) {
		mod := cardinal.Module("bad",
			cardinal.Component[posComp](),
			// velComp missing from manifest
			cardinal.System[moveSystem](),
		)

		_, err := cardinal.NewShard(cardinal.ShardOptions{}, mod)
		require.ErrorIs(t, err, cardinal.ErrUndeclaredType)
	})

	t.Run("duplicate type across modules", func(t *testing.T) {
		m1 := cardinal.Module("m1", cardinal.Component[hpComp]())
		m2 := cardinal.Module("m2", cardinal.Component[hpComp]())

		_, err := cardinal.NewShard(cardinal.ShardOptions{}, m1, m2)
		require.ErrorIs(t, err, cardinal.ErrDuplicateType)
	})

	t.Run("duplicate module name", func(t *testing.T) {
		m1 := cardinal.Module("dup", cardinal.Component[hpComp]())
		m2 := cardinal.Module("dup", cardinal.Component[tagComp]())

		_, err := cardinal.NewShard(cardinal.ShardOptions{}, m1, m2)
		require.ErrorIs(t, err, cardinal.ErrDuplicateModule)
	})

	t.Run("unexported system handle field", func(t *testing.T) {
		mod := cardinal.Module("unexp",
			cardinal.Component[hpComp](),
			cardinal.System[badUnexportedSys](),
		)

		_, err := cardinal.NewShard(cardinal.ShardOptions{}, mod)
		require.ErrorIs(t, err, cardinal.ErrUnexportedField)
	})

	t.Run("duplicate command handler", func(t *testing.T) {
		mod := cardinal.Module("dupcmd",
			cardinal.Command[panicCmd](),
			cardinal.System[panicSystem](),
			cardinal.System[secondPanicSystem](),
		)

		_, err := cardinal.NewShard(cardinal.ShardOptions{}, mod)
		require.ErrorIs(t, err, cardinal.ErrDuplicateCommandHandler)
	})

	t.Run("pointer component rejected", func(t *testing.T) {
		mod := cardinal.Module("ptr", cardinal.Component[*hpComp]())
		_, err := cardinal.NewShard(cardinal.ShardOptions{}, mod)
		require.ErrorIs(t, err, cardinal.ErrInvalidType)
	})
}

type badUnexportedSys struct {
	hp cardinal.Read[hpComp]
}

func (s badUnexportedSys) Run(cardinal.Tick) { _ = s.hp.Len() }

type secondPanicSystem struct {
	Cmds cardinal.Cmds[panicCmd]
}

func (secondPanicSystem) Run(cardinal.Tick) {}

func TestParallelMatchesSequentialExactly(t *testing.T) {
	// moveSystem writes posComp, reads velComp.
	// regenSystem writes hpComp, reads tagComp, emits didDamage.
	// Disjoint access sets -> scheduled into ONE parallel wave!
	mod := cardinal.Module("sim",
		cardinal.Component[posComp](cardinal.Public),
		cardinal.Component[velComp](cardinal.Private),
		cardinal.Component[hpComp](cardinal.Public),
		cardinal.Component[tagComp](cardinal.Private),
		cardinal.Event[didDamage](),
		cardinal.System[moveSystem](),
		cardinal.System[regenSystem](),
	)

	seq := cardinaltest.NewWithOptions(t, cardinal.ShardOptions{Parallel: false}, mod)
	par := cardinaltest.NewWithOptions(t, cardinal.ShardOptions{Parallel: true}, mod)

	// Confirm the wave scheduler actually grouped both systems into one parallel wave.
	waves := par.Shard().Schedule()
	require.Len(t, waves, 1)
	assert.Equal(t, []string{"sim.moveSystem", "sim.regenSystem"}, waves[0])

	const n = 200

	seqEntities := make([]cardinal.Entity, n)
	parEntities := make([]cardinal.Entity, n)

	for i := range n {
		p := posComp{X: int32(i), Y: int32(-i)}
		v := velComp{DX: int32(i%5 + 1), DY: int32(i%3 - 1)}
		h := hpComp{Current: int32(i % 50), Max: 100}
		tg := tagComp{Label: "unit"}
		seqEntities[i] = seq.Spawn("world", p, v, h, tg)
		parEntities[i] = par.Spawn("world", p, v, h, tg)
	}

	for range 25 {
		seq.Tick()
		par.Tick()

		assert.Equal(t, cardinaltest.Events[didDamage](seq), cardinaltest.Events[didDamage](par))

		sc, pc := seq.Changes(), par.Changes()
		assert.Equal(t, sc.Tick, pc.Tick)
		assert.Equal(t, sc.Tables, pc.Tables)
		assert.Equal(t, sc.Singletons, pc.Singletons)
		require.Len(t, pc.Events, len(sc.Events))

		for i := range sc.Events {
			assert.Equal(t, sc.Events[i].Name, pc.Events[i].Name)
			assert.Equal(t, sc.Events[i].Values(), pc.Events[i].Values())
		}
	}

	for i := range n {
		sp, _ := cardinaltest.Get[posComp](seq, seqEntities[i])
		pp, _ := cardinaltest.Get[posComp](par, parEntities[i])
		assert.Equal(t, sp, pp)

		sh, _ := cardinaltest.Get[hpComp](seq, seqEntities[i])
		ph, _ := cardinaltest.Get[hpComp](par, parEntities[i])
		assert.Equal(t, sh, ph)
	}
}

func TestDirtyChangeSetAndWireIdentity(t *testing.T) {
	mod := cardinal.Module("arena",
		cardinal.Component[hpComp](cardinal.Public),
		cardinal.Component[tagComp](cardinal.Owner),
		cardinal.Event[didDamage](),
		cardinal.System[regenSystem](),
	)

	w := cardinaltest.New(t, mod)
	e1 := w.Spawn("alice", hpComp{Current: 10, Max: 20}, tagComp{Label: "hurt"})
	e2 := w.Spawn("bob", hpComp{Current: 20, Max: 20}, tagComp{Label: "full"})

	// Check wire identity formatting.
	schema := w.Shard().Schema()

	names := make([]string, len(schema))
	for i, s := range schema {
		names[i] = s.Name
	}

	assert.True(t, slices.Contains(names, "arena.hpComp"))
	assert.True(t, slices.Contains(names, "arena.tagComp"))
	assert.True(t, slices.Contains(names, "arena.didDamage"))

	w.Tick()

	changes := w.Changes()
	assert.Equal(t, cardinal.TickNum(1), changes.Tick)
	require.Len(t, changes.Tables, 1)
	assert.Equal(t, "arena.hpComp", changes.Tables[0].Name)
	assert.Equal(t, cardinal.Public, changes.Tables[0].Visibility)
	assert.NotEqual(t, e1, e2)
	assert.Equal(t, []cardinal.Entity{e1}, changes.Tables[0].Upserted)
	assert.Empty(t, changes.Tables[0].Deleted)

	require.Len(t, changes.Events, 1)
	assert.Equal(t, "arena.didDamage", changes.Events[0].Name)
	assert.Equal(t, 1, changes.Events[0].Count)
	assert.Equal(t, []any{didDamage{Target: e1, Amount: -1}}, changes.Events[0].Values())
}

func TestTickPlusRounding(t *testing.T) {
	mod := cardinal.Module("clock", cardinal.Component[hpComp]())
	_, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: 20}, mod)
	require.NoError(t, err)

	tk := cardinal.Tick{Number: 10}
	assert.Equal(t, cardinal.TickNum(70), tk.Plus(3*time.Second))
	assert.Equal(t, cardinal.TickNum(11), tk.Plus(1*time.Millisecond))
	assert.Equal(t, cardinal.TickNum(10), tk.Plus(0))
}

type configSys struct {
	Multiplier int32
	HP         cardinal.Write[hpComp]
}

func (s configSys) Run(cardinal.Tick) {
	for e := range s.HP.All() {
		hp := s.HP.Mut(e)
		hp.Current *= s.Multiplier
	}
}

func TestSystemConfigInjection(t *testing.T) {
	mod := cardinal.Module("cfg",
		cardinal.Component[hpComp](),
		cardinal.System(configSys{Multiplier: 3}),
	)

	w := cardinaltest.New(t, mod)
	e := w.Spawn("p1", hpComp{Current: 7, Max: 100})
	w.Tick()

	hp, ok := cardinaltest.Get[hpComp](w, e)
	require.True(t, ok)
	assert.Equal(t, int32(21), hp.Current)

	// Guard against passing more than one template.
	bad := cardinal.Module("badcfg",
		cardinal.Component[hpComp](),
		cardinal.System(configSys{Multiplier: 1}, configSys{Multiplier: 2}),
	)
	_, err := cardinal.NewShard(cardinal.ShardOptions{}, bad)
	require.ErrorIs(t, err, cardinal.ErrInvalidSystem)
	assert.NotErrorIs(t, err, cardinal.ErrDuplicateType)
}
