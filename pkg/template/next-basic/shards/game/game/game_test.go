package game_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/template/next-basic/shards/game/game"
)

// newWorld returns a test world running the shard's whole manifest.
func newWorld(t *testing.T) *cardinaltest.World {
	t.Helper()

	return cardinaltest.New(t, game.Modules()...)
}

// player returns the entity of the player with the given nickname.
func player(t *testing.T, w *cardinaltest.World, owner cardinal.Identity, nickname string) cardinal.Entity {
	t.Helper()

	for _, e := range w.OwnedBy(owner) {
		if tag, ok := cardinaltest.Get[game.PlayerTag](w, e); ok && tag.Nickname == nickname {
			return e
		}
	}

	require.FailNow(t, "no such player", "%s owns no player called %q", owner, nickname)

	return 0
}

// TestLockMatchesTheGame is the host's boot check: the types the manifest registers are the ones
// cardinal.lock pins, and the generated codecs were generated from that lock. It fails when a
// type changed and `world gen` was not run.
func TestLockMatchesTheGame(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, game.Modules()...)
	require.NoError(t, err)

	catalog, err := wire.BindText(shard.Schema(), game.WireLock(), game.WireCodecs()...)
	require.NoError(t, err, "run `world gen` and commit what it writes")

	// The session signals come from the framework's module and are in the game's lock too.
	_, ok := catalog.ByName("session.Connected")
	assert.True(t, ok)
}

func TestRunStartsWithTheDefaultPlayers(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	players := w.OwnedBy(cardinal.HostIdentity)
	require.Len(t, players, game.DefaultPlayers)

	for i, e := range players {
		tag, ok := cardinaltest.Get[game.PlayerTag](w, e)
		require.True(t, ok)
		assert.Equal(t, game.DefaultPlayerName(i), tag.Nickname)

		health, ok := cardinaltest.Get[game.Health](w, e)
		require.True(t, ok)
		assert.Equal(t, game.MaxHP, health.HP)
	}
}

func TestCreatePlayer(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	alice, bob := w.Player("alice"), w.Player("bob")

	created := w.Send(alice, game.CreatePlayer{Nickname: "ally"})
	w.Tick()
	require.NoError(t, created.Err())

	e := player(t, w, alice, "ally")
	health, ok := cardinaltest.Get[game.Health](w, e)
	require.True(t, ok)
	assert.Equal(t, game.MaxHP, health.HP)
	assert.Equal(t, []game.NewPlayer{{Nickname: "ally"}}, cardinaltest.Events[game.NewPlayer](w))

	// A nickname names one player, and a player needs one.
	taken := w.Send(bob, game.CreatePlayer{Nickname: "ally"})
	unnamed := w.Send(bob, game.CreatePlayer{})
	w.Tick()

	require.ErrorContains(t, taken.Err(), "taken")
	assert.True(t, cardinal.IsRejection(taken.Err()))
	require.Error(t, unnamed.Err())
	assert.Empty(t, w.OwnedBy(bob), "a rejected command leaves no trace")
	assert.Empty(t, cardinaltest.Events[game.NewPlayer](w))
}

func TestAttackWoundsAndRegenHeals(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	alice := w.Player("alice")
	target := player(t, w, cardinal.HostIdentity, game.DefaultPlayerName(3))

	hit := w.Send(alice, game.AttackPlayer{Target: game.DefaultPlayerName(3), Damage: 30})
	w.Tick()
	require.NoError(t, hit.Err())

	// Regeneration runs before the attack in a tick, so the wound is whole at the tick's end.
	health, _ := cardinaltest.Get[game.Health](w, target)
	assert.Equal(t, game.MaxHP-30, health.HP)

	w.TickN(10)

	health, _ = cardinaltest.Get[game.Health](w, target)
	assert.Equal(t, game.MaxHP-20, health.HP)

	// It stops at full health.
	w.TickN(100)

	health, _ = cardinaltest.Get[game.Health](w, target)
	assert.Equal(t, game.MaxHP, health.HP)

	missed := w.Send(alice, game.AttackPlayer{Target: "nobody", Damage: 1})
	w.Tick()
	require.Error(t, missed.Err())
	assert.True(t, cardinal.IsRejection(missed.Err()))
}

func TestKillRaisesAGravestone(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	alice := w.Player("alice")
	name := game.DefaultPlayerName(0)
	victim := player(t, w, cardinal.HostIdentity, name)

	kill := w.Send(alice, game.AttackPlayer{Target: name, Damage: game.MaxHP})
	w.Tick()
	require.NoError(t, kill.Err())

	assert.False(t, w.Alive(victim))
	assert.Equal(t, []game.PlayerDeath{{Nickname: name, Killer: alice}}, cardinaltest.Events[game.PlayerDeath](w))

	var graves []game.Gravestone

	for _, e := range w.OwnedBy(cardinal.HostIdentity) {
		if grave, ok := cardinaltest.Get[game.Gravestone](w, e); ok {
			graves = append(graves, grave)
		}
	}

	assert.Equal(t, []game.Gravestone{{Nickname: name, DiedAt: w.TickNum()}}, graves)

	// The dead cannot be attacked again.
	again := w.Send(alice, game.AttackPlayer{Target: name, Damage: 1})
	w.Tick()
	require.Error(t, again.Err())
}

func TestPresenceFollowsTheSessionSignals(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	alice, bob := w.Player("alice"), w.Player("bob")

	cardinaltest.SendSignal(w, transport.Connected{Identity: alice})
	cardinaltest.SendSignal(w, transport.Connected{Identity: bob})
	w.Tick()
	assert.Equal(t, game.Presence{Online: 2}, cardinaltest.GetSingleton[game.Presence](w))

	cardinaltest.SendSignal(w, transport.Disconnected{Identity: alice})
	w.Tick()
	assert.Equal(t, game.Presence{Online: 1}, cardinaltest.GetSingleton[game.Presence](w))

	// A restart of the host ends every session without a word.
	cardinaltest.SendSignal(w, transport.Started{StreamEpoch: 2})
	w.Tick()
	assert.Equal(t, game.Presence{}, cardinaltest.GetSingleton[game.Presence](w))
}

// TestGameIsDeterministic runs one scripted game in two worlds and compares their digests after
// every tick: the property a replay of the shard's journal relies on.
func TestGameIsDeterministic(t *testing.T) {
	t.Parallel()

	build := func() *cardinaltest.World { return newWorld(t) }

	cardinaltest.RequireDeterministic(t, 300, build, func(w *cardinaltest.World, tick int) {
		attacker := w.Player("attacker")

		switch {
		case tick == 0:
			cardinaltest.SendSignal(w, transport.Started{StreamEpoch: 1})
			cardinaltest.SendSignal(w, transport.Connected{Identity: attacker})
		case tick%50 == 10:
			w.Send(attacker, game.CreatePlayer{Nickname: "extra-" + game.DefaultPlayerName(tick)})
		case tick%7 == 0:
			w.Send(attacker, game.AttackPlayer{Target: game.DefaultPlayerName(tick % game.DefaultPlayers), Damage: 40})
		}
	})
}
