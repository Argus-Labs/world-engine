package cardinal_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
)

// runLog is a singleton the ordering systems append their names to.
type runLog struct{ Lines cardinal.List[string] }

// logHandle is embedded by the ordering systems: handles are bound through embedded structs too.
type logHandle struct {
	Log cardinal.WriteSingleton[runLog]
}

func (h logHandle) note(line string) { h.Log.Mut().Lines.Append(line) }

type orderA struct{ logHandle }

type orderB struct{ logHandle }

type orderC struct{ logHandle }

type orderD struct{ logHandle }

type orderE struct{ logHandle }

func (s orderA) Run(cardinal.Tick) { s.note("A") }
func (s orderB) Run(cardinal.Tick) { s.note("B") }
func (s orderC) Run(cardinal.Tick) { s.note("C") }
func (s orderD) Run(cardinal.Tick) { s.note("D") }
func (s orderE) Run(cardinal.Tick) { s.note("E") }

func runOrder(t *testing.T, shard *cardinal.Shard) string {
	t.Helper()

	_, err := shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)

	log, ok := cardinal.GetSingleton[runLog](shard)
	require.True(t, ok)

	return strings.Join(slices.Collect(log.Lines.Values()), "")
}

// TestStageOrder: systems run by stage, then by module, then by position in the manifest. With no
// stages declared that is module order, then manifest order.
func TestStageOrder(t *testing.T) {
	t.Parallel()

	stagedX := cardinal.Module("x",
		cardinal.Singleton[runLog](),
		cardinal.Stage("sim", cardinal.System[orderA]()),
		cardinal.Stage("input", cardinal.System[orderB]()),
		cardinal.Stage("sim", cardinal.System[orderC]()),
	)
	stagedY := cardinal.Module("y",
		cardinal.Stage("input", cardinal.System[orderD]()),
		cardinal.Stage("output", cardinal.System[orderE]()),
	)
	stages := []cardinal.StageName{"input", "sim", "output"}

	t.Run("stage, then module, then manifest", func(t *testing.T) {
		t.Parallel()

		shard, err := cardinal.NewShard(cardinal.ShardOptions{Stages: stages}, stagedX, stagedY)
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
		shard, err = cardinal.NewShard(cardinal.ShardOptions{Stages: stages}, stagedY, stagedX)
		require.NoError(t, err)
		assert.Equal(t, "DBACE", runOrder(t, shard))

		// The stage list, not the manifest, decides which stage is first.
		shard, err = cardinal.NewShard(
			cardinal.ShardOptions{Stages: []cardinal.StageName{"output", "sim", "input"}}, stagedX, stagedY)
		require.NoError(t, err)
		assert.Equal(t, "EACBD", runOrder(t, shard))
	})

	t.Run("no stages: manifest order", func(t *testing.T) {
		t.Parallel()

		x := cardinal.Module("x", cardinal.Singleton[runLog](), cardinal.System[orderB](), cardinal.System[orderA]())
		y := cardinal.Module("y", cardinal.System[orderC]())

		shard, err := cardinal.NewShard(cardinal.ShardOptions{}, x, y)
		require.NoError(t, err)
		assert.Equal(t, "BAC", runOrder(t, shard))

		shard, err = cardinal.NewShard(cardinal.ShardOptions{}, y, x)
		require.NoError(t, err)
		assert.Equal(t, "CBA", runOrder(t, shard))
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()

		// A stage the shard does not list.
		_, err := cardinal.NewShard(
			cardinal.ShardOptions{Stages: []cardinal.StageName{"input", "sim"}},
			stagedX,
			stagedY,
		)
		require.ErrorIs(t, err, cardinal.ErrUnknownStage)
		require.ErrorContains(t, err, `"output"`)
		require.ErrorContains(t, err, "y.orderE")

		// Stages used, none listed.
		_, err = cardinal.NewShard(cardinal.ShardOptions{}, stagedX, stagedY)
		require.ErrorIs(t, err, cardinal.ErrUnknownStage)

		// A system with no stage in a shard that has stages: its place would be a guess.
		loose := cardinal.Module("z", cardinal.System[orderA]())
		_, err = cardinal.NewShard(cardinal.ShardOptions{Stages: stages}, stagedX, loose)
		require.ErrorIs(t, err, cardinal.ErrUnstagedSystem)
		require.ErrorContains(t, err, "z.orderA")

		nested := cardinal.Module("n",
			cardinal.Singleton[runLog](),
			cardinal.Stage("sim", cardinal.Stage("input", cardinal.System[orderA]())),
		)
		_, err = cardinal.NewShard(cardinal.ShardOptions{Stages: stages}, nested)
		require.ErrorIs(t, err, cardinal.ErrInvalidSystem)
	})
}

