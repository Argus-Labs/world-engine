package cardinal_test

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type dxPos struct{ X, Y int }
type dxVel struct{ VX, VY int }
type dxHP struct{ V int }
type dxTag struct{ Label string }
type dxConfig struct{ Gravity float64 }

type dxPlayerCmd struct{ Delta int }
type dxShardCmd struct{ Value int }
type dxBothCmd struct{ Note string }
type dxRemoteCmd struct{ Msg string }
type dxEvent struct{ Msg string }
type dxSysEvent struct{ Amount int }

type dxEmbeddedHandles struct {
	HP cardinal.Component[dxHP]
}

type dxAutoSystem struct {
	dxEmbeddedHandles

	Pos       cardinal.Component[dxPos]
	Cfg       cardinal.Singleton[dxConfig]
	PlayerCmd cardinal.Command[dxPlayerCmd]
	Evt       cardinal.Event[dxEvent]
	SysEvt    cardinal.SystemEvent[dxSysEvent]
	Remote    cardinal.RemoteCommand[dxRemoteCmd]
	Movers    cardinal.PairQuery[dxPos, dxVel]
	ExactPair cardinal.PairQuery[dxPos, dxVel] `cardinal:"exact"`
	Triples   cardinal.TripleQuery[dxPos, dxVel, dxHP]
	Quads     cardinal.QuadQuery[dxPos, dxVel, dxHP, dxTag]
	AllEnts   cardinal.EntityQuery
	Skipped   cardinal.Component[dxTag] `cardinal:"-"`
	Custom    cardinal.PairQuery[dxPos, dxVel]

	exactSeen   int
	customSeen  int
	eventsSeen  int
	cmdsHandled int
}

func (s *dxAutoSystem) Run(_ *cardinal.World) {
	s.exactSeen = s.ExactPair.Count()
	s.customSeen = s.Custom.Count()

	for range s.SysEvt.All() {
		s.eventsSeen++
	}

	for cmd := range s.PlayerCmd.All() {
		s.cmdsHandled++
		s.Evt.SendTo(cmd.PlayerID(), dxEvent{Msg: "ok"})
		s.Remote.Send(dxRemoteCmd{Msg: "fwd"})
		s.Cfg.Get().Gravity += float64(cmd.Payload.Delta)
	}
}

func TestAutoWiring_AllHandlesAndTags(t *testing.T) {
	t.Parallel()

	var sys *dxAutoSystem

	remoteTarget := cardinal.OtherWorld{Project: "demo", ShardID: "chat"}

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		pos := w.RegisterComponent[dxPos]()
		vel := w.RegisterComponent[dxVel]()
		hp := w.RegisterComponent[dxHP]()
		w.RegisterComponent[dxTag]()
		w.RegisterSingleton[dxConfig]()
		w.RegisterCommand[dxPlayerCmd](cardinal.FromPlayers)
		w.RegisterEvent[dxEvent]()
		w.RegisterSystemEvent[dxSysEvent]()
		w.RegisterRemoteCommand[dxRemoteCmd](remoteTarget)

		sys = &dxAutoSystem{
			// Pre-populated custom query must be preserved untouched.
			Custom: cardinal.Query2(pos, vel).Without(hp),
		}
		w.RegisterSystem(sys)
	})

	// Skipped field remains zero.
	assert.Panics(t, func() { _ = sys.Skipped.Name() })

	// Seed entities: one with Pos+Vel (matches exact & custom), one with Pos+Vel+HP (not exact, not custom).
	w.Spawn(sys.Pos.With(dxPos{X: 1}), w.Component[dxVel]().With(dxVel{VX: 2}))
	w.Spawn(sys.Pos.With(dxPos{X: 3}), w.Component[dxVel]().With(dxVel{VX: 4}), sys.HP.With(dxHP{V: 10}))

	w.SendCommand("alice", dxPlayerCmd{Delta: 5})
	w.SendSystemEvent(dxSysEvent{Amount: 7})
	w.Tick()

	assert.Equal(t, 1, sys.exactSeen)
	assert.Equal(t, 1, sys.customSeen)
	assert.Equal(t, 1, sys.eventsSeen)
	assert.Equal(t, 1, sys.cmdsHandled)
	assert.InDelta(t, 5.0, w.Singleton[dxConfig]().Get().Gravity, 1e-9)
	assert.Equal(
		t,
		[]cardinaltest.Sent[dxEvent]{{Recipient: "alice", Payload: dxEvent{Msg: "ok"}}},
		w.Events[dxEvent](),
	)
	assert.Equal(t, []cardinaltest.ShardCommand[dxRemoteCmd]{{
		To:      remoteTarget,
		Payload: dxRemoteCmd{Msg: "fwd"},
	}}, w.ShardCommands[dxRemoteCmd]())
}

