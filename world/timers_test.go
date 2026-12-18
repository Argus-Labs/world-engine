package world_test

import (
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/world"
)

type ioAlarm struct{ N int }

type ioAlarmTags struct{ Tags []string }

type ioRing struct{ N int }

// ioClock is one world's timer stores.
type ioClock struct {
	alarm    world.Timers[ioAlarm]
	tags     world.Timers[ioAlarmTags]
	perWorld world.Timers[ioRing]
}

// ioNewClock builds a world with the ioClock timer stores.
func ioNewClock(t *testing.T) (*world.World, *ioGame, *ioClock) {
	t.Helper()

	clock := &ioClock{}
	w, g := ioNew(t, func(reg *world.Registry) {
		clock.alarm = world.NewTimers[ioAlarm](reg, "io.Alarm")
		clock.tags = world.NewTimers[ioAlarmTags](reg, "io.AlarmTags")
		clock.perWorld = world.NewTimers[ioRing](reg, "io.Ring", world.PerWorld)
	})

	return w, g, clock
}

// ioFired collects what each tick fired.
type ioFired map[world.TickNum][]int

func (f ioFired) fire(ctx *world.Context, tm world.Timers[ioAlarm]) {
	for msg := range tm.Fire(ctx) {
		f[ctx.Tick] = append(f[ctx.Tick], msg.N)
	}
}

func TestTimersAfterDelay(t *testing.T) {
	t.Parallel()

	w, g, clock := ioNewClock(t)
	fired := ioFired{}

	g.update = func(ctx *world.Context) {
		fired.fire(ctx, clock.alarm)

		if ctx.Tick == 1 {
			clock.alarm.After(ctx, 0, ioAlarm{N: 0})
			clock.alarm.After(ctx, 3, ioAlarm{N: 3})
			clock.alarm.After(ctx, 1, ioAlarm{N: 1})
		}
	}

	ioTick(t, w)

	if n := clock.alarm.Len(); n != 3 {
		t.Errorf("Len = %d, want 3", n)
	}

	for range 4 {
		ioTick(t, w)
	}

	want := ioFired{2: {0, 1}, 4: {3}}
	if len(fired) != len(want) || !slices.Equal(fired[2], want[2]) || !slices.Equal(fired[4], want[4]) {
		t.Errorf("fired %v, want %v", fired, want)
	}

	if n := clock.alarm.Len(); n != 0 {
		t.Errorf("Len = %d after everything fired, want 0", n)
	}
}

func TestTimersFireOrder(t *testing.T) {
	t.Parallel()

	w, g, clock := ioNewClock(t)
	fired := ioFired{}

	g.update = func(ctx *world.Context) {
		switch ctx.Tick {
		case 1:
			clock.alarm.After(ctx, 3, ioAlarm{N: 'A'}) // due 4, seq 0
			clock.alarm.After(ctx, 1, ioAlarm{N: 'B'}) // due 2, seq 1
			clock.alarm.After(ctx, 3, ioAlarm{N: 'C'}) // due 4, seq 2
		case 2:
			clock.alarm.After(ctx, 2, ioAlarm{N: 'D'}) // due 4, seq 3
			clock.alarm.After(ctx, 1, ioAlarm{N: 'E'}) // due 3, seq 4
		case 5:
			fired.fire(ctx, clock.alarm)
		}
	}

	for range 5 {
		ioTick(t, w)
	}

	if want := []int{'B', 'E', 'A', 'C', 'D'}; !slices.Equal(fired[5], want) {
		t.Errorf("fired %c, want %c", fired[5], want)
	}
}

func TestTimersEarlyBreakLeavesTheRest(t *testing.T) {
	t.Parallel()

	w, g, clock := ioNewClock(t)

	var (
		first, rest []int
		lenAfter    int
	)

	g.update = func(ctx *world.Context) {
		switch ctx.Tick {
		case 1:
			for n := range 3 {
				clock.alarm.After(ctx, 1, ioAlarm{N: n})
			}
		case 2:
			for msg := range clock.alarm.Fire(ctx) {
				first = append(first, msg.N)
				// Set while firing with no delay: due next tick, not in this pass.
				clock.alarm.After(ctx, 0, ioAlarm{N: 10 + msg.N})

				break
			}

			lenAfter = clock.alarm.Len()
		case 3:
			for msg := range clock.alarm.Fire(ctx) {
				rest = append(rest, msg.N)
			}
		}
	}

	for range 3 {
		ioTick(t, w)
	}

	if !slices.Equal(first, []int{0}) || lenAfter != 3 {
		t.Errorf("first pass fired %v leaving %d, want [0] leaving 3", first, lenAfter)
	}

	if want := []int{1, 2, 10}; !slices.Equal(rest, want) {
		t.Errorf("second pass fired %v, want %v", rest, want)
	}
}