// seedInit builds genesis state.
type seedInit struct {
	logHandle

	Count   int
	World   cardinal.Entities
	HP      cardinal.Write[hpComp]
	Counter cardinal.WriteSingleton[counterSingleton]
}

func (s seedInit) Run(tick cardinal.Tick) {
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

	HP cardinal.Write[hpComp]
}

func (s laterInit) Run(cardinal.Tick) {
	for e := range s.HP.All() {
		s.HP.Mut(e).Max = 20
	}

	if s.HP.Len() == 0 {
		panic("laterInit ran before seedInit")
	}

	s.note("later")
}

type panicInit struct {
	World cardinal.Entities
}

func (s panicInit) Run(cardinal.Tick) {
	s.World.Spawn("lost")
	panic("init boom")
}

type cmdInit struct {
	Cmds cardinal.Cmds[panicCmd]
}

func (cmdInit) Run(cardinal.Tick) {}

type sendInit struct {
	Out cardinal.Send[sigPing]
}

func (sendInit) Run(cardinal.Tick) {}

func initModule(count int) cardinal.ModuleDef {
	return cardinal.Module("gen",
		cardinal.Component[hpComp](cardinal.Public),
		cardinal.Singleton[counterSingleton](),
		cardinal.Singleton[runLog](),
		cardinal.Init(seedInit{Count: count}),
		cardinal.Init[laterInit](),
		cardinal.System[orderA](),
	)
}

// TestInitBuildsGenesis: Init systems run once, in order, inside NewShard. What they write is the
// state at tick 0 and is in no ChangeSet.
func TestInitBuildsGenesis(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, initModule(3))
	require.NoError(t, err)

	assert.Equal(t, cardinal.TickNum(0), shard.TickNum())
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())

	table, ok := shard.View().TableByName("gen.hpComp")
	require.True(t, ok)
	require.Equal(t, 3, table.Len())

	for i := range table.Len() {
		e, ptr := table.Row(i)
		assert.Equal(t, hpComp{Current: int32(i), Max: 20}, *(*hpComp)(ptr))
		assert.Equal(t, cardinal.Identity("world"), shard.Owner(e))
	}

	counter, _ := cardinal.GetSingleton[counterSingleton](shard)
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
	res, err := shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	assert.Empty(t, res.Changes.Tables)
	assert.Empty(t, res.Changes.Spawned)
	assert.Equal(t, []string{"gen.runLog"}, changedSingletons(res))

	log, _ := cardinal.GetSingleton[runLog](shard)
	assert.Equal(t, []string{"seed", "later", "A"}, slices.Collect(log.Lines.Values()), "Init ran once")

	// Genesis is a function of the manifest: the same modules give the same state.
	twin, err := cardinal.NewShard(cardinal.ShardOptions{}, initModule(3))
	require.NoError(t, err)

	other, err := cardinal.NewShard(cardinal.ShardOptions{}, initModule(4))
	require.NoError(t, err)

	_, err = twin.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	assert.Equal(t, shard.Digest(), twin.Digest())
	assert.NotEqual(t, shard.Digest(), other.Digest())

	// The test world runs Init too, in both its shards.
	w := cardinaltest.New(t, initModule(2))
	assert.Equal(t, 2, cardinaltest.GetSingleton[counterSingleton](w).Value)
}

func TestInitErrors(t *testing.T) {
	t.Parallel()

	_, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("bad", cardinal.Init[panicInit]()))
	require.ErrorIs(t, err, cardinal.ErrInitFailed)
	require.ErrorIs(t, err, cardinal.ErrTickAborted)
	require.ErrorContains(t, err, "init boom")
	require.ErrorContains(t, err, "bad.panicInit")

	_, err = cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("bad",
		cardinal.Command[panicCmd](),
		cardinal.Init[cmdInit](),
	))
	require.ErrorIs(t, err, cardinal.ErrInvalidSystem)

	_, err = cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("bad",
		cardinal.Signal[sigPing](),
		cardinal.Init[sendInit](),
		cardinal.System[lonelyReceiver](),
	))
	require.ErrorIs(t, err, cardinal.ErrInvalidSystem)
}

type clockSystem struct {
	Log cardinal.WriteSingleton[clockLog]
}

type clockLog struct {
	Number  uint64
	UnixNs  int64
	StepNs  int64
	PlusOne uint64
}

