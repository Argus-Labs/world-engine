package cardinal_test

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// obsCount is the singleton the observer tests' systems write.
type obsCount struct{ N int64 }

// obsCmd tells obsB what to do: panic, or reset the run.
type obsCmd struct {
	Panic bool
	Reset bool
}

type obsInit struct {
	Count cardinal.WriteSingleton[obsCount]
}

func (s obsInit) Run(cardinal.Tick) { s.Count.Mut().N = 100 }

type obsA struct {
	Count cardinal.WriteSingleton[obsCount]
}

func (s obsA) Run(cardinal.Tick) { s.Count.Mut().N++ }

type obsB struct {
	Cmds  cardinal.Cmds[obsCmd]
	Reset cardinal.Reset
}

func (s obsB) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[obsCmd]) error {
		if c.Body.Panic {
			panic("obs: boom")
		}

		if c.Body.Reset {
			s.Reset.Request()
		}

		return nil
	})
}

type obsC struct {
	Count cardinal.WriteSingleton[obsCount]
}

func (s obsC) Run(cardinal.Tick) { s.Count.Mut().N += 10 }

func obsModule() cardinal.ModuleDef {
	return cardinal.Module("obs",
		cardinal.Singleton[obsCount](),
		cardinal.Command[obsCmd](),
		cardinal.Init[obsInit](),
		cardinal.System[obsA](),
		cardinal.System[obsB](),
		cardinal.System[obsC](),
	)
}

// obsRecorder writes down every call the shard makes on it.
type obsRecorder struct {
	calls []string
}

func (r *obsRecorder) TickBegin(tick cardinal.TickNum) {
	r.calls = append(r.calls, fmt.Sprintf("tick-begin %d", tick))
}

func (r *obsRecorder) SystemBegin(index int, init bool) {
	r.calls = append(r.calls, "begin "+obsSystem(index, init))
}

func (r *obsRecorder) SystemEnd(index int, init bool) {
	r.calls = append(r.calls, "end "+obsSystem(index, init))
}

func (r *obsRecorder) CommitBegin() { r.calls = append(r.calls, "commit-begin") }
func (r *obsRecorder) CommitEnd()   { r.calls = append(r.calls, "commit-end") }

func (r *obsRecorder) TickEnd(tick cardinal.TickNum, outcome cardinal.TickOutcome) {
	r.calls = append(r.calls, fmt.Sprintf("tick-end %d %s", tick, outcome))
}

// take returns the calls recorded since the last take.
func (r *obsRecorder) take() []string {
	out := r.calls
	r.calls = nil

	return out
}

func obsSystem(index int, init bool) string {
	if init {
		return fmt.Sprintf("init %d", index)
	}

	return fmt.Sprintf("system %d", index)
}

func obsShard(t *testing.T) (*cardinal.Shard, *obsRecorder) {
	t.Helper()

	rec := &obsRecorder{}

	shard, err := cardinal.NewShard(cardinal.ShardOptions{Observer: rec}, obsModule())
	require.NoError(t, err)

	return shard, rec
}

func obsInput(cmd obsCmd) cardinal.TickInput {
	return cardinal.TickInput{Inputs: []cardinal.Input{{Sender: cardinal.PlayerIdentity("o"), Body: cmd}}}
}

// TestObserverCallOrder: a committed tick is reported as tick begin, each system in schedule
// order by its index in Schedule, the commit, and tick end with the outcome.
func TestObserverCallOrder(t *testing.T) {
	t.Parallel()

	shard, rec := obsShard(t)

	schedule := shard.Schedule()
	require.Len(t, schedule, 3)
	require.Equal(t, "obs.obsB", schedule[1].Name, "the indexes below are indexes into Schedule")

	_, err := shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)

	assert.Equal(t, []string{
		"tick-begin 1",
		"begin system 0", "end system 0",
		"begin system 1", "end system 1",
		"begin system 2", "end system 2",
		"commit-begin", "commit-end",
		"tick-end 1 committed",
	}, rec.take())

	count, last := shard.ObserverPanics()
	assert.Zero(t, count)
	assert.Nil(t, last)
}

// TestObserverAbortedTick: the system that panics is still closed, nothing after it is reported,
// there is no commit, and the tick ends as aborted under the number it would have had. The next
// tick has that number again.
func TestObserverAbortedTick(t *testing.T) {
	t.Parallel()

	shard, rec := obsShard(t)

	_, err := shard.Tick(obsInput(obsCmd{Panic: true}))
	require.ErrorIs(t, err, cardinal.ErrTickAborted)

	assert.Equal(t, []string{
		"tick-begin 1",
		"begin system 0", "end system 0",
		"begin system 1", "end system 1",
		"tick-end 1 aborted",
	}, rec.take())

	_, err = shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)

	calls := rec.take()
	assert.Equal(t, "tick-begin 1", calls[0])
	assert.Equal(t, "tick-end 1 committed", calls[len(calls)-1])
}

