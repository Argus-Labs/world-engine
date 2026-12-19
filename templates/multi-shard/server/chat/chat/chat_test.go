package chat_test

import (
	"bytes"
	"cmp"
	"fmt"
	"log/slog"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/templates/multi-shard/server/bridge"
	"github.com/argus-labs/world-engine/templates/multi-shard/server/chat/chat"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

// project is the project of the test shards.
const project = "test"

func factory() world.Factory {
	return func(reg *world.Registry) world.Game {
		return chat.New(reg, chat.Config{Project: project})
	}
}

// newWorld returns a test world running the chat shard. No link carries its messages:
// a test reads what the shard posted, and sends what the game shard would.
func newWorld(t *testing.T, opts ...worldtest.Option) *worldtest.W {
	t.Helper()

	return worldtest.New(t, factory(), opts...)
}

// lines returns the chat log, oldest line first.
func lines(g *chat.Game) []chat.Line {
	var log []chat.Line

	for _, line := range g.Lines.All() {
		log = append(log, line)
	}

	slices.SortFunc(log, func(a, b chat.Line) int { return cmp.Compare(a.Seq, b.Seq) })

	return log
}

// TestLockMatchesTheGame is the host's boot check: the types the shard registers are the ones
// world.lock pins, and the generated codecs were generated from that lock. It fails when a
// type changed and `world gen` was not run.
func TestLockMatchesTheGame(t *testing.T) {
	t.Parallel()

	w, err := world.NewDefinition(chat.Definition(chat.Config{Project: project}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	catalog, err := chat.WireCatalog(w.Schema())
	require.NoError(t, err, "run `world gen ./server/chat/chat` and commit what it writes")

	// The messages between the shards are in the lock under the bridge namespace.
	_, ok := catalog.ByName(bridge.SaidName)
	assert.True(t, ok)
}

func TestSayWritesALineAndTellsTheGame(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	g := worldtest.Game[*chat.Game](w)
	alice := w.Player("alice")

	said := w.Send(alice, chat.Say{Text: "hello"})
	w.Tick()
	require.True(t, said.Reply().OK())

	// The game shard has not reported alice, so she speaks under her identity.
	assert.Equal(t,
		[]chat.Line{{Seq: 1, Author: string(alice), Text: "hello", At: w.TickNum()}},
		lines(g),
	)
	assert.Equal(t, []chat.Spoke{{Author: string(alice), Text: "hello"}}, worldtest.Events[chat.Spoke](w))

	posted := worldtest.Posted[bridge.Said](w)
	require.Len(t, posted, 1)
	assert.Equal(t, bridge.Game(project), posted[0].To)
	assert.Equal(t, bridge.Said{Player: alice, Text: "hello"}, posted[0].Body)

	// A line has something in it, and not too much.
	empty := w.Send(alice, chat.Say{})
	long := w.Send(alice, chat.Say{Text: string(make([]byte, chat.MaxText+1))})
	w.Tick()

	assert.Equal(t, world.CodeRejected, empty.Reply().Code)
	assert.Equal(t, world.CodeRejected, long.Reply().Code)
	assert.Contains(t, long.Reply().Message, "at most")
	assert.Empty(t, worldtest.Posted[bridge.Said](w), "a rejected command posts nothing")
}

func TestTheChatHearsWhereAPlayerIs(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	g := worldtest.Game[*chat.Game](w)
	alice := w.Player("alice")

	// The game shard's message arrives as a command whose sender is that shard.
	gameShard := bridge.Game(project).Identity()

	joined := w.Send(gameShard, bridge.Moved{Player: alice, Nickname: "Alice", X: 1, Y: 2})
	w.Tick()
	require.True(t, joined.Reply().OK())

	moved := w.Send(gameShard, bridge.Moved{Player: alice, Nickname: "Alice", X: 3, Y: 4})
	w.Tick()
	require.True(t, moved.Reply().OK())

	// One member for the player, with the place the game last saw her.
	_, member, ok := g.Members.FirstOwnedBy(alice)
	require.True(t, ok)
	assert.Equal(t, 1, g.Members.Len())
	assert.Equal(t, chat.Member{Nickname: "Alice", X: 3, Y: 4}, member)

	log := lines(g)
	require.Len(t, log, 2)
	assert.Equal(t, chat.Announcer, log[0].Author)
	assert.Equal(t, "Alice is at (1, 2)", log[0].Text)
	assert.Equal(t, "Alice is at (3, 4)", log[1].Text)

	// From now on she speaks under the name the game gave her.
	said := w.Send(alice, chat.Say{Text: "here"})
	w.Tick()
	require.True(t, said.Reply().OK())
	assert.Equal(t, []chat.Spoke{{Author: "Alice", Text: "here"}}, worldtest.Events[chat.Spoke](w))

	// Only a shard may send it.
	forged := w.Send(alice, bridge.Moved{Player: alice, Nickname: "Mallory"})
	w.Tick()
	assert.Equal(t, world.CodeForbidden, forged.Reply().Code)
	require.ErrorIs(t, forged.Err(), world.ErrSenderNotAllowed)
}

func TestTheLogKeepsItsNewestLines(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	g := worldtest.Game[*chat.Game](w)
	alice := w.Player("alice")

	const extra = 7

	for i := range chat.MaxLines + extra {
		w.Send(alice, chat.Say{Text: fmt.Sprintf("line %d", i+1)})
		w.Tick()
	}

	log := lines(g)
	require.Len(t, log, chat.MaxLines)
	assert.Equal(t, uint64(extra+1), log[0].Seq)
	assert.Equal(t, fmt.Sprintf("line %d", extra+1), log[0].Text)
	assert.Equal(t, chat.Log{Written: chat.MaxLines + extra}, g.Log.Get())
}

// TestChatRestoresCleanly verifies that snapshotting and restoring at arbitrary ticks produces
// the exact same state as running straight through.
func TestChatRestoresCleanly(t *testing.T) {
	t.Parallel()

	gameShard := bridge.Game(project).Identity()

	worldtest.FuzzRestore(t, factory(), 400, func(w *worldtest.W, tick int) {
		player := w.Player([]string{"alice", "bob", "carol"}[tick%3])

		switch {
		case tick%7 == 0:
			w.Send(gameShard, bridge.Moved{
				Player:   player,
				Nickname: "player",
				X:        int32(tick % 17),
				Y:        int32(tick % 13),
			})
		case tick%2 == 0:
			w.Send(player, chat.Say{Text: fmt.Sprintf("line %d", tick)})
		}

		w.Tick()

		// Acknowledge what the last tick posted, as a host does once the broker has it.
		for _, posted := range worldtest.Posted[bridge.Said](w) {
			w.Ack(posted.ID)
		}
	})
}

// TestALineIsWrittenWhenTheGameCannotBeTold: an outbox that holds all it may for the game shard
// refuses the post, and the chat goes on without it. The line is in the log, and the shard logs a
// warning for the message the game does not get.
func TestALineIsWrittenWhenTheGameCannotBeTold(t *testing.T) {
	t.Parallel()

	var logged bytes.Buffer

	// The outbox holds one message for the game shard, which no broker ever takes.
	w := newWorld(t, worldtest.WithOptions(world.Options{
		Outbox: world.OutboxLimits{Messages: 1},
		Log:    slog.NewTextHandler(&logged, nil),
	}))
	g := worldtest.Game[*chat.Game](w)

	alice := w.Player("alice")

	first := w.Send(alice, chat.Say{Text: "hello"})
	w.Tick()
	require.True(t, first.Reply().OK())
	require.Len(t, worldtest.Outbox[bridge.Said](w), 1)

	second := w.Send(alice, chat.Say{Text: "anyone?"})
	w.Tick()
	require.True(t, second.Reply().OK())

	log := lines(g)
	require.Len(t, log, 2)
	assert.Equal(t, "anyone?", log[1].Text)

	assert.Empty(t, worldtest.Posted[bridge.Said](w), "a refused post is not posted")
	assert.Len(t, worldtest.Outbox[bridge.Said](w), 1)
	assert.Contains(t, logged.String(), "the game shard is not told what a player said")
	assert.Contains(t, logged.String(), world.ErrOutboxFull.Error())
}
