package game_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/templates/basic/server/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/worldtest"
)

// newWorld returns a test world running the game.
func newWorld(t *testing.T) *worldtest.W {
	t.Helper()

	return worldtest.New(t, world.MakeFactory(game.New), worldtest.WithConnectInputs(
		func(id world.Identity) any { return session.Connected{Identity: id} },
		func(id world.Identity) any { return session.Disconnected{Identity: id} },
	))
}

// player returns the entity of the player with the given nickname.
func player(t *testing.T, g *game.Game, nickname string) world.Entity {
	t.Helper()

	for e, tag := range g.Tags.All() {
		if tag.Nickname == nickname {
			return e
		}
	}

	require.FailNow(t, "no such player", "no player called %q", nickname)

	return 0
}

// TestLockMatchesTheGame is the host's boot check: the types the game registers are the ones
// world.lock pins, and the generated codecs were generated from that lock. It fails when a
// type changed and `world gen` was not run.
func TestLockMatchesTheGame(t *testing.T) {
	t.Parallel()

	w, err := world.NewDefinition(game.Definition())
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	catalog, err := game.WireCatalog(w.Schema())
	require.NoError(t, err, "run `world gen` and commit what it writes")

	// The session signals come from world/session and are pinned in the game's lock too.
	_, ok := catalog.ByName("session.Connected")
	assert.True(t, ok)
}

func TestRunStartsWithTheDefaultPlayers(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	w.Tick()

	g := worldtest.Game[*game.Game](w)
	require.Equal(t, game.DefaultPlayers, g.Tags.Len())

	for i := range game.DefaultPlayers {
		e := player(t, g, game.DefaultPlayerName(i))

		health, ok := g.Health.Get(e)
		require.True(t, ok)
		assert.Equal(t, game.MaxHP, health.HP)
	}
}

func TestCreatePlayer(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	g := worldtest.Game[*game.Game](w)
	alice, bob := w.Player("alice"), w.Player("bob")

	reply := w.SendAndTick(alice, game.CreatePlayer{Nickname: "ally"})
	require.True(t, reply.OK(), "reply: %+v", reply)

	e := player(t, g, "ally")
	health, ok := g.Health.Get(e)
	require.True(t, ok)
	assert.Equal(t, game.MaxHP, health.HP)
	assert.Equal(t, []game.NewPlayer{{Nickname: "ally"}}, worldtest.Events[game.NewPlayer](w))

	// A nickname names one player, and a player needs one.
	taken := w.Send(bob, game.CreatePlayer{Nickname: "ally"})
	unnamed := w.Send(bob, game.CreatePlayer{})
	w.Tick()

	assert.Equal(t, world.CodeRejected, taken.Reply().Code)
	assert.Contains(t, taken.Reply().Message, "taken")
	assert.Equal(t, world.CodeRejected, unnamed.Reply().Code)

	_, _, bobOwns := g.Tags.FirstOwnedBy(bob)
	assert.False(t, bobOwns, "a rejected command leaves no trace")
	assert.Empty(t, worldtest.Events[game.NewPlayer](w))
}

func TestAttackWoundsAndRegenHeals(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	w.Tick()

	g := worldtest.Game[*game.Game](w)
	alice := w.Player("alice")
	target := player(t, g, game.DefaultPlayerName(3))

	reply := w.SendAndTick(alice, game.AttackPlayer{Target: game.DefaultPlayerName(3), Damage: 30})
	require.True(t, reply.OK(), "reply: %+v", reply)

	// Regeneration runs before attacks in a tick, so the wound is whole at the tick's end.
	health, _ := g.Health.Get(target)
	assert.Equal(t, game.MaxHP-30, health.HP)

	w.TickN(10)

	health, _ = g.Health.Get(target)
	assert.Equal(t, game.MaxHP-20, health.HP)

	// It stops at full health.
	w.TickN(100)

	health, _ = g.Health.Get(target)
	assert.Equal(t, game.MaxHP, health.HP)

	missing := w.SendAndTick(alice, game.AttackPlayer{Target: "nobody", Damage: 1})
	assert.Equal(t, world.CodeRejected, missing.Code)
}

func TestKillRaisesAGravestone(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	w.Tick()

	g := worldtest.Game[*game.Game](w)
	alice := w.Player("alice")
	name := game.DefaultPlayerName(0)
	victim := player(t, g, name)

	reply := w.SendAndTick(alice, game.AttackPlayer{Target: name, Damage: game.MaxHP})
	require.True(t, reply.OK(), "reply: %+v", reply)

	assert.False(t, g.Tags.Has(victim))
	assert.Equal(t, []game.PlayerDeath{{Nickname: name, Killer: alice}}, worldtest.Events[game.PlayerDeath](w))

	var graves []game.Gravestone
	for _, grave := range g.Graves.All() {
		graves = append(graves, grave)
	}

	assert.Equal(t, []game.Gravestone{{Nickname: name, DiedAt: w.TickNum()}}, graves)

	// The dead cannot be attacked again.
	again := w.SendAndTick(alice, game.AttackPlayer{Target: name, Damage: 1})
	assert.Equal(t, world.CodeRejected, again.Code)
}

func TestPresenceFollowsTheSessionSignals(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	g := worldtest.Game[*game.Game](w)

	alice := w.Connect("alice")
	w.Connect("bob")
	w.Tick()
	assert.Equal(t, game.Presence{Online: 2}, g.Presence.Get())

	w.Disconnect(alice)
	w.Tick()
	assert.Equal(t, game.Presence{Online: 1}, g.Presence.Get())

	// A restart of the host ends every session without a word.
	w.Restore()
	g = worldtest.Game[*game.Game](w)
	assert.Equal(t, game.Presence{}, g.Presence.Get())
}

// TestGameRestoresCleanly verifies that snapshotting and restoring at arbitrary ticks produces
// the exact same state as running straight through.
func TestGameRestoresCleanly(t *testing.T) {
	t.Parallel()

	worldtest.FuzzRestore(t, world.MakeFactory(game.New), 300, func(w *worldtest.W, tick int) {
		attacker := w.Player("attacker")

		switch {
		case tick%50 == 10:
			w.Send(attacker, game.CreatePlayer{Nickname: "extra-" + game.DefaultPlayerName(tick)})
		case tick%7 == 0:
			w.Send(attacker, game.AttackPlayer{Target: game.DefaultPlayerName(tick % game.DefaultPlayers), Damage: 40})
		}

		w.Tick()
	})
}