// TestObserverInitSystemsAfterReset: the tick after a reset reports the Init systems first, by
// their index in InitSchedule.
func TestObserverInitSystemsAfterReset(t *testing.T) {
	t.Parallel()

	shard, rec := obsShard(t)
	require.Len(t, shard.InitSchedule(), 1)

	_, err := shard.Tick(obsInput(obsCmd{Reset: true}))
	require.NoError(t, err)

	rec.take()

	_, err = shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)

	assert.Equal(t, []string{
		"tick-begin 2",
		"begin init 0", "end init 0",
		"begin system 0", "end system 0",
		"begin system 1", "end system 1",
		"begin system 2", "end system 2",
		"commit-begin", "commit-end",
		"tick-end 2 committed",
	}, rec.take())
}

// TestObserverTickSystem: a tick that runs one system reports it under its index in Schedule,
// after the Init systems when a reset left them due.
func TestObserverTickSystem(t *testing.T) {
	t.Parallel()

	shard, rec := obsShard(t)

	_, err := shard.TickSystem("obs.obsC", cardinal.TickInput{})
	require.NoError(t, err)

	assert.Equal(t, []string{
		"tick-begin 1", "begin system 2", "end system 2", "commit-begin", "commit-end", "tick-end 1 committed",
	}, rec.take())

	_, err = shard.TickSystem("obs.obsB", obsInput(obsCmd{Reset: true}))
	require.NoError(t, err)

	rec.take()

	_, err = shard.TickSystem("obs.obsA", cardinal.TickInput{})
	require.NoError(t, err)

	assert.Equal(t, []string{
		"tick-begin 3",
		"begin init 0", "end init 0",
		"begin system 0", "end system 0",
		"commit-begin", "commit-end",
		"tick-end 3 committed",
	}, rec.take())

	_, err = shard.TickSystem("obs.nope", cardinal.TickInput{})
	require.ErrorIs(t, err, cardinal.ErrUnknownSystem)
	assert.Empty(t, rec.take(), "a tick that never started is not reported")
}

// TestObserverSilentOutsideTicks: building the shard (which runs the Init systems), editing it
// from outside a tick, Checkpoint, Restore and Load make no call on the observer.
func TestObserverSilentOutsideTicks(t *testing.T) {
	t.Parallel()

	shard, rec := obsShard(t)
	assert.Empty(t, rec.take(), "NewShard ran the Init systems unobserved")

	require.NoError(t, cardinal.SetSingleton(shard, obsCount{N: 5}))

	checkpoint := shard.Checkpoint()
	require.NoError(t, shard.Restore(checkpoint))

	other, err := cardinal.NewShard(cardinal.ShardOptions{}, obsModule())
	require.NoError(t, err)
	require.NoError(t, shard.Load(other.View()))

	_ = shard.RecomputeDigest()

	assert.Empty(t, rec.take())
}

// TestObserverCalledWhileReplaying: a shard muted for replay reports its ticks like any others.
// What to do with a replayed tick's timings is the host's decision.
func TestObserverCalledWhileReplaying(t *testing.T) {
	t.Parallel()

	shard, rec := obsShard(t)
	shard.SetReplaying(true)

	_, err := shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)

	assert.Len(t, rec.take(), 10)
}

// obsCallbacks names the six methods of an Observer.
var obsCallbacks = [...]string{"TickBegin", "SystemBegin", "SystemEnd", "CommitBegin", "CommitEnd", "TickEnd"}

// obsPanicker panics in the callback named in on, or in all of them when on is empty. Given a
// shard, it also ticks it on every third call, which the shard refuses with a panic of its own.
type obsPanicker struct {
	on    string
	shard **cardinal.Shard
	calls int
	// raised counts the panics its calls ended in.
	raised uint64
}

func (p *obsPanicker) hit(name string) {
	p.calls++

	if p.shard != nil && p.calls%3 == 0 {
		p.raised++

		_, _ = (*p.shard).Tick(cardinal.TickInput{})
	}

	if p.on == "" || p.on == name {
		p.raised++

		panic("observer panic in " + name)
	}
}

func (p *obsPanicker) TickBegin(cardinal.TickNum)                     { p.hit("TickBegin") }
func (p *obsPanicker) SystemBegin(int, bool)                          { p.hit("SystemBegin") }
func (p *obsPanicker) SystemEnd(int, bool)                            { p.hit("SystemEnd") }
func (p *obsPanicker) CommitBegin()                                   { p.hit("CommitBegin") }
func (p *obsPanicker) CommitEnd()                                     { p.hit("CommitEnd") }
func (p *obsPanicker) TickEnd(cardinal.TickNum, cardinal.TickOutcome) { p.hit("TickEnd") }

