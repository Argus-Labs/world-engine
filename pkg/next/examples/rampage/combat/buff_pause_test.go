package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/buff_pause_test.go.
//
// A tick of Rampage's TestWorld moves the clock one second; a tick here is 50 ms, so each of the
// test's seconds is 20 ticks. Rampage swaps in a new BuffManagerSystem to stand for a snapshot
// restore; here the world is snapshotted and restored for real.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// A global pause (boss intro, level-up, disconnect hold) freezes combat, so it must not spend a timed
// buff's duration: the shipped 1.5s Ice Blast slow has the same running ticks left after a 5-second
// boss intro as it would have had without one. The slow is live one running second after it lands
// and gone the next.
func TestTimedBuffKeepsRemainingDurationAcrossGlobalPause(t *testing.T) {
	const second = combat.ServerTickRateHz

	slow := shippedSpec(t, "abilities.json:ice_blast/OnAoEEnter/1")
	require.Equal(t, combat.HookApplyBuff, slow.Kind, "ice_blast ships an OnAoEEnter applyBuff slow")

	for _, tc := range []struct {
		name          string
		pausedSeconds int
		// restoreAfter restores the world from a snapshot after that many paused seconds: only
		// state survives. 0 never restores.
		restoreAfter int
	}{
		{name: "unpaused", pausedSeconds: 0},
		{name: "boss_intro_5s", pausedSeconds: 5},
		{name: "manager_rebuilt_mid_hold", pausedSeconds: 5, restoreAfter: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCombatWorld(t, combat.Config{})
			caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
			target := spawnEnemy(w, "slime", 100, combat.Position{})

			sendHook(w, combat.HookContext{Caster: caster, Target: target, AbilityID: "ice_blast", Spec: slow})
			w.Tick()
			require.Len(t, buffsOn(w, target), 1, "Ice Blast slows the target")

			cardinaltest.SetSingleton(w, combat.GamePhase{Paused: true})

			for i := range tc.pausedSeconds * second {
				if tc.restoreAfter > 0 && i == tc.restoreAfter*second {
					w.Restore(w.Snapshot())
				}

				w.Tick()
				require.Len(t, buffsOn(w, target), 1, "the slow holds while combat is frozen")
			}

			cardinaltest.SetSingleton(w, combat.GamePhase{Paused: false})

			for range second {
				w.Tick()
				require.Len(t, buffsOn(w, target), 1, "0.5s of the slow is left after the first running second")
				require.Empty(t, cardinaltest.Events[combat.StatusEffectRemoved](w))
			}

			// The slow landed one tick before the first running second, so it has 30 - 1 - 20 = 9
			// ticks left: it is on for 9 more and expires on the 10th, pause or no pause.
			removed := 0

			for i := range second {
				w.Tick()

				removed += len(cardinaltest.Events[combat.StatusEffectRemoved](w))

				if i < 9 {
					require.Len(t, buffsOn(w, target), 1, "the slow has %d ticks left", 9-i)
				} else {
					require.Empty(t, buffsOn(w, target), "the slow expires once 1.5s of combat has passed")
				}
			}

			require.Empty(t, buffsOn(w, target), "the slow expires once 1.5s of combat has passed")
			require.Equal(t, 1, removed)
		})
	}
}
