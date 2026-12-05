package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/dash_timed_protection_test.go.
//
// Three systems of those tests are not in the port: LevelUpKnockbackSystem, which grants the level
// reward's exit window, DashHookSystem, which starts a dash, and DashStateManagerSystem, which ends
// it. What is in the port is what the tests assert through them: InvulnerabilityExpirySystem, which
// hands an expiring window over to a dash in flight, and the player damage gate of
// DamageProcessingSystem with PlayerHealthSystem behind it. So the window is set on the player
// directly, and the dash starts and ends by the two stand-ins below, which do to DashState and
// Invulnerable what Rampage's dash code does and nothing else. The port runs every system each
// tick, where Rampage's tests run one or two, and its first tick is 1; both tests place the window
// and the hits by tick number as Rampage does.
//
// Each test also lands one more hit once every protection is over, so that a hit that was blocked
// is told apart from one that never arrived.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// shippedDashTicks is how long the shipped dash lasts: abilities.json authors 6 m over 0.5 s, and no
// damageTaken, so the dash is invulnerable.
const shippedDashTicks = combat.ServerTickRateHz / 2

// A dash right after a level reward must not end the reward's 1-second exit protection when the
// dash does. The control takes the same hit at the same tick without dashing.
func TestDashKeepsLevelRewardProtection(t *testing.T) {
	for _, dash := range []bool{false, true} {
		name := "control_no_dash"
		if dash {
			name = "dash_after_reward"
		}

		t.Run(name, func(t *testing.T) {
			w, p := newTimedProtectionWorld(t)

			// The reward's exit window as LevelUpKnockbackSystem grants it at tick 0: a shield
			// source that expires one second on (level_up_knockback_system.go:374-391).
			protection := combat.Invulnerable{
				Source:        combat.InvulnerableSourceShield,
				ExpiresAtTick: w.TickNum() + combat.ServerTickRateHz,
			}
			cardinaltest.Set(w, p, protection)
			require.Equal(t, combat.InvulnerableSourceShield, mustGet[combat.Invulnerable](t, w, p).Source)
			require.Equal(t, cardinal.TickNum(20), mustGet[combat.Invulnerable](t, w, p).ExpiresAtTick)

			if dash {
				startDashByHand(t, w, p)

				for range shippedDashTicks {
					require.True(t, mustGet[combat.DashState](t, w, p).IsDashing)
					w.Tick()
				}

				endDashByHand(w, p)
				require.False(t, mustGet[combat.DashState](t, w, p).IsDashing, "dash completed naturally")
				w.Tick()
			} else {
				w.TickN(11)
			}

			require.Less(t, w.TickNum()+1, protection.ExpiresAtTick, "hit still inside original reward protection")
			hitDasher(w, p)
			require.Equal(
				t,
				100,
				mustGet[combat.Health](t, w, p).HP,
				"dash must not shorten the reward's 1-second protection",
			)

			// The window runs out at its own tick, and from then on the same hit lands.
			for w.TickNum()+1 < protection.ExpiresAtTick {
				require.Equal(t, protection, mustGet[combat.Invulnerable](t, w, p))
				w.Tick()
			}

			hitDasher(w, p)
			require.False(t, cardinaltest.Has[combat.Invulnerable](w, p), "the reward's protection is over")
			require.Equal(t, 75, mustGet[combat.Health](t, w, p).HP, "the same hit lands once the window is over")
		})
	}
}