type dxOneOffSystem struct {
	HP     cardinal.Component[dxHP]
	SysEvt cardinal.SystemEvent[dxSysEvent]
}

func (s *dxOneOffSystem) Run(w *cardinal.World) {
	for evt := range s.SysEvt.All() {
		w.Spawn(s.HP.With(dxHP{V: evt.Amount}))
	}
}

func TestAutoWiring_TestWorldRunSystem(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterComponent[dxHP]()
		w.RegisterSystemEvent[dxSysEvent]()
	})

	w.SendSystemEvent(dxSysEvent{Amount: 42})
	w.RunSystem(&dxOneOffSystem{})

	assert.Equal(t, []dxHP{{V: 42}}, w.Component[dxHP]().Values())
}

type dxValueSystem struct {
	HP cardinal.Component[dxHP]
}

func (dxValueSystem) Run(*cardinal.World) {}

type dxBadTagSystem struct {
	Q cardinal.PairQuery[dxPos, dxVel] `cardinal:"excat"`
}

func (*dxBadTagSystem) Run(*cardinal.World) {}

func newTestProdWorld(t *testing.T, tickRate float64) *cardinal.World {
	t.Helper()

	debug := false
	w, err := cardinal.NewWorld(cardinal.WorldOptions{
		Project:             "test",
		ShardID:             "0",
		TickRate:            tickRate,
		SnapshotRate:        10,
		SnapshotStorageType: snapshot.StorageTypeNop,
		Debug:               &debug,
	})
	require.NoError(t, err)

	return w
}

// dxWorldEmbeddingSystem embeds *World, whose unexported fields include a handle that is zero
// until a command declares Senders.
type dxWorldEmbeddingSystem struct {
	*cardinal.World

	HP cardinal.Component[dxHP]
}

func (*dxWorldEmbeddingSystem) Run(*cardinal.World) {}

// TestAutoWiring_SkipsOtherPackagesUnexportedFields: binding neither binds nor rejects unexported
// fields declared in another package, here the World behind an embedded pointer.
func TestAutoWiring_SkipsOtherPackagesUnexportedFields(t *testing.T) {
	t.Parallel()

	w := newTestProdWorld(t, 1)
	hp := w.RegisterComponent[dxHP]()

	sys := &dxWorldEmbeddingSystem{World: w}

	require.NotPanics(t, func() { w.RegisterSystem(sys) })
	assert.Equal(t, hp, sys.HP)
}

func TestAutoWiring_ErrorsFailFast(t *testing.T) {
	t.Parallel()

	t.Run("unregistered component panics with system and field name", func(t *testing.T) {
		t.Parallel()

		w := newTestProdWorld(t, 1)

		assert.PanicsWithError(t,
			"cardinal: binding *cardinal_test.dxOneOffSystem.HP: component dxHP: component is not registered",
			func() { w.RegisterSystem(&dxOneOffSystem{}) },
		)
	})

	t.Run("value system with unbound handle panics clearly", func(t *testing.T) {
		t.Parallel()

		w := newTestProdWorld(t, 1)
		w.RegisterComponent[dxHP]()

		assert.Panics(t, func() { w.RegisterSystem(dxValueSystem{}) })
	})

	t.Run("unknown struct tag panics", func(t *testing.T) {
		t.Parallel()

		w := newTestProdWorld(t, 1)
		w.RegisterComponent[dxPos]()
		w.RegisterComponent[dxVel]()

		assert.Panics(t, func() { w.RegisterSystem(&dxBadTagSystem{}) })
	})
}

