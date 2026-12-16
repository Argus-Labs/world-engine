package world_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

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

	mod := world.Module("clock", world.Singleton[clockLog](), world.System(clockSystem{}))
	genesis := time.Date(2030, time.March, 4, 5, 6, 7, 0, time.FixedZone("somewhere", 3600))

	shard, err := world.NewWithOptions(world.Options{TickRate: 50, Genesis: genesis}, mod)
	require.NoError(t, err)

	for range 3 {
		_, err = shard.Tick()
		require.NoError(t, err)
	}

	log, _ := world.GetSingleton[clockLog](shard)
	assert.Equal(t, uint64(3), log.Number)
	assert.Equal(t, int64(20*time.Millisecond), log.StepNs)
	assert.Equal(t, genesis.Add(60*time.Millisecond).UnixNano(), log.UnixNs)
	assert.Equal(t, uint64(53), log.PlusOne)

	// The default: 20 ticks a second from the Unix epoch.
	shard, err = world.New(mod)
	require.NoError(t, err)

	_, err = shard.Tick()
	require.NoError(t, err)

	log, _ = world.GetSingleton[clockLog](shard)
	assert.Equal(t, int64(50*time.Millisecond), log.UnixNs)

	tick := world.Tick{Number: 7}
	assert.Equal(t, world.TickNum(0), tick.Ticks(-1))
	assert.Equal(t, world.TickNum(1), tick.Ticks(1))
	assert.Equal(t, world.TickNum(1), tick.Ticks(tick.Duration()))
	assert.Equal(t, world.TickNum(2), tick.Ticks(tick.Duration()+1))
	assert.Equal(t, world.TickNum(184467440738), tick.Ticks(time.Duration(1<<63-1)))
	assert.Equal(t, time.UTC, tick.Time().Location())
	assert.Equal(t, time.Unix(0, 0).Add(350*time.Millisecond).UTC(), tick.Time())
}

// TestTickRateHasAnInterval: a shard's tick rate is one whose tick has an interval, from one a
// second to one a nanosecond. A rate above that would tick every 0 ns: it is refused, where it
// used to give the shard the default interval without a word.
func TestTickRateHasAnInterval(t *testing.T) {
	t.Parallel()

	mod := world.Module("clock", world.Singleton[clockLog](), world.System(clockSystem{}))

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

		_, err = shard.Tick()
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

func TestTickPlusRounding(t *testing.T) {
	mod := world.Module("clock", world.Component[hpComp]())
	_, err := world.NewWithOptions(world.Options{TickRate: 20}, mod)
	require.NoError(t, err)

	tk := world.Tick{Number: 10}
	assert.Equal(t, world.TickNum(70), tk.Plus(3*time.Second))
	assert.Equal(t, world.TickNum(11), tk.Plus(1*time.Millisecond))
	assert.Equal(t, world.TickNum(10), tk.Plus(0))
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
		_, _ = (*s.World).Tick()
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
			world.System(nestedEachSystem{}),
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

		shard, err := world.New(mod)
		require.NoError(t, err)

		_, err = shard.Spawn("p", hpComp{Current: 1})
		require.NoError(t, err)

		_, err = shard.Tick()
		require.ErrorIs(t, err, world.ErrTickAborted)
		require.ErrorContains(t, err, "called from inside a system")
		assert.Equal(t, world.TickNum(0), shard.TickNum())

		// The guard is released: an ordinary edit and tick go through.
		shard.Destroy(world.Entity(1))

		_, err = shard.Tick()
		require.NoError(t, err)
	})

	t.Run("a system calls setup helpers with invalid arguments", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name string
			fn   func(*world.World)
		}{
			{"Set dead entity", func(s *world.World) { _ = world.Set(s, world.Entity(99), hpComp{}) }},
			{"Set unregistered", func(s *world.World) { _ = world.Set(s, world.Entity(1), tagComp{}) }},
			{"Delete unregistered", func(s *world.World) { _ = world.Delete[tagComp](s, world.Entity(1)) }},
			{"SetSingleton unregistered", func(s *world.World) { _ = world.SetSingleton(s, counterSingleton{}) }},
			{"PushQueue unregistered", func(s *world.World) { _ = world.PushQueue(s, loadJob{}) }},
		} {
			var shard *world.World

			shard, err := world.New(world.Module("m",
				world.Component[hpComp](),
				world.System(reentrantFnSystem{World: &shard, Fn: tc.fn}),
			))
			require.NoError(t, err, tc.name)

			_, err = shard.Tick()
			require.ErrorIs(t, err, world.ErrTickAborted, tc.name)
			require.ErrorContains(t, err, "called from inside a system", tc.name)
		}
	})
}

type reentrantFnSystem struct {
	World **world.World
	Fn    func(*world.World)
}

func (s reentrantFnSystem) Run(world.Tick) {
	s.Fn(*s.World)
}
