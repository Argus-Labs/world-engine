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

func player(t *testing.T, g *game.Game, nickname string) world.ID {
	t.Helper()

	for id, tag := range g.Tags.All() {
		if tag.Nickname == nickname {
			return id
		}
	}

	require.FailNow(t, "no such player", "no player called %q", nickname)

	return 0
}

func TestRunStartsWithTheDefaultPlayers(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, game.New)
	h.Tick()

	g := h.Game()
	require.Equal(t, game.DefaultPlayers, g.Tags.Len())

	for i := range game.DefaultPlayers {
		id := player(t, g, game.DefaultPlayerName(i))

		health, ok := g.Health.Get(id)
		require.True(t, ok)
		assert.Equal(t, game.MaxHP, health.HP)
	}
}

func TestCreatePlayer(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, game.New)
	g := h.Game()
	alice, bob := h.Player("alice"), h.Player("bob")

	h.Send(alice, game.CreatePlayer{Nickname: "ally"})
	res := h.Tick()
	require.Len(t, res.Replies, 1)
	require.True(t, res.Replies[0].OK())

	id := player(t, g, "ally")
	health, ok := g.Health.Get(id)
	require.True(t, ok)
	assert.Equal(t, game.MaxHP, health.HP)
	assert.Equal(t, []game.NewPlayer{{Nickname: "ally"}}, worldtest.Events(h, g.Created))

	h.Send(bob, game.CreatePlayer{Nickname: "ally"})
	h.Send(bob, game.CreatePlayer{})
	res = h.Tick()
	require.Len(t, res.Replies, 2)

	assert.Equal(t, world.ReplyRejected, res.Replies[0].Code)
	assert.Contains(t, res.Replies[0].Message, "taken")
	assert.Equal(t, world.ReplyRejected, res.Replies[1].Code)
	assert.Empty(t, worldtest.Events(h, g.Created))
}

func TestAttackWoundsAndRegenHeals(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, game.New)
	h.Tick()

	g := h.Game()
	alice := h.Player("alice")
	target := player(t, g, game.DefaultPlayerName(3))

	h.Send(alice, game.AttackPlayer{Target: game.DefaultPlayerName(3), Damage: 30})
	res := h.Tick()
	require.True(t, res.Replies[0].OK())

	health, _ := g.Health.Get(target)
	assert.Equal(t, game.MaxHP-30, health.HP)

	h.TickN(10)

	health, _ = g.Health.Get(target)
	assert.Equal(t, game.MaxHP-20, health.HP)

	h.TickN(100)

	health, _ = g.Health.Get(target)
	assert.Equal(t, game.MaxHP, health.HP)

	h.Send(alice, game.AttackPlayer{Target: "nobody", Damage: 1})
	res = h.Tick()
	assert.Equal(t, world.ReplyRejected, res.Replies[0].Code)
}

func TestKillRaisesAGravestone(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, game.New)
	h.Tick()

	g := h.Game()
	alice := h.Player("alice")
	name := game.DefaultPlayerName(0)
	victim := player(t, g, name)

	h.Send(alice, game.AttackPlayer{Target: name, Damage: game.MaxHP})
	res := h.Tick()
	require.True(t, res.Replies[0].OK())

	assert.False(t, g.Tags.Has(victim))
	assert.Equal(t, []game.PlayerDeath{{Nickname: name, Killer: alice}}, worldtest.Events(h, g.Deaths))

	var graves []game.Gravestone
	for _, grave := range g.Graves.All() {
		graves = append(graves, grave)
	}

	assert.Equal(t, []game.Gravestone{{Nickname: name, DiedAt: h.World().TickNum()}}, graves)

	h.Send(alice, game.AttackPlayer{Target: name, Damage: 1})
	res = h.Tick()
	assert.Equal(t, world.ReplyRejected, res.Replies[0].Code)
}

func TestPresenceAndRestore(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, game.New)

	h.Inject(session.Connected{Player: "alice"})
	h.Inject(session.Connected{Player: "bob"})
	h.Tick()
	assert.Equal(t, game.Presence{Online: 2}, h.Game().Presence.Get())

	h.Inject(session.Disconnected{Player: "alice"})
	h.Tick()
	assert.Equal(t, game.Presence{Online: 1}, h.Game().Presence.Get())

	// A restart of the host clears transient online presence while preserving players.
	h2 := h.SnapshotAndRestore()
	assert.Equal(t, game.Presence{}, h2.Game().Presence.Get())
	assert.Equal(t, game.DefaultPlayers, h2.Game().Tags.Len())

	// Running restored and unrestored worlds with identical inputs produces identical state.
	h.Do(func(*world.Context) { h.Game().Presence.Set(game.Presence{}) })
	attacker := h.Player("attacker")

	for tick := range 40 {
		if tick%10 == 0 {
			h.Send(attacker, game.AttackPlayer{Target: game.DefaultPlayerName(tick % game.DefaultPlayers), Damage: 25})
			h2.Send(attacker, game.AttackPlayer{Target: game.DefaultPlayerName(tick % game.DefaultPlayers), Damage: 25})
		}

		h.Tick()
		h2.Tick()
	}

	assert.Equal(t, h.EngineBytes(), h2.EngineBytes())
}