func TestSpawnApplyAndBundle(t *testing.T) {
	t.Parallel()

	w1 := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterComponent[dxPos]()
		w.RegisterComponent[dxVel]()
		w.RegisterComponent[dxHP]()
	})
	w2 := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterComponent[dxHP]()
	})

	pos := w1.Component[dxPos]()
	vel := w1.Component[dxVel]()
	hp := w1.Component[dxHP]()
	otherHP := w2.Component[dxHP]()

	prefab := cardinal.BundleOf(pos.With(dxPos{X: 10, Y: 20}), nil, vel.With(dxVel{VX: 1, VY: -1}))
	eid := w1.Spawn(prefab, nil)

	assert.Equal(t, dxPos{X: 10, Y: 20}, *pos.MustGet(eid))
	assert.Equal(t, dxVel{VX: 1, VY: -1}, *vel.MustGet(eid))
	assert.False(t, hp.Has(eid))

	w1.Apply(eid, hp.With(dxHP{V: 99}), nil)
	assert.Equal(t, dxHP{V: 99}, *hp.MustGet(eid))

	// Cross-world bundle in Spawn cleans up the partially created entity.
	before := w1.Entities().Count()

	assert.Panics(t, func() {
		w1.Spawn(pos.With(dxPos{X: 7}), otherHP.With(dxHP{V: 1}))
	})
	assert.Equal(t, before, w1.Entities().Count())
	assert.Equal(t, 1, pos.Len())

	// Apply on dead entity panics.
	w1.Destroy(eid)
	assert.Panics(t, func() { w1.Apply(eid, hp.With(dxHP{V: 1})) })
}

type dxLoadoutTags struct{ Tags []string }

type dxLoadout struct {
	dxLoadoutTags

	Stats map[string]int
	Items []int
	Best  *dxPos
	Empty []int
	Unset map[string]int
}

func TestSpawnFromReusedBundleGivesEachEntityItsOwnReferences(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterComponent[dxLoadout]()
	})
	loadout := w.Component[dxLoadout]()

	newLoadout := func() dxLoadout {
		return dxLoadout{
			Tags:  []string{"starter"},
			Stats: map[string]int{"hp": 5},
			Items: []int{1, 2},
			Best:  &dxPos{X: 1},
			Empty: []int{},
		}
	}
	prefab := cardinal.BundleOf(loadout.With(newLoadout()))

	var e1, e2, e3 cardinal.EntityID

	// The step ends with TestWorld's alias check, which panics if two entities share a reference.
	w.RunFunc(func(w *cardinal.World) {
		e1 = w.Spawn(prefab)
		e2 = w.Spawn(prefab)
		e3 = w.Create()
		w.Apply(e3, prefab)
	})

	first := loadout.MustGet(e1)
	first.Stats["hp"] = 7
	first.Items[0] = 9
	first.Best.X = 9
	first.Tags[0] = "changed"

	for _, eid := range []cardinal.EntityID{e2, e3} {
		assert.Equal(t, newLoadout(), *loadout.MustGet(eid), "entity %v", eid)
	}

	second := loadout.MustGet(e2)
	assert.NotNil(t, second.Empty, "an empty slice stays empty, not nil")
	assert.Nil(t, second.Unset, "a nil map stays nil")

	// The prefab itself is not changed by writes through an entity.
	w.RunFunc(func(w *cardinal.World) { e1 = w.Spawn(prefab) })
	assert.Equal(t, newLoadout(), *loadout.MustGet(e1))
}

