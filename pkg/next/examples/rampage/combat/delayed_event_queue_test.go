package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/delayed_event_queue_test.go.
//
// Rampage's queue is stamped in milliseconds of tick time and its tests jump the tick height; the
// port's is stamped in ticks, one tick for each 50 ms, and the world ticks its way there. Events
// are scheduled between ticks with the port's own ScheduleHook and ScheduleEnemyDeath, on the
// DelayedQueue singleton. Every tick runs the whole schedule, so a hook the queue releases goes on
// to the executor in the same tick: the released hooks are the tick's ExecuteHookSignals.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// queuedHooks returns the hooks waiting on the delayed event queue, oldest first.
func queuedHooks(w *cardinaltest.World) cardinal.List[combat.DelayedHook] {
	return cardinaltest.GetSingleton[combat.DelayedQueue](w).Hooks
}

// queuedDeaths returns the enemy deaths waiting on the delayed event queue, oldest first.
func queuedDeaths(w *cardinaltest.World) cardinal.List[combat.DelayedDeath] {
	return cardinaltest.GetSingleton[combat.DelayedQueue](w).Deaths
}

type eventStamps struct{ executeAt, createdAt cardinal.TickNum }

func stampsOf(queue combat.DelayedQueue) [2]eventStamps {
	hook, death := queue.Hooks.At(0), queue.Deaths.At(0)
	return [2]eventStamps{{hook.ExecuteAt, hook.CreatedAt}, {death.ExecuteAt, death.CreatedAt}}
}

// At exactly the TTL old, both lists still run an event that is due and keep one that is not; one
// tick later they drop the one left without running it. A restore keeps that boundary.
func TestDelayedEventsExpireOneTickPastTheTTL(t *testing.T) {
	const ttlTicks = combat.MaxDelayedEventTTLTicks

	atTTL := float32(ttlTicks) / float32(combat.ServerTickRateHz)
	pastTTL := 2 * atTTL // Not due before it expires.
	dueHook := combat.HookContext{AbilityID: "due", Spec: combat.HookSpec{Kind: combat.HookApplyDamage}}
	dueDeath := combat.EnemyDeath{Enemy: 8}

	for _, restored := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "restored"}[restored], func(t *testing.T) {
			w := newCombatWorld(t, combat.Config{})

			start := w.TickNum()
			lateHook := combat.HookContext{AbilityID: "late", Spec: combat.HookSpec{Kind: combat.HookApplyDamage}}
			scheduleHook(w, pastTTL, lateHook)
			scheduleEnemyDeath(w, pastTTL, combat.EnemyDeath{Enemy: 7})
			scheduleHook(w, atTTL, dueHook)
			scheduleEnemyDeath(w, atTTL, dueDeath)

			if restored {
				// Rampage restores into a new world. Here the queue is emptied first, so that
				// what runs below can only have come back from the snapshot.
				snap := w.Snapshot()

				cardinaltest.SetSingleton(w, combat.DelayedQueue{})
				w.Restore(snap)
			}

			// Nothing is due or stale on the way to the TTL.
			for w.TickNum() < start+ttlTicks-1 {
				w.Tick()
				require.Empty(t, ranHooks(w), "a hook ran at tick %d, before it was due", w.TickNum())
				require.Empty(t, cardinaltest.Events[combat.EnemyDeath](w),
					"a death was sent at tick %d, before it was due", w.TickNum())
			}

			w.Tick()
			require.Equal(t, start+ttlTicks, w.TickNum())
			require.Equal(t, []combat.HookContext{dueHook}, ranHooks(w), "the hook due at its TTL did not run")
			require.Equal(t, []combat.EnemyDeath{dueDeath}, cardinaltest.Events[combat.EnemyDeath](w),
				"the death due at its TTL was not sent")
			require.Equal(t, 1, queuedHooks(w).Len(), "the hook not yet due expired at its TTL")
			require.Equal(t, 1, queuedDeaths(w).Len(), "the death not yet due expired at its TTL")

			w.Tick()
			require.Zero(t, queuedHooks(w).Len(), "the hook outlived its TTL")
			require.Zero(t, queuedDeaths(w).Len(), "the death outlived its TTL")
			require.Empty(t, ranHooks(w), "an expired hook ran")
			require.Empty(t, cardinaltest.Events[combat.EnemyDeath](w), "an expired death was sent")
		})
	}
}

// The system defers both lists on the singleton while paused and runs nothing, then runs each event
// once after its remaining delay when the pause lifts.
func TestDelayedEventQueueSystemDefersBothListsWhilePaused(t *testing.T) {
	const (
		pausedTicks = 3
		delayTicks  = 2
	)

	w := newCombatWorld(t, combat.Config{})
	cardinaltest.SetSingleton(w, combat.GamePhase{Paused: true})

	start := w.TickNum()
	delay := float32(delayTicks) / float32(combat.ServerTickRateHz)
	scheduleHook(w, delay, combat.HookContext{Spec: combat.HookSpec{Kind: combat.HookApplyDamage}})
	scheduleEnemyDeath(w, delay, combat.EnemyDeath{Enemy: 7})

	before := stampsOf(cardinaltest.GetSingleton[combat.DelayedQueue](w))

	for range pausedTicks {
		w.Tick()

		if len(ranHooks(w)) != 0 || len(cardinaltest.Events[combat.EnemyDeath](w)) != 0 {
			t.Fatal("an event ran while paused")
		}
	}

	const shift cardinal.TickNum = pausedTicks

	for i, got := range stampsOf(cardinaltest.GetSingleton[combat.DelayedQueue](w)) {
		if want := (eventStamps{before[i].executeAt + shift, before[i].createdAt + shift}); got != want {
			t.Fatalf("event %d stamps = %+v, want %+v", i, got, want)
		}
	}

	cardinaltest.SetSingleton(w, combat.GamePhase{})

	due := start + pausedTicks + delayTicks
	for tick := start + pausedTicks + 1; tick <= due+2; tick++ {
		w.Tick()
		require.Equal(t, tick, w.TickNum())

		want := 0
		if tick == due {
			want = 1
		}

		hooks, deaths := ranHooks(w), cardinaltest.Events[combat.EnemyDeath](w)
		require.Len(t, hooks, want, "hooks run at tick %d, due at %d", tick, due)
		require.Len(t, deaths, want, "deaths sent at tick %d, due at %d", tick, due)
	}
}