func (s clockSystem) Run(tick cardinal.Tick) {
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

	mod := cardinal.Module("clock", cardinal.Singleton[clockLog](), cardinal.System[clockSystem]())
	genesis := time.Date(2030, time.March, 4, 5, 6, 7, 0, time.FixedZone("somewhere", 3600))

	shard, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: 50, Genesis: genesis}, mod)
	require.NoError(t, err)

	for range 3 {
		_, err = shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}

	log, _ := cardinal.GetSingleton[clockLog](shard)
	assert.Equal(t, uint64(3), log.Number)
	assert.Equal(t, int64(20*time.Millisecond), log.StepNs)
	assert.Equal(t, genesis.Add(60*time.Millisecond).UnixNano(), log.UnixNs)
	assert.Equal(t, uint64(53), log.PlusOne)

	// The default: 20 ticks a second from the Unix epoch.
	shard, err = cardinal.NewShard(cardinal.ShardOptions{}, mod)
	require.NoError(t, err)

	_, err = shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)

	log, _ = cardinal.GetSingleton[clockLog](shard)
	assert.Equal(t, int64(50*time.Millisecond), log.UnixNs)

	tick := cardinal.Tick{Number: 7}
	assert.Equal(t, time.UTC, tick.Time().Location())
	assert.Equal(t, time.Unix(0, 0).Add(350*time.Millisecond).UTC(), tick.Time())
}

// TestTickRateHasAnInterval: a shard's tick rate is one whose tick has an interval, from one a
// second to one a nanosecond. A rate above that would tick every 0 ns: it is refused, where it
// used to give the shard the default interval without a word.
func TestTickRateHasAnInterval(t *testing.T) {
	t.Parallel()

	mod := cardinal.Module("clock", cardinal.Singleton[clockLog](), cardinal.System[clockSystem]())

	for _, tc := range []struct {
		rate int
		want time.Duration
	}{
		{0, 50 * time.Millisecond},
		{1, time.Second},
		{cardinal.MaxTickRate, time.Nanosecond},
	} {
		interval, err := cardinal.TickInterval(tc.rate)
		require.NoError(t, err)
		assert.Equal(t, tc.want, interval, "rate %d", tc.rate)

		shard, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: tc.rate}, mod)
		require.NoError(t, err)

		_, err = shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)

		log, _ := cardinal.GetSingleton[clockLog](shard)
		assert.Equal(t, int64(tc.want), log.StepNs, "rate %d", tc.rate)
	}

	for _, rate := range []int{cardinal.MaxTickRate + 1, -1} {
		_, err := cardinal.TickInterval(rate)
		require.ErrorIs(t, err, cardinal.ErrInvalidTickRate, "rate %d", rate)

		_, err = cardinal.NewShard(cardinal.ShardOptions{TickRate: rate}, mod)
		require.ErrorIs(t, err, cardinal.ErrInvalidTickRate, "rate %d", rate)
		assert.ErrorContains(t, err, strconv.Itoa(rate))
	}
}

type nestedEachSystem struct {
	Cmds  cardinal.Cmds[panicCmd]
	Other cardinal.Cmds[policyCmd]
}

func (s nestedEachSystem) Run(cardinal.Tick) {
	other := func(cardinal.Cmd[policyCmd]) error { return nil }

	s.Cmds.Each(func(c cardinal.Cmd[panicCmd]) error {
		if c.Body.ShouldPanic {
			s.Other.Each(other)
		}

		return nil
	})

	s.Other.Each(other)
}

// reentrantSystem calls back into the shard that is running it.
type reentrantSystem struct {
	Shard **cardinal.Shard
	HP    cardinal.Write[hpComp]
}

func (s reentrantSystem) Run(cardinal.Tick) {
	if s.HP.Len() > 0 {
		_, _ = (*s.Shard).Tick(cardinal.TickInput{})
	}
}

// TestMisuseAbortsTheTick: Each inside Each, and a call into the shard from one of its own
// systems, are programming errors. Both panic, so the tick aborts and nothing is half done.
func TestMisuseAbortsTheTick(t *testing.T) {
	t.Parallel()

	t.Run("nested Each", func(t *testing.T) {
		t.Parallel()

		mod := cardinal.Module("m",
			cardinal.Command[panicCmd](),
			cardinal.Command[policyCmd](),
			cardinal.System[nestedEachSystem](),
		)

		w := cardinaltest.New(t, mod)
		w.Send(w.Player("a"), panicCmd{ShouldPanic: true})

		_, err := w.TickErr()
		require.ErrorIs(t, err, cardinal.ErrTickAborted)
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

		var shard *cardinal.Shard

		mod := cardinal.Module("m",
			cardinal.Component[hpComp](),
			cardinal.System(reentrantSystem{Shard: &shard}),
		)

		shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mod)
		require.NoError(t, err)

		_, err = shard.Spawn("p", hpComp{Current: 1})
		require.NoError(t, err)

		_, err = shard.Tick(cardinal.TickInput{})
		require.ErrorIs(t, err, cardinal.ErrTickAborted)
		require.ErrorContains(t, err, "called from inside a system")
		assert.Equal(t, cardinal.TickNum(0), shard.TickNum())

		// The guard is released: an ordinary edit and tick go through.
		shard.Destroy(cardinal.Entity(1))

		_, err = shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	})
}