func TestHandleAndQueryErgonomics(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterComponent[dxPos]()
		w.RegisterComponent[dxVel]()
		w.RegisterComponent[dxHP]()
		w.RegisterComponent[dxTag]()
	})

	pos := w.Component[dxPos]()
	vel := w.Component[dxVel]()
	hp := w.Component[dxHP]()
	tag := w.Component[dxTag]()

	e1 := w.Spawn(pos.With(dxPos{X: 1}), vel.With(dxVel{VX: 10}), hp.With(dxHP{V: 50}), tag.With(dxTag{Label: "a"}))
	e2 := w.Spawn(pos.With(dxPos{X: 2}), vel.With(dxVel{VX: 20}), hp.With(dxHP{V: 100}), tag.With(dxTag{Label: "b"}))
	e3 := w.Spawn(pos.With(dxPos{X: 3}))

	// Component Update & GetOrSet
	assert.True(t, hp.Update(e1, func(h *dxHP) { h.V += 25 }))
	assert.Equal(t, 75, hp.MustGet(e1).V)
	assert.False(t, hp.Update(e3, func(h *dxHP) { h.V = 999 }))

	assert.Equal(t, 75, hp.GetOrSet(e1, dxHP{V: 1}).V)
	assert.Equal(t, 15, hp.GetOrSet(e3, dxHP{V: 15}).V)
	assert.Equal(t, []dxHP{{V: 75}, {V: 100}, {V: 15}}, hp.Values())

	// Component First & Find
	id, p, ok := pos.First()
	require.True(t, ok)
	assert.Equal(t, e1, id)
	assert.Equal(t, 1, p.X)

	id, p, ok = pos.Find(func(_ cardinal.EntityID, x *dxPos) bool { return x.X == 2 })
	require.True(t, ok)
	assert.Equal(t, e2, id)
	assert.Equal(t, 2, p.X)

	// Unpack on Pair, Triple, Quad
	q2 := cardinal.Query2(pos, vel)
	for _, pair := range q2.All() {
		a, b := pair.Unpack()
		a.X += b.VX
	}

	assert.Equal(t, 11, pos.MustGet(e1).X)
	assert.Equal(t, 22, pos.MustGet(e2).X)

	q3 := cardinal.Query3(pos, vel, hp)
	for _, tr := range q3.All() {
		_, _, h := tr.Unpack()
		h.V++
	}

	assert.Equal(t, 76, hp.MustGet(e1).V)

	q4 := cardinal.Query4(pos, vel, hp, tag)
	for _, qd := range q4.All() {
		_, _, _, tg := qd.Unpack()
		tg.Label += "!"
	}

	assert.Equal(t, "a!", tag.MustGet(e1).Label)

	// First & Find across EntityQuery, PairQuery, TripleQuery, QuadQuery (both unfiltered and filtered)
	fid, ok := w.Entities().First()
	require.True(t, ok)
	assert.Equal(t, e1, fid)

	fid, ok = w.Entities().Find(func(eid cardinal.EntityID) bool { return eid == e3 })
	require.True(t, ok)
	assert.Equal(t, e3, fid)

	fid, pa, pb, ok := q2.Find(func(_ cardinal.EntityID, a *dxPos, _ *dxVel) bool { return a.X == 22 })
	require.True(t, ok)
	assert.Equal(t, e2, fid)
	assert.Equal(t, 22, pa.X)
	assert.Equal(t, 20, pb.VX)

	fid, _, _, _, ok = q3.First()
	require.True(t, ok)
	assert.Equal(t, e1, fid)

	fid, _, _, _, td, ok := q4.Without(tag).First()
	assert.False(t, ok)
	assert.Zero(t, fid)
	assert.Nil(t, td)

	fid, _, _, _, td, ok = q4.Find(func(_ cardinal.EntityID, _ *dxPos, _ *dxVel, _ *dxHP, tg *dxTag) bool {
		return tg.Label == "b!"
	})
	require.True(t, ok)
	assert.Equal(t, e2, fid)
	assert.Equal(t, "b!", td.Label)
}

func TestSingleton_LifecycleSnapshotAndZeroAlloc(t *testing.T) {
	w1 := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterSingleton[dxConfig]()
	})
	cfg := w1.Singleton[dxConfig]()
	assert.Equal(t, "dxConfig", cfg.Name())

	// Lazy creation on first Get, in-place mutation.
	cfg.Get().Gravity = 9.81
	eid := cfg.EntityID()
	assert.True(t, w1.Alive(eid))
	assert.InDelta(t, 9.81, cfg.Get().Gravity, 1e-9)

	// Steady-state Get and Set are 0 allocs/op.
	allocs := testing.AllocsPerRun(1000, func() {
		cfg.Get().Gravity = 9.81
		cfg.Set(dxConfig{Gravity: 9.81})
	})
	assert.Zero(t, allocs, "Singleton.Get and Set must allocate 0 bytes in steady state")

	// Snapshot -> Restore into a fresh world re-attaches cleanly.
	snap, err := w1.Snapshot()
	require.NoError(t, err)

	w2 := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterSingleton[dxConfig]()
	})
	require.NoError(t, w2.Restore(snap))

	cfg2 := w2.Singleton[dxConfig]()
	assert.InDelta(t, 9.81, cfg2.Get().Gravity, 1e-9)
	assert.Equal(t, eid, cfg2.EntityID())

	// Set replaces in place.
	cfg2.Set(dxConfig{Gravity: 1.62})
	assert.InDelta(t, 1.62, cfg2.Get().Gravity, 1e-9)

	// Multiple entities with same component cause Singleton.Get to panic.
	w3 := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterSingleton[dxConfig]()
	})
	c3 := w3.Component[dxConfig]()
	w3.Spawn(c3.With(dxConfig{Gravity: 1}))
	w3.Spawn(c3.With(dxConfig{Gravity: 2}))
	assert.Panics(t, func() { _ = w3.Singleton[dxConfig]().Get() })
}

