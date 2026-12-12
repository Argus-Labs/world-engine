package game_test

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/game"
)

// project is the project of the test shards.
const project = "test"

// modules returns the shard's whole manifest.
func modules() []cardinal.ModuleDef {
	return game.Modules(game.Config{Project: project})
}

// newWorld returns a test world running the shard's whole manifest. No link carries its messages:
// a test reads what the shard posted, and sends what the chat shard would.
func newWorld(t *testing.T) *cardinaltest.World {
	t.Helper()

	return cardinaltest.New(t, modules()...)
}

// avatar returns the avatar the identity owns.
func avatar(t *testing.T, w *cardinaltest.World, id cardinal.Identity) cardinal.Entity {
	t.Helper()

	for _, e := range w.OwnedBy(id) {
		if cardinaltest.Has[game.Player](w, e) {
			return e
		}
	}

	require.FailNow(t, "no avatar", "%s has no avatar", id)

	return 0
}

// join puts a player called Alice in the game.
func join(t *testing.T, w *cardinaltest.World, id cardinal.Identity) cardinal.Entity {
	t.Helper()

	joined := w.Send(id, game.Join{Nickname: "Alice"})
	w.Tick()
	require.NoError(t, joined.Err())

	return avatar(t, w, id)
}

// TestLockMatchesTheGame is the host's boot check: the types the manifest registers are the ones
// cardinal.lock pins, and the generated codecs were generated from that lock. It fails when a
// type changed and `world gen` was not run.
func TestLockMatchesTheGame(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, modules()...)
	require.NoError(t, err)

	catalog, err := wire.BindText(shard.Schema(), game.WireLock(), game.WireCodecs()...)
	require.NoError(t, err, "run `world gen ./shards/game/game` and commit what it writes")

	// The messages between the shards are in the lock under the bridge module's name.
	_, ok := catalog.ByName("bridge.Moved")
	assert.True(t, ok)
}

func TestJoinGivesAnAvatarAndTellsTheChat(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	alice := w.Player("alice")

	joined := w.Send(alice, game.Join{Nickname: "Alice", X: 1, Y: 2})
	w.Tick()
	require.NoError(t, joined.Err())

	e := avatar(t, w, alice)

	position, _ := cardinaltest.Get[game.Position](w, e)
	assert.Equal(t, game.Position{X: 1, Y: 2}, position)

	activity, _ := cardinaltest.Get[game.Activity](w, e)
	assert.Equal(t, game.Activity{Online: true, LastActive: w.TickNum()}, activity)

	assert.Equal(t,
		[]game.PlayerJoined{{Player: alice, Nickname: "Alice", X: 1, Y: 2}},
		cardinaltest.Events[game.PlayerJoined](w),
	)

	// The message for the chat shard is posted to its address, and stays in the outbox until the
	// host says the broker has it.
	posted := cardinaltest.Posted[bridge.Moved](w)
	require.Len(t, posted, 1)
	assert.Equal(t, bridge.Chat(project), posted[0].To)
	assert.Equal(t, bridge.Moved{Player: alice, Nickname: "Alice", X: 1, Y: 2}, posted[0].Body)
	assert.Len(t, cardinaltest.Outbox[bridge.Moved](w), 1)

	w.Ack(posted[0].ID)
	w.Tick()
	assert.Empty(t, cardinaltest.Outbox[bridge.Moved](w))

	// A player has one avatar, and it needs a name.
	again := w.Send(alice, game.Join{Nickname: "Alice"})
	unnamed := w.Send(w.Player("bob"), game.Join{})
	w.Tick()

	require.ErrorContains(t, again.Err(), "already")
	assert.True(t, cardinal.IsRejection(again.Err()))
	require.Error(t, unnamed.Err())
	assert.Empty(t, cardinaltest.Posted[bridge.Moved](w), "a rejected command posts nothing")
}

func TestMoveTellsTheClientsAndTheChat(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	alice := w.Player("alice")
	e := join(t, w, alice)

	moved := w.Send(alice, game.Move{X: 3, Y: 4})
	stranger := w.Send(w.Player("bob"), game.Move{X: 9, Y: 9})
	w.Tick()

	require.NoError(t, moved.Err())
	require.ErrorContains(t, stranger.Err(), "join")

	position, _ := cardinaltest.Get[game.Position](w, e)
	assert.Equal(t, game.Position{X: 3, Y: 4}, position)
	assert.Equal(t, []game.PlayerMoved{{Player: alice, X: 3, Y: 4}}, cardinaltest.Events[game.PlayerMoved](w))

	posted := cardinaltest.Posted[bridge.Moved](w)
	require.Len(t, posted, 1)
	assert.Equal(t, bridge.Moved{Player: alice, Nickname: "Alice", X: 3, Y: 4}, posted[0].Body)
}

func TestLeaveRemovesTheAvatar(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	alice := w.Player("alice")
	e := join(t, w, alice)

	left := w.Send(alice, game.Leave{})
	w.Tick()
	require.NoError(t, left.Err())

	assert.False(t, w.Alive(e))
	assert.Equal(t, []game.PlayerLeft{{Player: alice}}, cardinaltest.Events[game.PlayerLeft](w))

	twice := w.Send(alice, game.Leave{})
	w.Tick()
	require.Error(t, twice.Err())
}

