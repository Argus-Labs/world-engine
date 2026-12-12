package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/player_authorization_integration_test.go.
//
// Rampage's file boots a real shard (embedded NATS, ConnectRPC, the shipped catalog) and sends
// commands with an X-Player-Id header, because that is the only way its old engine stamps a
// command with its sender. Here the sender travels with the command: World.Send takes the identity
// the host verified, and InflictStatusEffectCommandSystem reads it as the command's Sender. The
// three tests of the inflict command are ported on that. The transport is the host's and is not
// part of the port; the cast router and ability acquisition tests of the file drive systems the
// port does not have (see testdata/manifest.tsv).
//
// Rampage reads the outcome from an observer system after 300 ms of wall time; here the tick that
// handles the command is run, then the rest of those 300 ms, and the state is read directly.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const (
	authPlayerAlice = "alice@rampage.test"
	authPlayerBob   = "bob@rampage.test"
	// authSettleTicks is the 300 ms Rampage's tests give the world to process a command.
	authSettleTicks = 300 * combat.ServerTickRateHz / 1000
)

// authRun is the world of one test and the entities its seed creates.
type authRun struct {
	w *cardinaltest.World

	alice cardinal.Identity

	aliceEntity cardinal.Entity
	bobEntity   cardinal.Entity
	botEntity   cardinal.Entity
	mobEntity   cardinal.Entity
}

// newAuthRun seeds two real players with distinct identities, an identity-less bot and a mob
// stand-in, with debug commands on (inflict_status_effect is a debug command).
func newAuthRun(t *testing.T) *authRun {
	t.Helper()

	w := newCombatWorld(t, combat.Config{})
	cardinaltest.SetSingleton(w, combat.DebugFlags{EnableDebugCommands: true})

	r := &authRun{w: w, alice: w.Player(authPlayerAlice)}
	r.aliceEntity = spawnPlayer(w, r.alice, "Alice", 100)
	r.bobEntity = spawnPlayer(w, w.Player(authPlayerBob), "Bob", 100)

	// The bot is a player entity no identity owns.
	r.botEntity = w.Spawn("world",
		combat.PlayerTag{Nickname: "Bot", IsBot: true},
		combat.Health{HP: 100, MaxHP: 100, BaseMaxHP: 100},
		combat.Position{X: 100},
	)

	// A stand-in for a mob: it can be stunned and is no player, so the authority filter's player
	// check does not apply to it.
	r.mobEntity = w.Spawn("world", combat.Health{HP: 100, MaxHP: 100, BaseMaxHP: 100}, combat.Position{})

	return r
}

// authSendInflict sends a three-second stun as email's player and lets the world process it. It
// returns the command's reply.
func authSendInflict(r *authRun, sender cardinal.Identity, target cardinal.Entity, selector string) error {
	reply := r.w.Send(sender, combat.InflictStatusEffectCommand{
		Target:          target,
		TargetSelector:  selector,
		StatusKind:      combat.StatusKindStunned,
		DurationSeconds: 3,
	})

	r.w.TickN(authSettleTicks)

	return reply.Err()
}

// authReadStun returns the tick e is stunned until, or 0 when it is not stunned.
func authReadStun(r *authRun, e cardinal.Entity) cardinal.TickNum {
	stunned, _ := cardinaltest.Get[combat.Stunned](r.w, e)

	return stunned.UntilTick
}

// E7 — a client cannot stun another player by sending that player's entity ID as the target.
func TestInflictStatusEffectCrossPlayerBlocked(t *testing.T) {
	r := newAuthRun(t)

	// Alice tries to stun bob by name.
	err := authSendInflict(r, r.alice, r.bobEntity, "")

	bobStun := authReadStun(r, r.bobEntity)
	aliceStun := authReadStun(r, r.aliceEntity)

	if bobStun != 0 {
		t.Fatalf("cross-player stun was applied to bob (UntilTick=%d); bob must not be stunned", bobStun)
	}

	if aliceStun != 0 {
		t.Fatalf("self-infection leaked onto alice (UntilTick=%d); the dropped target must stun nobody",
			aliceStun)
	}

	// The command, left with no target it may name, is rejected instead of silently dropped.
	require.True(t, cardinal.IsRejection(err), "want a rejection, got %v", err)
}

// E8 — the "all_players" selector cannot reach another player.
func TestInflictStatusEffectAllPlayersReachesOnlySelf(t *testing.T) {
	r := newAuthRun(t)

	// Alice requests stuns on all players.
	err := authSendInflict(r, r.alice, 0, "all_players")

	bobStun := authReadStun(r, r.bobEntity)
	botStun := authReadStun(r, r.botEntity)

	if bobStun != 0 {
		t.Fatalf("all_players stunned bob (UntilTick=%d); other players must be filtered out", bobStun)
	}

	if botStun != 0 {
		t.Fatalf("all_players stunned the bot (UntilTick=%d); other avatars must be filtered out", botStun)
	}

	// Only self: alice's own avatar is the one player the selector still reaches.
	require.NoError(t, err)
	require.NotZero(t, authReadStun(r, r.aliceEntity), "all_players must still reach the sender's own avatar")
}

// E9 — mob (non-player) targeting is preserved: a non-player target is still a valid status-effect
// target, so the authority filter must not drop it.
func TestInflictStatusEffectMobTargetingPreserved(t *testing.T) {
	r := newAuthRun(t)

	// Alice stuns the mob stand-in (an entity that can carry a status but is no player). The
	// authority filter must not drop it, so the stun applies.
	err := authSendInflict(r, r.alice, r.mobEntity, "")

	mobStun := authReadStun(r, r.mobEntity)
	if mobStun == 0 {
		t.Fatal("mob target was dropped by the authority filter; non-player targets must stay valid")
	}

	require.NoError(t, err)
}
