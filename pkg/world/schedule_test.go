package world_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/worldtest"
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

	_, err := shard.Tick(world.TickInput{})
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
		world.Stage("sim", world.System[orderA]()),
		world.Stage("input", world.System[orderB]()),
		world.Stage("sim", world.System[orderC]()),
	)
	stagedY := world.Module("y",
		world.Stage("input", world.System[orderD]()),
		world.Stage("output", world.System[orderE]()),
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

		x := world.Module("x", world.Singleton[runLog](), world.System[orderB](), world.System[orderA]())
		y := world.Module("y", world.System[orderC]())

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
		loose := world.Module("z", world.System[orderA]())
		_, err = world.NewWithOptions(world.Options{Stages: stages}, stagedX, loose)
		require.ErrorIs(t, err, world.ErrUnstagedSystem)
		require.ErrorContains(t, err, "z.orderA")

		nested := world.Module("n",
			world.Singleton[runLog](),
			world.Stage("sim", world.Stage("input", world.System[orderA]())),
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
		world.Init[laterInit](),
		world.System[orderA](),
	)
}

// TestInitBuildsGenesis: Init systems run once, in order, inside New. What they write is the
// state at tick 0 and is in no ChangeSet.
func TestInitBuildsGenesis(t *testing.T) {
	t.Parallel()

	shard, err := world.NewWithOptions(world.Options{}, initModule(3))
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
	res, err := shard.Tick(world.TickInput{})
	require.NoError(t, err)
	assert.Empty(t, res.Changes.Tables)
	assert.Empty(t, res.Changes.Spawned)
	assert.Equal(t, []string{"gen.runLog"}, changedSingletons(res))

	log, _ := world.GetSingleton[runLog](shard)
	assert.Equal(t, []string{"seed", "later", "A"}, slices.Collect(log.Lines.Values()), "Init ran once")

	// Genesis is a function of the manifest: the same modules give the same state.
	twin, err := world.NewWithOptions(world.Options{}, initModule(3))
	require.NoError(t, err)

	other, err := world.NewWithOptions(world.Options{}, initModule(4))
	require.NoError(t, err)

	_, err = twin.Tick(world.TickInput{})
	require.NoError(t, err)
	assert.Equal(t, shard.Digest(), twin.Digest())
	assert.NotEqual(t, shard.Digest(), other.Digest())

	// The test world runs Init too, in both its shards.
	w := worldtest.New(t, initModule(2))
	assert.Equal(t, 2, worldtest.GetSingleton[counterSingleton](w).Value)
}

func TestInitErrors(t *testing.T) {
	t.Parallel()

	_, err := world.NewWithOptions(world.Options{}, world.Module("bad", world.Init[panicInit]()))
	require.ErrorIs(t, err, world.ErrInitFailed)
	require.ErrorIs(t, err, world.ErrTickAborted)
	require.ErrorContains(t, err, "init boom")
	require.ErrorContains(t, err, "bad.panicInit")

	_, err = world.NewWithOptions(world.Options{}, world.Module("bad",
		world.Command[panicCmd](),
		world.Init[cmdInit](),
	))
	require.ErrorIs(t, err, world.ErrInvalidSystem)

	_, err = world.NewWithOptions(world.Options{}, world.Module("bad",
		world.Signal[sigPing](),
		world.Init[sendInit](),
		world.System[lonelyReceiver](),
	))
	require.ErrorIs(t, err, world.ErrInvalidSystem)
}

type clockSystem struct {
	Log world.WriteSingleton[clockLog]
}

type clockLog struct {
	Number  uint64
	UnixNs  int64
	StepNs  int64
	PlusOne uint64
}

func (s clockSystem) Run(tick world.Tick) {
	*s.Log.Mut() = clockLog{
		Number:  uint64(tick.Number),
		UnixNs:  tick.Time().UnixNano(),
		StepNs:  int64(tick.Duration()),
		PlusOne: uint64(tick.Plus(time.Second)),
	}
}

// TestTickTime: a tick's time is genesis plus its number of fixed steps. It never reads a clock.
func TestTickTime(t *testing.T) {
	t.Parallel()

	mod := world.Module("clock", world.Singleton[clockLog](), world.System[clockSystem]())
	genesis := time.Date(2030, time.March, 4, 5, 6, 7, 0, time.FixedZone("somewhere", 3600))

	shard, err := world.NewWithOptions(world.Options{TickRate: 50, Genesis: genesis}, mod)
	require.NoError(t, err)

	for range 3 {
		_, err = shard.Tick(world.TickInput{})
		require.NoError(t, err)
	}

	log, _ := world.GetSingleton[clockLog](shard)
	assert.Equal(t, uint64(3), log.Number)
	assert.Equal(t, int64(20*time.Millisecond), log.StepNs)
	assert.Equal(t, genesis.Add(60*time.Millisecond).UnixNano(), log.UnixNs)
	assert.Equal(t, uint64(53), log.PlusOne)

	// The default: 20 ticks a second from the Unix epoch.
	shard, err = world.NewWithOptions(world.Options{}, mod)
	require.NoError(t, err)

	_, err = shard.Tick(world.TickInput{})
	require.NoError(t, err)

	log, _ = world.GetSingleton[clockLog](shard)
	assert.Equal(t, int64(50*time.Millisecond), log.UnixNs)

	tick := world.Tick{Number: 7}
	assert.Equal(t, time.UTC, tick.Time().Location())
	assert.Equal(t, time.Unix(0, 0).Add(350*time.Millisecond).UTC(), tick.Time())
}

