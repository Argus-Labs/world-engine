package world_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

// runLog is a singleton the ordering systems append their names to.
type runLog struct{ Lines world.List[string] }

// logHandle is embedded by the ordering systems: handles are bound through embedded structs too.
type logHandle struct {
	Log world.WriteSingleton[runLog]
}

func (h logHandle) note(line string) { h.Log.Mut().Lines.Append(line) }

type orderA struct{ logHandle }

type orderB struct{ logHandle }

type orderC struct{ logHandle }

type orderD struct{ logHandle }

type orderE struct{ logHandle }

func (s orderA) Run(world.Tick) { s.note("A") }
func (s orderB) Run(world.Tick) { s.note("B") }
func (s orderC) Run(world.Tick) { s.note("C") }
func (s orderD) Run(world.Tick) { s.note("D") }
func (s orderE) Run(world.Tick) { s.note("E") }

func runOrder(t *testing.T, shard *world.World) string {
	t.Helper()

	_, err := shard.Tick()
	require.NoError(t, err)

	log, ok := world.GetSingleton[runLog](shard)
	require.True(t, ok)

	return strings.Join(slices.Collect(log.Lines.Values()), "")
}

// TestStageOrder: systems run by stage, then by module, then by position in the manifest. With no
// stages declared that is module order, then manifest order.
func TestStageOrder(t *testing.T) {
	t.Parallel()

	stagedX := world.Module("x",
		world.Singleton[runLog](),
		world.Stage("sim", world.System(orderA{})),
		world.Stage("input", world.System(orderB{})),
		world.Stage("sim", world.System(orderC{})),
	)
	stagedY := world.Module("y",
		world.Stage("input", world.System(orderD{})),
		world.Stage("output", world.System(orderE{})),
	)
	stages := []world.StageName{"input", "sim", "output"}

	t.Run("stage, then module, then manifest", func(t *testing.T) {
		t.Parallel()

		shard, err := world.NewWithOptions(world.Options{Stages: stages}, stagedX, stagedY)
		require.NoError(t, err)
		assert.Equal(t, "BDACE", runOrder(t, shard))

		var names []string
		for _, sys := range shard.Schedule() {
			names = append(names, sys.Name+"@"+string(sys.Stage))
		}

		assert.Equal(
			t,
			[]string{"x.orderB@input", "y.orderD@input", "x.orderA@sim", "x.orderC@sim", "y.orderE@output"},
			names,
		)

		// Module order is the order the modules were passed in.
		shard, err = world.NewWithOptions(world.Options{Stages: stages}, stagedY, stagedX)
		require.NoError(t, err)
		assert.Equal(t, "DBACE", runOrder(t, shard))

		// The stage list, not the manifest, decides which stage is first.
		shard, err = world.NewWithOptions(
			world.Options{Stages: []world.StageName{"output", "sim", "input"}}, stagedX, stagedY)
		require.NoError(t, err)
		assert.Equal(t, "EACBD", runOrder(t, shard))
	})

	t.Run("no stages: manifest order", func(t *testing.T) {
		t.Parallel()

		x := world.Module("x", world.Singleton[runLog](), world.System(orderB{}), world.System(orderA{}))
		y := world.Module("y", world.System(orderC{}))

		shard, err := world.NewWithOptions(world.Options{}, x, y)
		require.NoError(t, err)
		assert.Equal(t, "BAC", runOrder(t, shard))

		shard, err = world.NewWithOptions(world.Options{}, y, x)
		require.NoError(t, err)
		assert.Equal(t, "CBA", runOrder(t, shard))
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()

		// A stage the shard does not list.
		_, err := world.NewWithOptions(
			world.Options{Stages: []world.StageName{"input", "sim"}},
			stagedX,
			stagedY,
		)
		require.ErrorIs(t, err, world.ErrUnknownStage)
		require.ErrorContains(t, err, `"output"`)
		require.ErrorContains(t, err, "y.orderE")

		// Stages used, none listed.
		_, err = world.NewWithOptions(world.Options{}, stagedX, stagedY)
		require.ErrorIs(t, err, world.ErrUnknownStage)

		// A system with no stage in a shard that has stages: its place would be a guess.
		loose := world.Module("z", world.System(orderA{}))
		_, err = world.NewWithOptions(world.Options{Stages: stages}, stagedX, loose)
		require.ErrorIs(t, err, world.ErrUnstagedSystem)
		require.ErrorContains(t, err, "z.orderA")

		nested := world.Module("n",
			world.Singleton[runLog](),
			world.Stage("sim", world.Stage("input", world.System(orderA{}))),
		)
		_, err = world.NewWithOptions(world.Options{Stages: stages}, nested)
		require.ErrorIs(t, err, world.ErrInvalidSystem)
	})
}

// seedInit builds genesis state.
type seedInit struct {
	logHandle

	Count   int
	World   world.Entities
	HP      world.Write[hpComp]
	Counter world.WriteSingleton[counterSingleton]
}