// A timed window that ends while a dash is in flight hands over to the dash's own invulnerability,
// which then ends with the dash.
func TestDashCoversATimedWindowThatEndsMidDash(t *testing.T) {
	w, p := newTimedProtectionWorld(t)
	cardinaltest.Set(w, p, combat.Invulnerable{Source: combat.InvulnerableSourceShield, ExpiresAtTick: 4})
	startDashByHand(t, w, p)
	require.Equal(t, combat.InvulnerableSourceShield, mustGet[combat.Invulnerable](t, w, p).Source,
		"the dash leaves the running window in place")

	for w.TickNum()+1 < 6 {
		w.Tick()
	}

	require.True(t, mustGet[combat.DashState](t, w, p).IsDashing, "the window ended before the dash")
	require.Equal(t, combat.Invulnerable{Source: combat.InvulnerableSourceDash}, mustGet[combat.Invulnerable](t, w, p))
	hitDasher(w, p)
	require.Equal(t, 100, mustGet[combat.Health](t, w, p).HP, "the rest of the dash is still invulnerable")

	// DashStateManagerSystem ends the dash that started on tick 0 in tick 10. The stand-in ends it
	// right after that tick.
	for w.TickNum() < shippedDashTicks {
		w.Tick()
		require.Equal(t, combat.Invulnerable{Source: combat.InvulnerableSourceDash},
			mustGet[combat.Invulnerable](t, w, p), "the dash's invulnerability lasts as long as the dash")
	}

	endDashByHand(w, p)
	require.False(t, mustGet[combat.DashState](t, w, p).IsDashing, "dash completed naturally")
	require.False(t, cardinaltest.Has[combat.Invulnerable](w, p), "no invulnerability is left once the dash is over")
	hitDasher(w, p)
	require.Equal(t, 75, mustGet[combat.Health](t, w, p).HP, "protection ends with the dash")
}

// newTimedProtectionWorld is a running game with one player at full health who is not dashing.
func newTimedProtectionWorld(t *testing.T) (*cardinaltest.World, cardinal.Entity) {
	t.Helper()

	w := newCombatWorld(t, combat.Config{})
	p := spawnPlayer(w, w.Player("dasher"), "Dasher", 100)
	cardinaltest.Set(w, p, combat.Position{X: 10, Y: 10})
	cardinaltest.Set(w, p, combat.DashState{})

	return w, p
}

// startDashByHand starts the shipped dash for the player in place of Rampage's DashHookSystem. Of
// what that system does, the port's state holds two things (dash_hook_system.go:157-181): the dash
// state, and the dash's invulnerability, which GrantDashInvulnerability
// (shards/gameplay/system/dash_state_manager.go:217-223) leaves out while a timed window is still
// running on the tick the hook runs.
func startDashByHand(t *testing.T, w *cardinaltest.World, player cardinal.Entity) {
	t.Helper()

	cardinaltest.Set(w, player, combat.DashState{IsDashing: true})

	protection, _ := cardinaltest.Get[combat.Invulnerable](w, player)
	hookTick := w.TickNum() + 1
	timedWindowRunning := protection.ExpiresAtTick != 0 && hookTick < protection.ExpiresAtTick

	if protection.Source != combat.InvulnerableSourceDash && !timedWindowRunning {
		cardinaltest.Set(w, player, combat.Invulnerable{Source: combat.InvulnerableSourceDash})
	}

	require.True(t, mustGet[combat.DashState](t, w, player).IsDashing, "real dash hook executed")
}

// endDashByHand ends the player's dash in place of Rampage's DashStateManagerSystem, as its
// CancelDash does (shards/gameplay/system/dash_state_manager.go:143-152 and :201-214): the dash
// state is cleared, and the invulnerability is released only when the dash is its source. With no
// debug flag the base source it goes back to is none, which is no Invulnerable row here.
func endDashByHand(w *cardinaltest.World, player cardinal.Entity) {
	cardinaltest.Set(w, player, combat.DashState{})

	if protection, ok := cardinaltest.Get[combat.Invulnerable](w, player); ok &&
		protection.Source == combat.InvulnerableSourceDash {
		cardinaltest.Delete[combat.Invulnerable](w, player)
	}
}

// hitDasher lands a 25-damage hit on the player through damage processing and player health: Rampage's
// hitPlayer.
func hitDasher(w *cardinaltest.World, player cardinal.Entity) {
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{
		Target:          player,
		Damage:          25,
		EntityType:      combat.EntityTypePlayer,
		SourceAbilityID: "exploding_mob_blast",
	})
	w.Tick()
}
