package game_test

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/templates/multi-shard/server/bridge"
	"github.com/argus-labs/world-engine/templates/multi-shard/server/game/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

// project is the project of the test shards.
const project = "test"

func factory() world.Factory {
	return func(reg *world.Registry) world.Game {
		return game.New(reg, game.Config{Project: project})
	}
}

// newWorld returns a test world running the game shard. No link carries its messages:
// a test reads what the shard posted, and sends what the chat shard would.
func newWorld(t *testing.T, opts ...worldtest.Option) *worldtest.W {
	t.Helper()

	return worldtest.New(t, factory(), opts...)
}

// avatar returns the avatar the identity owns.
func avatar(t *testing.T, g *game.Game, id world.Identity) world.Entity {
	t.Helper()

	e, _, ok := g.Players.FirstOwnedBy(id)
	require.True(t, ok, "%s has no avatar", id)

	return e
}

// join puts a player called Alice in the game.
func join(t *testing.T, w *worldtest.W, id world.Identity) world.Entity {
	t.Helper()

	joined := w.Send(id, game.Join{Nickname: "Alice"})
	w.Tick()
	require.True(t, joined.Reply().OK())

	return avatar(t, worldtest.Game[*game.Game](w), id)
}

// TestLockMatchesTheGame is the host's boot check: the types the shard registers are the ones
// world.lock pins, and the generated codecs were generated from that lock. It fails when a
// type changed and `world gen` was not run.
func TestLockMatchesTheGame(t *testing.T) {
	t.Parallel()

	w, err := world.NewDefinition(game.Definition(game.Config{Project: project}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	catalog, err := game.WireCatalog(w.Schema())
	require.NoError(t, err, "run `world gen ./server/game/game` and commit what it writes")

	// The messages between the shards are in the lock under the bridge namespace.
	_, ok := catalog.ByName(bridge.MovedName)
	assert.True(t, ok)
}

func TestJoinGivesAnAvatarAndTellsTheChat(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	g := worldtest.Game[*game.Game](w)
	alice := w.Player("alice")

	joined := w.Send(alice, game.Join{Nickname: "Alice", X: 1, Y: 2})
	w.Tick()
	require.True(t, joined.Reply().OK())

	e := avatar(t, g, alice)

	position, _ := g.Position.Get(e)
	assert.Equal(t, game.Position{X: 1, Y: 2}, position)

	activity, _ := g.Activity.Get(e)
	assert.Equal(t, game.Activity{Online: true, LastActive: w.TickNum()}, activity)

	assert.Equal(t,
		[]game.PlayerJoined{{Player: alice, Nickname: "Alice", X: 1, Y: 2}},
		worldtest.Events[game.PlayerJoined](w),
	)

	// The message for the chat shard is posted to its address, and stays in the outbox until the
	// host says the broker has it.
	posted := worldtest.Posted[bridge.Moved](w)
	require.Len(t, posted, 1)
	assert.Equal(t, bridge.Chat(project), posted[0].To)
	assert.Equal(t, bridge.Moved{Player: alice, Nickname: "Alice", X: 1, Y: 2}, posted[0].Body)
	assert.Len(t, worldtest.Outbox[bridge.Moved](w), 1)

	w.Ack(posted[0].ID)
	w.Tick()
	assert.Empty(t, worldtest.Outbox[bridge.Moved](w))

	// A player has one avatar, and it needs a name.
	again := w.Send(alice, game.Join{Nickname: "Alice"})
	unnamed := w.Send(w.Player("bob"), game.Join{})
	w.Tick()

	assert.Equal(t, world.CodeRejected, again.Reply().Code)
	assert.Contains(t, again.Reply().Message, "already")
	assert.Equal(t, world.CodeRejected, unnamed.Reply().Code)
	assert.Empty(t, worldtest.Posted[bridge.Moved](w), "a rejected command posts nothing")
}

func TestMoveTellsTheClientsAndTheChat(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	g := worldtest.Game[*game.Game](w)
	alice := w.Player("alice")
	e := join(t, w, alice)

	moved := w.Send(alice, game.Move{X: 3, Y: 4})
	stranger := w.Send(w.Player("bob"), game.Move{X: 9, Y: 9})
	w.Tick()

	require.True(t, moved.Reply().OK())
	assert.Equal(t, world.CodeRejected, stranger.Reply().Code)
	assert.Contains(t, stranger.Reply().Message, "join")

	position, _ := g.Position.Get(e)
	assert.Equal(t, game.Position{X: 3, Y: 4}, position)
	assert.Equal(t, []game.PlayerMoved{{Player: alice, X: 3, Y: 4}}, worldtest.Events[game.PlayerMoved](w))

	posted := worldtest.Posted[bridge.Moved](w)
	require.Len(t, posted, 1)
	assert.Equal(t, bridge.Moved{Player: alice, Nickname: "Alice", X: 3, Y: 4}, posted[0].Body)
}

func TestLeaveRemovesTheAvatar(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	g := worldtest.Game[*game.Game](w)
	alice := w.Player("alice")
	e := join(t, w, alice)

	left := w.Send(alice, game.Leave{})
	w.Tick()
	require.True(t, left.Reply().OK())

	assert.False(t, g.Players.Has(e))
	assert.Equal(t, []game.PlayerLeft{{Player: alice}}, worldtest.Events[game.PlayerLeft](w))

	twice := w.Send(alice, game.Leave{})
	w.Tick()
	assert.Equal(t, world.CodeRejected, twice.Reply().Code)
}

func TestAnIdlePlayerGoesOfflineAndComesBackWithAMove(t *testing.T) {
	t.Parallel()

	// One tick a second, so that the five minutes are 300 ticks.
	w := newWorld(t, worldtest.WithOptions(world.Options{TickRate: 1}))
	g := worldtest.Game[*game.Game](w)
	alice := w.Player("alice")
	e := join(t, w, alice)
	joinedAt := w.TickNum()

	idle := int(game.IdleAfter.Seconds())

	w.TickN(idle - 1)

	activity, _ := g.Activity.Get(e)
	assert.True(t, activity.Online, "one tick short of the limit")

	w.Tick()

	activity, _ = g.Activity.Get(e)
	assert.Equal(t, game.Activity{Online: false, LastActive: joinedAt}, activity)
	assert.Equal(t, []game.PlayerLeft{{Player: alice}}, worldtest.Events[game.PlayerLeft](w))

	// It is told once.
	w.Tick()
	assert.Empty(t, worldtest.Events[game.PlayerLeft](w))

	back := w.Send(alice, game.Move{X: 5, Y: 5})
	w.Tick()
	require.True(t, back.Reply().OK())

	activity, _ = g.Activity.Get(e)
	assert.True(t, activity.Online)
	assert.Equal(t,
		[]game.PlayerJoined{{Player: alice, Nickname: "Alice", X: 5, Y: 5}},
		worldtest.Events[game.PlayerJoined](w),
	)
}

func TestWhatAPlayerSaysInChatShowsOverItsAvatar(t *testing.T) {
	t.Parallel()

	w := newWorld(t, worldtest.WithOptions(world.Options{TickRate: 1}))
	g := worldtest.Game[*game.Game](w)
	alice := w.Player("alice")
	e := join(t, w, alice)

	// The chat shard's message arrives as a command whose sender is that shard.
	chatShard := bridge.Chat(project).Identity()

	heard := w.Send(chatShard, bridge.Said{Player: alice, Text: "hello"})
	absent := w.Send(chatShard, bridge.Said{Player: w.Player("bob"), Text: "anyone?"})
	w.Tick()

	require.True(t, heard.Reply().OK())
	require.True(t, absent.Reply().OK(), "a player who chats without an avatar is no error")

	speech, ok := g.Speech.Get(e)
	require.True(t, ok)
	assert.Equal(t, "hello", speech.Text)

	// It fades after SpeechLasts.
	w.TickN(int(game.SpeechLasts.Seconds()) - 1)
	assert.True(t, g.Speech.Has(e))

	w.Tick()
	assert.False(t, g.Speech.Has(e))

	// Only a shard may send it.
	forged := w.Send(alice, bridge.Said{Player: alice, Text: "I am the chat"})
	w.Tick()
	assert.Equal(t, world.CodeForbidden, forged.Reply().Code)
	require.ErrorIs(t, forged.Err(), world.ErrSenderNotAllowed)
}

// TestGameRestoresCleanly verifies that snapshotting and restoring at arbitrary ticks produces
// the exact same state as running straight through.
func TestGameRestoresCleanly(t *testing.T) {
	t.Parallel()

	chatShard := bridge.Chat(project).Identity()

	worldtest.FuzzRestore(t, factory(), 400, func(w *worldtest.W, tick int) {
		player := w.Player([]string{"alice", "bob", "carol"}[tick%3])

		switch {
		case tick < 3:
			w.Send(player, game.Join{Nickname: "player", X: int32(tick), Y: 0})
		case tick%97 == 0:
			w.Send(player, game.Leave{})
		case tick%11 == 0:
			w.Send(chatShard, bridge.Said{Player: player, Text: "hello"})
		case tick%5 == 0:
			w.Send(player, game.Move{X: int32(tick % 17), Y: int32(tick % 13)})
		}

		w.Tick()

		// Acknowledge what the last tick posted, as a host does once the broker has it.
		for _, posted := range worldtest.Posted[bridge.Moved](w) {
			w.Ack(posted.ID)
		}
	})
}

// TestAPlayerJoinsAndMovesWhenTheChatCannotBeTold: an outbox that holds all it may for the chat
// shard refuses the posts, and the game goes on without them. The player joins and moves, and
// the shard logs a warning for each message the chat does not get.
func TestAPlayerJoinsAndMovesWhenTheChatCannotBeTold(t *testing.T) {
	t.Parallel()

	var logged bytes.Buffer

	// The outbox holds one message for the chat shard, which no broker ever takes.
	w := newWorld(t, worldtest.WithOptions(world.Options{
		Outbox: world.OutboxLimits{Messages: 1},
		Log:    slog.NewTextHandler(&logged, nil),
	}))
	g := worldtest.Game[*game.Game](w)

	alice, bob := w.Player("alice"), w.Player("bob")
	join(t, w, alice)
	require.Len(t, worldtest.Outbox[bridge.Moved](w), 1)

	joined := w.Send(bob, game.Join{Nickname: "Bob", X: 5, Y: 6})
	moved := w.Send(alice, game.Move{X: 3, Y: 4})
	w.Tick()

	require.True(t, joined.Reply().OK())
	require.True(t, moved.Reply().OK())

	position, _ := g.Position.Get(avatar(t, g, bob))
	assert.Equal(t, game.Position{X: 5, Y: 6}, position)
	position, _ = g.Position.Get(avatar(t, g, alice))
	assert.Equal(t, game.Position{X: 3, Y: 4}, position)

	assert.Empty(t, worldtest.Posted[bridge.Moved](w), "a refused post is not posted")
	assert.Len(t, worldtest.Outbox[bridge.Moved](w), 1)
	assert.Contains(t, logged.String(), "the chat shard is not told that a player joined")
	assert.Contains(t, logged.String(), "the chat shard is not told that a player moved")
	assert.Contains(t, logged.String(), world.ErrOutboxFull.Error())
}