func (s seedInit) Run(tick world.Tick) {
	if tick.Number != 0 {
		panic("Init must see tick 0")
	}

	for i := range s.Count {
		e := s.World.Spawn("world")
		s.HP.Set(e, hpComp{Current: int32(i), Max: 10})
	}

	s.Counter.Mut().Value = s.Count
	s.note("seed")
}

// laterInit runs after seedInit and sees what it built.
type laterInit struct {
	logHandle

	HP world.Write[hpComp]
}

func (s laterInit) Run(world.Tick) {
	for e := range s.HP.All() {
		s.HP.Mut(e).Max = 20
	}

	if s.HP.Len() == 0 {
		panic("laterInit ran before seedInit")
	}

	s.note("later")
}

type panicInit struct {
	World world.Entities
}

func (s panicInit) Run(world.Tick) {
	s.World.Spawn("lost")
	panic("init boom")
}

type cmdInit struct {
	Cmds world.Cmds[panicCmd]
}

func (cmdInit) Run(world.Tick) {}

type sendInit struct {
	Out world.Send[sigPing]
}

func (sendInit) Run(world.Tick) {}

func initModule(count int) world.ModuleDef {
	return world.Module("gen",
		world.Component[hpComp](world.Public),
		world.Singleton[counterSingleton](),
		world.Singleton[runLog](),
		world.Init(seedInit{Count: count}),
		world.Init(laterInit{}),
		world.System(orderA{}),
	)
}

// TestInitBuildsGenesis: Init systems run once, in order, inside New. What they write is the
// state at tick 0 and is in no ChangeSet.
func TestInitBuildsGenesis(t *testing.T) {
	t.Parallel()

	shard, err := world.New(initModule(3))
	require.NoError(t, err)

	assert.Equal(t, world.TickNum(0), shard.TickNum())
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())

	table, ok := shard.View().TableByName("gen.hpComp")
	require.True(t, ok)
	require.Equal(t, 3, table.Len())

	for i := range table.Len() {
		e, ptr := table.Row(i)
		assert.Equal(t, hpComp{Current: int32(i), Max: 20}, *(*hpComp)(ptr))
		assert.Equal(t, world.Identity("world"), shard.Owner(e))
	}

	counter, _ := world.GetSingleton[counterSingleton](shard)
	assert.Equal(t, 3, counter.Value)

	var inits, systems []string
	for _, sys := range shard.InitSchedule() {
		inits = append(inits, sys.Name)
	}

	for _, sys := range shard.Schedule() {
		systems = append(systems, sys.Name)
	}

	assert.Equal(t, []string{"gen.seedInit", "gen.laterInit"}, inits)
	assert.Equal(t, []string{"gen.orderA"}, systems)

	// The first tick reports only what that tick did: the genesis rows are not news.
	res, err := shard.Tick()
	require.NoError(t, err)
	assert.Empty(t, res.Changes.Tables)
	assert.Empty(t, res.Changes.Spawned)
	assert.Equal(t, []string{"gen.runLog"}, changedSingletons(res))

	log, _ := world.GetSingleton[runLog](shard)
	assert.Equal(t, []string{"seed", "later", "A"}, slices.Collect(log.Lines.Values()), "Init ran once")

	// Genesis is a function of the manifest: the same modules give the same state.
	twin, err := world.New(initModule(3))
	require.NoError(t, err)

	other, err := world.New(initModule(4))
	require.NoError(t, err)

	_, err = twin.Tick()
	require.NoError(t, err)
	assert.Equal(t, shard.Digest(), twin.Digest())
	assert.NotEqual(t, shard.Digest(), other.Digest())

	// The test world runs Init too, in both its shards.
	w := worldtest.New(t, initModule(2))
	assert.Equal(t, 2, worldtest.GetSingleton[counterSingleton](w).Value)
}

func TestInitErrors(t *testing.T) {
	t.Parallel()

	_, err := world.New(world.Module("bad", world.Init(panicInit{})))
	require.ErrorIs(t, err, world.ErrInitFailed)
	require.ErrorIs(t, err, world.ErrTickAborted)
	require.ErrorContains(t, err, "init boom")
	require.ErrorContains(t, err, "bad.panicInit")

	_, err = world.New(world.Module("bad",
		world.Command[panicCmd](),
		world.Init(cmdInit{}),
	))
	require.ErrorIs(t, err, world.ErrInvalidSystem)

	_, err = world.New(world.Module("bad",
		world.Signal[sigPing](),
		world.Init(sendInit{}),
		world.System(lonelyReceiver{}),
	))
	require.ErrorIs(t, err, world.ErrInvalidSystem)
}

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
		world.System(moveSystem{}),
		world.System(regenSystem{}),
	)

	first := worldtest.New(t, mod)
	second := worldtest.New(t, mod)

	schedule := first.Schedule()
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