func TestTimersEncodeEagerly(t *testing.T) {
	t.Parallel()

	w, g, clock := ioNewClock(t)

	scratch := make([]string, 0, 4)

	var got [][]string

	g.update = func(ctx *world.Context) {
		switch ctx.Tick {
		case 1:
			scratch = append(scratch[:0], "a", "b")
			clock.tags.After(ctx, 1, ioAlarmTags{Tags: scratch})
			scratch[0] = "mutated"
			scratch = append(scratch[:0], "c")
			clock.tags.After(ctx, 1, ioAlarmTags{Tags: scratch})
			scratch[0] = "z"
		case 2:
			for msg := range clock.tags.Fire(ctx) {
				got = append(got, msg.Tags)
			}
		}
	}

	ioTick(t, w)
	ioTick(t, w)

	if len(got) != 2 || !slices.Equal(got[0], []string{"a", "b"}) || !slices.Equal(got[1], []string{"c"}) {
		t.Errorf("fired %v, want [[a b] [c]]", got)
	}
}

func TestTimersReset(t *testing.T) {
	t.Parallel()

	w, g, clock := ioNewClock(t)

	g.update = func(ctx *world.Context) {
		switch ctx.Tick {
		case 1:
			clock.alarm.After(ctx, 5, ioAlarm{N: 1})
			clock.perWorld.After(ctx, 5, ioRing{N: 1})
		case 2:
			clock.alarm.After(ctx, 5, ioAlarm{N: 2})
			clock.perWorld.After(ctx, 5, ioRing{N: 2})
			ctx.Reset()
		}
	}

	ioTick(t, w)

	if res := ioTick(t, w); !res.Changes.Reset {
		t.Fatal("tick 2 did not reset")
	}

	if clock.alarm.Len() != 0 || clock.perWorld.Len() != 2 {
		t.Errorf("after the reset Len = %d and %d (PerWorld), want 0 and 2", clock.alarm.Len(), clock.perWorld.Len())
	}

	view := w.View()

	run, okRun := view.TimersByName("io.Alarm")
	kept, okKept := view.TimersByName("io.Ring")

	if !okRun || !okKept || run.Len() != 0 || kept.Len() != 2 || !kept.Entry().PerWorld {
		t.Errorf("view after the reset: io.Alarm %d, io.Ring %d", run.Len(), kept.Len())
	}

	if _, ok := view.TimersByName("io.Missing"); ok {
		t.Error("TimersByName found an unregistered store")
	}
}

func TestTimersViewLoad(t *testing.T) {
	t.Parallel()

	src, srcGame, srcClock := ioNewClock(t)

	srcGame.update = func(ctx *world.Context) {
		if ctx.Tick == 1 {
			srcClock.alarm.After(ctx, 3, ioAlarm{N: 'a'}) // due 4, seq 0
			srcClock.alarm.After(ctx, 1, ioAlarm{N: 'b'}) // due 2, seq 1
			srcClock.alarm.After(ctx, 3, ioAlarm{N: 'c'}) // due 4, seq 2
		}
	}

	ioTick(t, src)
	ioTick(t, src)

	view, ok := src.View().TimersByName("io.Alarm")
	if !ok || view.Len() != 3 || view.Entry().Name != "io.Alarm" {
		t.Fatalf("view of io.Alarm: ok = %v", ok)
	}

	wantItems := []struct {
		fireTick world.TickNum
		seq      uint64
	}{{2, 1}, {4, 0}, {4, 2}}
	for i, want := range wantItems {
		if item := view.Item(i); item.FireTick != want.fireTick || item.Seq != want.seq {
			t.Errorf("view item %d = {%d %d}, want %v", i, item.FireTick, item.Seq, want)
		}
	}

	w, g, clock := ioNewClock(t)
	if err := w.Load(src.View()); err != nil {
		t.Fatalf("Load: %v", err)
	}

	if n := clock.alarm.Len(); n != 3 {
		t.Fatalf("loaded Len = %d, want 3", n)
	}

	fired := ioFired{}

	g.update = func(ctx *world.Context) {
		switch ctx.Tick {
		case 3:
			// Due at 4 with the next sequence number: after every loaded message due at 4.
			clock.alarm.After(ctx, 1, ioAlarm{N: 'd'})
		case 4:
			fired.fire(ctx, clock.alarm)
		}
	}

	ioTick(t, w)
	ioTick(t, w)

	if want := []int{'b', 'a', 'c', 'd'}; !slices.Equal(fired[4], want) {
		t.Errorf("fired %c, want %c", fired[4], want)
	}
}