func TestRNG_DeterminismSnapshotAndMethods(t *testing.T) {
	t.Parallel()

	// Identical seeds produce identical sequences, including zero value.
	var z1, z2 cardinal.RNG
	for range 32 {
		assert.Equal(t, z1.Uint64(), z2.Uint64())
	}

	r1 := cardinal.NewRNG(123, 456)
	r2 := cardinal.NewRNG(123, 456)

	for range 100 {
		assert.Equal(t, r1.IntN(1000), r2.IntN(1000))
		assert.Equal(t, r1.Int64N(1<<40), r2.Int64N(1<<40))
		assert.Equal(t, r1.Range(-50, 50), r2.Range(-50, 50))

		f1, f2 := r1.Float64(), r2.Float64()
		assert.Equal(t, math.Float64bits(f1), math.Float64bits(f2))
		assert.GreaterOrEqual(t, f1, 0.0)
		assert.Less(t, f1, 1.0)
	}

	// Edge cases.
	assert.False(t, r1.Chance(0))
	assert.False(t, r1.Chance(-0.5))
	assert.True(t, r1.Chance(1))
	assert.True(t, r1.Chance(2))
	assert.Panics(t, func() { _ = r1.Uint64N(0) })
	assert.Panics(t, func() { _ = r1.IntN(0) })
	assert.Panics(t, func() { _ = r1.Int64N(0) })
	assert.Panics(t, func() { _ = r1.Range(5, 5) })

	// Works as math/rand/v2.Source.
	stdRand := rand.New(&r1)
	_ = stdRand.IntN(100)

	// Singleton[cardinal.RNG] survives Snapshot/Restore identically and passes RequireDeterministic.
	setup := func(w *cardinal.World) {
		rng := w.RegisterSingleton[cardinal.RNG]()
		hp := w.RegisterComponent[dxHP]()

		w.AddSystem(func(_ *cardinal.World) {
			rng.Set(cardinal.NewRNG(99, 77))
		}, cardinal.WithPhase(cardinal.Init))

		w.AddSystem(func(w *cardinal.World) {
			r := rng.Get()
			w.Spawn(hp.With(dxHP{V: r.Range(10, 100)}))
		})
	}

	cardinaltest.RequireDeterministic(t, setup, func(w *cardinaltest.TestWorld) {
		for range 5 {
			w.Tick()
		}
	})

	live := cardinaltest.NewTestWorld(t, setup)
	live.Tick()
	live.Tick()

	snap, err := live.Snapshot()
	require.NoError(t, err)

	restored := cardinaltest.NewTestWorld(t, setup)
	require.NoError(t, restored.Restore(snap))

	for range 5 {
		live.Tick()
		restored.Tick()
	}

	assert.Equal(t, live.Component[dxHP]().Values(), restored.Component[dxHP]().Values())
}

func TestCommandSenderPolicies(t *testing.T) {
	t.Parallel()

	var (
		playerHits []cardinal.PlayerID
		shardHits  []cardinal.OtherWorld
		bothHits   []string
	)

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		pCmd := w.RegisterCommand[dxPlayerCmd](cardinal.FromPlayers)
		sCmd := w.RegisterCommand[dxShardCmd](cardinal.FromShards)
		bCmd := w.RegisterCommand[dxBothCmd](cardinal.FromPlayers | cardinal.FromShards)

		w.AddSystem(func(_ *cardinal.World) {
			for cmd := range pCmd.All() {
				playerHits = append(playerHits, cmd.PlayerID())
			}

			for cmd := range sCmd.All() {
				shard, ok := cmd.Shard()
				require.True(t, ok)

				shardHits = append(shardHits, shard)
			}

			for cmd := range bCmd.All() {
				bothHits = append(bothHits, cmd.Sender())
			}
		})
	})

	other := cardinal.OtherWorld{Project: "demo", ShardID: "matchmaking"}

	// Allowed sends + disallowed sends in the same tick.
	w.SendCommand("alice", dxPlayerCmd{Delta: 1})
	w.SendShardCommand(other, dxPlayerCmd{Delta: 2}) // rejected (PlayerOnly)
	w.SendCommand("bob", dxShardCmd{Value: 1})       // rejected (ShardOnly -> CommandRejected to bob)
	w.SendShardCommand(other, dxShardCmd{Value: 2})  // allowed
	w.SendCommand("carol", dxBothCmd{Note: "p"})
	w.SendShardCommand(other, dxBothCmd{Note: "s"})
	w.Tick()

	assert.Equal(t, []cardinal.PlayerID{"alice"}, playerHits)
	assert.Equal(t, []cardinal.OtherWorld{other}, shardHits)
	assert.Equal(t, []string{"carol", "demo.matchmaking"}, bothHits)
	assert.Equal(t, []cardinaltest.Sent[cardinal.CommandRejected]{{
		Recipient: "bob",
		Payload:   cardinal.CommandRejected{Command: "dxShardCmd", Reason: cardinal.ShardOnly},
	}}, w.Events[cardinal.CommandRejected]())
}