// TestObserverPanicIsDropped: an observer that panics changes nothing. A shard whose observer
// panics in one callback, or in every callback, is run through the fuzz harness beside a shard
// with no observer: after every tick it must hold the model's state, report the model's changes
// and replies, and have the other shard's digest, through commits, rejections, resets and aborted
// ticks alike. The panics are counted.
func TestObserverPanicIsDropped(t *testing.T) {
	t.Parallel()

	rounds := 24
	if testing.Short() {
		rounds = 6
	}

	for _, on := range append([]string{""}, obsCallbacks[:]...) {
		name := on
		if name == "" {
			name = "every callback"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			rng := rand.New(rand.NewPCG(31, uint64(len(on))))

			for range rounds {
				data := make([]byte, 32+rng.IntN(480))
				for j := range data {
					data[j] = byte(rng.Uint32())
				}

				panicker := &obsPanicker{on: on}
				observed := runShardVsModelWith(t, data, cardinal.ShardOptions{Observer: panicker})

				count, last := observed.ObserverPanics()
				require.Equal(t, panicker.raised, count, "every panic was counted")
				require.Equal(t, count > 0, last != nil)
			}
		})
	}
}

// TestObserverPanicLeavesTickResult: with an observer that panics in every callback, a tick
// returns the result, and an aborted tick the error, that the same tick gives a shard with no
// observer.
func TestObserverPanicLeavesTickResult(t *testing.T) {
	t.Parallel()

	plain, err := cardinal.NewShard(cardinal.ShardOptions{}, obsModule())
	require.NoError(t, err)

	// The observer also calls Tick on the shard it observes. A shard refuses a call made from
	// inside a tick by panicking, and that panic is dropped like the observer's own.
	var observed *cardinal.Shard

	panicker := &obsPanicker{shard: &observed}

	observed, err = cardinal.NewShard(cardinal.ShardOptions{Observer: panicker}, obsModule())
	require.NoError(t, err)

	for i, cmd := range []obsCmd{{}, {Panic: true}, {}, {Reset: true}, {}, {Panic: true}, {}} {
		want, wantErr := plain.Tick(obsInput(cmd))
		got, gotErr := observed.Tick(obsInput(cmd))

		if wantErr != nil {
			require.ErrorIs(t, gotErr, cardinal.ErrTickAborted, "tick %d", i)
		} else {
			require.NoError(t, gotErr, "tick %d", i)
		}

		require.Equal(t, want.Tick, got.Tick, "tick %d", i)
		require.Equal(t, want.Digest, got.Digest, "tick %d", i)
		require.Equal(t, want.Changes.Reset, got.Changes.Reset, "tick %d", i)
		require.Len(t, got.Replies, len(want.Replies), "tick %d", i)
		require.Equal(t, plain.Digest(), observed.Digest(), "tick %d", i)
		require.Equal(t, plain.TickNum(), observed.TickNum(), "tick %d", i)
	}

	count, last := observed.ObserverPanics()
	require.Equal(t, panicker.raised, count, "every panic was counted")
	require.GreaterOrEqual(t, count, uint64(panicker.calls), "every call panicked")
	require.NotNil(t, last)
}

// obsCounter is an observer that does the least an observer can: it counts.
type obsCounter struct {
	ticks, systems, commits int
}

func (c *obsCounter) TickBegin(cardinal.TickNum)                     { c.ticks++ }
func (c *obsCounter) SystemBegin(int, bool)                          { c.systems++ }
func (c *obsCounter) SystemEnd(int, bool)                            {}
func (c *obsCounter) CommitBegin()                                   { c.commits++ }
func (c *obsCounter) CommitEnd()                                     {}
func (c *obsCounter) TickEnd(cardinal.TickNum, cardinal.TickOutcome) {}

// TestObservedTickDoesNotAllocate: the calls on an observer allocate nothing, so a steady-state
// tick still allocates nothing with one attached. TestSteadyStateTickDoesNotAllocate is the same
// tick with no observer.
func TestObservedTickDoesNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what escapes to the heap")
	}

	counter := &obsCounter{}
	shard, in := allocShardWith(t, cardinal.ShardOptions{Observer: counter})

	tick := func() {
		if _, err := shard.Tick(in); err != nil {
			t.Fatal(err)
		}
	}

	for range 8 {
		tick()
	}

	require.Zero(t, testing.AllocsPerRun(200, tick))
	require.Equal(t, int(shard.TickNum()), counter.ticks)
	require.Equal(t, counter.ticks, counter.commits)
	require.Equal(t, counter.ticks*len(shard.Schedule()), counter.systems)
}

// BenchmarkSteadyStateTickObserved is BenchmarkSteadyStateTick with an observer that only counts:
// the difference between the two is what the hook itself costs.
func BenchmarkSteadyStateTickObserved(b *testing.B) {
	shard, in := allocShardWith(b, cardinal.ShardOptions{Observer: &obsCounter{}})

	for range 8 {
		if _, err := shard.Tick(in); err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()

	for b.Loop() {
		if _, err := shard.Tick(in); err != nil {
			b.Fatal(err)
		}
	}
}
