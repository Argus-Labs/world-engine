package arena_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// tableLen returns how many rows a table has.
func tableLen(tb testing.TB, w *cardinaltest.World, table string) int {
	tb.Helper()

	view, ok := w.Shard().View().TableByName(table)
	require.True(tb, ok, table)

	return view.Len()
}

// TestArenaStaysBusy plays a Tier S arena for 3,000 ticks, two and a half minutes of a shard at
// 20 Hz, with four scripted players, and checks that it is the load it is meant to be for as long
// as it runs: mobs keep coming and keep dying, heroes go down and get up, every kind of command
// is both accepted and rejected, and nothing piles up.
//
// The full-stack test and the tick budget are measured on this arena. If it went quiet after a
// while, with every hero down or every mob stuck out of reach, they would measure an idle shard
// and say nothing about it.
func TestArenaStaysBusy(t *testing.T) {
	t.Parallel()

	const (
		ticks  = 3000
		window = 500
	)

	cfg := arena.TierS()
	w := newWorld(t, cfg)
	play := script{seed: 11, players: cfg.Seats, churn: true}

	var (
		accepted, rejected      = map[string]int{}, map[string]int{}
		downs, revives, joined  int
		damage, deaths, effects int
		maxSlots, maxDots       int
		minMobs                 = cfg.Mobs
		slainBefore             uint64
		spawnedBefore           uint64
	)

	for tick := range ticks {
		commands := play.step(t, w, tick)
		w.Tick()

		for _, c := range commands {
			switch err := c.result.Err(); {
			case err == nil:
				accepted[c.kind]++
			case cardinal.IsRejection(err):
				rejected[c.kind]++
			default:
				require.NoError(t, err, "a %s command at tick %d", c.kind, tick)
			}
		}

		downs += len(cardinaltest.Events[combat.PlayerDowned](w))
		revives += len(cardinaltest.Events[arena.HeroRevived](w))
		joined += len(cardinaltest.Events[arena.Welcome](w))
		damage += len(cardinaltest.Events[combat.DamageApplied](w))
		deaths += len(cardinaltest.Events[combat.EnemyDeath](w))
		effects += len(cardinaltest.Events[combat.StatusEffectApplied](w))

		maxSlots = max(maxSlots, w.Shard().View().EntitySlots())
		maxDots = max(maxDots, tableLen(t, w, "combat.DoT"))

		// The arena is never fuller than it should be, and once filled it stays mostly full: a
		// swing can take a dozen mobs in a tick, and the spawner replaces a few a tick.
		mobs := tableLen(t, w, "arena.Mob")
		if tick > 100 {
			minMobs = min(minMobs, mobs)
		}

		require.LessOrEqual(t, mobs, cfg.Mobs+1, "tick %d", tick)

		if (tick+1)%window == 0 {
			wave := cardinaltest.GetSingleton[arena.Wave](w)

			// Something died and something was spawned in every window, the last as the first.
			require.Greater(t, wave.Slain, slainBefore+10, "ticks %d to %d", tick+1-window, tick)
			require.Greater(t, wave.Spawned, spawnedBefore+10, "ticks %d to %d", tick+1-window, tick)

			slainBefore, spawnedBefore = wave.Slain, wave.Spawned
		}
	}

	wave := cardinaltest.GetSingleton[arena.Wave](w)

	t.Logf("%d ticks: %d spawned, %d slain (%d bosses); %d downs, %d revives; %d damage events, %d death "+
		"events, %d status effects; at most %d entity slots and %d DoTs, at least %d mobs alive",
		ticks, wave.Spawned, wave.Slain, wave.BossSlain, downs, revives, damage, deaths, effects, maxSlots, maxDots,
		minMobs)
	t.Logf("accepted %v", accepted)
	t.Logf("rejected %v", rejected)

	assert.GreaterOrEqual(t, minMobs, cfg.Mobs*3/4, "the arena emptied faster than it fills")
	assert.Equal(t, cfg.Seats, joined, "every player was seated, once")
	assert.Positive(t, downs)
	assert.Positive(t, revives)
	assert.Greater(t, damage, ticks, "more than one hit a tick")
	assert.Positive(t, effects)

	// Entity slots are reused, not piled up: at any time there are the heroes, their abilities,
	// the mobs and what hangs on the mobs (their DoTs and buffs are their children), however many
	// have come and gone.
	assert.Less(t, maxSlots, 6*cfg.Mobs)
	assert.Greater(t, int(wave.Spawned), 6*cfg.Mobs, "too few mobs came and went for the bound to mean anything")

	for _, kind := range []string{"move", "cast", "swing", "attack", "inflict"} {
		assert.Positive(t, accepted[kind], "no %s command was accepted", kind)
		assert.Positive(t, rejected[kind], "no %s command was rejected", kind)
	}
}

// TestArenaIsDeterministic runs the same scripted arena twice, with players that leave and come
// back, ticks that abort and runs that end, and requires the same digest after every tick.
func TestArenaIsDeterministic(t *testing.T) {
	t.Parallel()

	cfg := arena.TierS()
	cfg.Mobs = 80
	cfg.RunTicks = 350
	cfg.Chaos = true

	play := script{seed: 3, players: cfg.Seats, churn: true, chaos: true}

	aborted := 0

	cardinaltest.RequireDeterministic(t, 1200,
		func() *cardinaltest.World { return newWorld(t, cfg) },
		func(w *cardinaltest.World, tick int) {
			tripped := false

			for _, c := range play.step(t, w, tick) {
				tripped = tripped || c.kind == "trip"
			}

			// RequireDeterministic ticks with Tick, which fails the test on a tick that aborts. A
			// tick this script trips is run here instead: it aborts, its inputs are gone with it,
			// and the tick RequireDeterministic then runs and compares starts from the state
			// before it.
			if tripped {
				_, err := w.TickErr()
				require.ErrorIs(t, err, cardinal.ErrTickAborted)

				aborted++
			}
		})

	require.Positive(t, aborted, "the script tripped no tick")
	t.Logf("%d ticks aborted across the two runs", aborted)
}