// TestTickRateHasAnInterval: a shard's tick rate is one whose tick has an interval, from one a
// second to one a nanosecond. A rate above that would tick every 0 ns: it is refused, where it
// used to give the shard the default interval without a word.
func TestTickRateHasAnInterval(t *testing.T) {
	t.Parallel()

	mod := world.Module("clock", world.Singleton[clockLog](), world.System[clockSystem]())

	for _, tc := range []struct {
		rate int
		want time.Duration
	}{
		{0, 50 * time.Millisecond},
		{1, time.Second},
		{world.MaxTickRate, time.Nanosecond},
	} {
		interval, err := world.TickInterval(tc.rate)
		require.NoError(t, err)
		assert.Equal(t, tc.want, interval, "rate %d", tc.rate)

		shard, err := world.NewWithOptions(world.Options{TickRate: tc.rate}, mod)
		require.NoError(t, err)

		_, err = shard.Tick(world.TickInput{})
		require.NoError(t, err)

		log, _ := world.GetSingleton[clockLog](shard)
		assert.Equal(t, int64(tc.want), log.StepNs, "rate %d", tc.rate)
	}

	for _, rate := range []int{world.MaxTickRate + 1, -1} {
		_, err := world.TickInterval(rate)
		require.ErrorIs(t, err, world.ErrInvalidTickRate, "rate %d", rate)

		_, err = world.NewWithOptions(world.Options{TickRate: rate}, mod)
		require.ErrorIs(t, err, world.ErrInvalidTickRate, "rate %d", rate)
		assert.ErrorContains(t, err, strconv.Itoa(rate))
	}
}

type nestedEachSystem struct {
	Cmds  world.Cmds[panicCmd]
	Other world.Cmds[policyCmd]
}

func (s nestedEachSystem) Run(world.Tick) {
	other := func(world.Cmd[policyCmd]) error { return nil }

	s.Cmds.Each(func(c world.Cmd[panicCmd]) error {
		if c.Body.ShouldPanic {
			s.Other.Each(other)
		}

		return nil
	})

	s.Other.Each(other)
}

// reentrantSystem calls back into the shard that is running it.
type reentrantSystem struct {
	World **world.World
	HP    world.Write[hpComp]
}

func (s reentrantSystem) Run(world.Tick) {
	if s.HP.Len() > 0 {
		_, _ = (*s.World).Tick(world.TickInput{})
	}
}

// TestMisuseAbortsTheTick: Each inside Each, and a call into the shard from one of its own
// systems, are programming errors. Both panic, so the tick aborts and nothing is half done.
func TestMisuseAbortsTheTick(t *testing.T) {
	t.Parallel()

	t.Run("nested Each", func(t *testing.T) {
		t.Parallel()

		mod := world.Module("m",
			world.Command[panicCmd](),
			world.Command[policyCmd](),
			world.System[nestedEachSystem](),
		)

		w := worldtest.New(t, mod)
		w.Send(w.Player("a"), panicCmd{ShouldPanic: true})

		_, err := w.TickErr()
		require.ErrorIs(t, err, world.ErrTickAborted)
		require.ErrorContains(t, err, "Each called inside")

		// The shard is usable afterwards, and Each works again, one after the other.
		first := w.Send(w.Player("a"), panicCmd{})
		second := w.Send(w.Player("a"), policyCmd{})
		w.Tick()
		require.NoError(t, first.Err())
		require.NoError(t, second.Err())
	})

	t.Run("a system calls its shard", func(t *testing.T) {
		t.Parallel()

		var shard *world.World

		mod := world.Module("m",
			world.Component[hpComp](),
			world.System(reentrantSystem{World: &shard}),
		)

		shard, err := world.NewWithOptions(world.Options{}, mod)
		require.NoError(t, err)

		_, err = shard.Spawn("p", hpComp{Current: 1})
		require.NoError(t, err)

		_, err = shard.Tick(world.TickInput{})
		require.ErrorIs(t, err, world.ErrTickAborted)
		require.ErrorContains(t, err, "called from inside a system")
		assert.Equal(t, world.TickNum(0), shard.TickNum())

		// The guard is released: an ordinary edit and tick go through.
		shard.Destroy(world.Entity(1))

		_, err = shard.Tick(world.TickInput{})
		require.NoError(t, err)
	})
}