func TestAnIdlePlayerGoesOfflineAndComesBackWithAMove(t *testing.T) {
	t.Parallel()

	// One tick a second, so that the five minutes are 300 ticks.
	w := cardinaltest.NewWithOptions(t, cardinal.ShardOptions{TickRate: 1}, modules()...)
	alice := w.Player("alice")
	e := join(t, w, alice)
	joinedAt := w.TickNum()

	idle := int(game.IdleAfter.Seconds())

	w.TickN(idle - 1)

	activity, _ := cardinaltest.Get[game.Activity](w, e)
	assert.True(t, activity.Online, "one tick short of the limit")

	w.Tick()

	activity, _ = cardinaltest.Get[game.Activity](w, e)
	assert.Equal(t, game.Activity{Online: false, LastActive: joinedAt}, activity)
	assert.Equal(t, []game.PlayerLeft{{Player: alice}}, cardinaltest.Events[game.PlayerLeft](w))

	// It is told once.
	w.Tick()
	assert.Empty(t, cardinaltest.Events[game.PlayerLeft](w))

	back := w.Send(alice, game.Move{X: 5, Y: 5})
	w.Tick()
	require.NoError(t, back.Err())

	activity, _ = cardinaltest.Get[game.Activity](w, e)
	assert.True(t, activity.Online)
	assert.Equal(t,
		[]game.PlayerJoined{{Player: alice, Nickname: "Alice", X: 5, Y: 5}},
		cardinaltest.Events[game.PlayerJoined](w),
	)
}

func TestWhatAPlayerSaysInChatShowsOverItsAvatar(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewWithOptions(t, cardinal.ShardOptions{TickRate: 1}, modules()...)
	alice := w.Player("alice")
	e := join(t, w, alice)

	// The chat shard's message arrives as a command whose sender is that shard.
	chat := bridge.Chat(project).Identity()

	heard := w.Send(chat, bridge.Said{Player: alice, Text: "hello"})
	absent := w.Send(chat, bridge.Said{Player: w.Player("bob"), Text: "anyone?"})
	w.Tick()

	require.NoError(t, heard.Err())
	require.NoError(t, absent.Err(), "a player who chats without an avatar is no error")

	speech, ok := cardinaltest.Get[game.Speech](w, e)
	require.True(t, ok)
	assert.Equal(t, "hello", speech.Text)

	// It fades after SpeechLasts.
	w.TickN(int(game.SpeechLasts.Seconds()) - 1)
	assert.True(t, cardinaltest.Has[game.Speech](w, e))

	w.Tick()
	assert.False(t, cardinaltest.Has[game.Speech](w, e))

	// Only a shard may send it.
	forged := w.Send(alice, bridge.Said{Player: alice, Text: "I am the chat"})
	w.Tick()
	require.ErrorIs(t, forged.Err(), cardinal.ErrSenderNotAllowed)
}

// TestGameIsDeterministic runs one scripted game in two worlds and compares their digests after
// every tick: the property a replay of the shard's journal relies on.
func TestGameIsDeterministic(t *testing.T) {
	t.Parallel()

	build := func() *cardinaltest.World { return newWorld(t) }
	chat := bridge.Chat(project).Identity()

	cardinaltest.RequireDeterministic(t, 400, build, func(w *cardinaltest.World, tick int) {
		player := w.Player([]string{"alice", "bob", "carol"}[tick%3])

		switch {
		case tick < 3:
			w.Send(player, game.Join{Nickname: "player", X: int32(tick), Y: 0})
		case tick%97 == 0:
			w.Send(player, game.Leave{})
		case tick%11 == 0:
			w.Send(chat, bridge.Said{Player: player, Text: "hello"})
		case tick%5 == 0:
			w.Send(player, game.Move{X: int32(tick % 17), Y: int32(tick % 13)})
		}

		// Acknowledge what the last tick posted, as a host does once the broker has it.
		for _, posted := range cardinaltest.Posted[bridge.Moved](w) {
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
	w := cardinaltest.NewWithOptions(t, cardinal.ShardOptions{
		Outbox: cardinal.OutboxLimits{Messages: 1},
		Log:    slog.NewTextHandler(&logged, nil),
	}, modules()...)

	alice, bob := w.Player("alice"), w.Player("bob")
	join(t, w, alice)
	require.Len(t, cardinaltest.Outbox[bridge.Moved](w), 1)

	joined := w.Send(bob, game.Join{Nickname: "Bob", X: 5, Y: 6})
	moved := w.Send(alice, game.Move{X: 3, Y: 4})
	w.Tick()

	require.NoError(t, joined.Err())
	require.NoError(t, moved.Err())

	position, _ := cardinaltest.Get[game.Position](w, avatar(t, w, bob))
	assert.Equal(t, game.Position{X: 5, Y: 6}, position)
	position, _ = cardinaltest.Get[game.Position](w, avatar(t, w, alice))
	assert.Equal(t, game.Position{X: 3, Y: 4}, position)

	assert.Empty(t, cardinaltest.Posted[bridge.Moved](w), "a refused post is not posted")
	assert.Len(t, cardinaltest.Outbox[bridge.Moved](w), 1)
	assert.Contains(t, logged.String(), "the chat shard is not told that a player joined")
	assert.Contains(t, logged.String(), "the chat shard is not told that a player moved")
	assert.Contains(t, logged.String(), cardinal.ErrOutboxFull.Error())
}