func TestCommandContextPlayerIDPanicsOnShard(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		cmd := w.RegisterCommand[dxBothCmd]()
		w.AddSystem(func(_ *cardinal.World) {
			for c := range cmd.All() {
				_ = c.PlayerID()
			}
		})
	})

	w.SendShardCommand(cardinal.OtherWorld{Project: "p", ShardID: "s"}, dxBothCmd{})
	assert.Panics(t, w.Tick)
}

func TestRemoteCommand_MultipleDestinationsRequireExplicitHandle(t *testing.T) {
	t.Parallel()

	var (
		toA cardinal.RemoteCommand[dxRemoteCmd]
		toB cardinal.RemoteCommand[dxRemoteCmd]
	)

	shardA := cardinal.OtherWorld{Project: "demo", ShardID: "shard-a"}
	shardB := cardinal.OtherWorld{Project: "demo", ShardID: "shard-b"}

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		toA = w.RegisterRemoteCommand[dxRemoteCmd](shardA)
		toB = w.RegisterRemoteCommand[dxRemoteCmd](shardB)

		// Lookup is ambiguous now; explicit handles still work.
		assert.Panics(t, func() { _ = w.RemoteCommand[dxRemoteCmd]() })

		w.AddSystem(func(_ *cardinal.World) {
			toA.Send(dxRemoteCmd{Msg: "a"})
			toB.Send(dxRemoteCmd{Msg: "b"})
		})
	})

	assert.Equal(t, shardA, toA.To())
	assert.Equal(t, "dxRemoteCmd", toA.Name())

	w.Tick()
	assert.Equal(t, []cardinaltest.ShardCommand[dxRemoteCmd]{
		{To: shardA, Payload: dxRemoteCmd{Msg: "a"}},
		{To: shardB, Payload: dxRemoteCmd{Msg: "b"}},
	}, w.ShardCommands[dxRemoteCmd]())
}

func TestWorldTimingAndHeadlessLifecycle(t *testing.T) {
	t.Parallel()

	tw := cardinaltest.NewTestWorld(t, func(*cardinal.World) {})
	assert.Equal(t, time.Second, tw.TickInterval())
	assert.InDelta(t, 1.0, tw.DeltaTime(), 1e-9)

	w := newTestProdWorld(t, 20)
	assert.Equal(t, 50*time.Millisecond, w.TickInterval())
	assert.InDelta(t, 0.05, w.DeltaTime(), 1e-9)

	hp := w.RegisterComponent[dxHP]()
	w.AddSystem(func(w *cardinal.World) {
		w.Spawn(hp.With(dxHP{V: 1}))
	}, cardinal.WithPhase(cardinal.Init))
	w.AddSystem(func(_ *cardinal.World) {
		for _, h := range hp.All() {
			h.V++
		}
	})

	w.Init()
	w.Tick(time.Unix(1, 0))
	w.Tick(time.Unix(2, 0))
	assert.Equal(t, uint64(2), w.TickHeight())
	assert.Equal(t, []dxHP{{V: 3}}, hp.Values())

	snap, err := w.Snapshot()
	require.NoError(t, err)

	w2 := newTestProdWorld(t, 20)

	hp2 := w2.RegisterComponent[dxHP]()
	w2.Init()
	require.NoError(t, w2.Restore(snap))
	assert.Equal(t, uint64(2), w2.TickHeight())
	assert.Equal(t, []dxHP{{V: 3}}, hp2.Values())
}
