package chat_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/chat"
)

// project is the project of the test shards.
const project = "test"

// newWorld returns a test world running the shard's whole manifest. No link carries its messages:
// a test reads what the shard posted, and sends what the game shard would.
func newWorld(t *testing.T) *cardinaltest.World {
	t.Helper()

	return cardinaltest.New(t, chat.Modules(chat.Config{Project: project})...)
}

// lines returns the chat log, oldest line first. The owners are the players who spoke and, for
// the shard's own lines, the host.
func lines(w *cardinaltest.World, owners ...cardinal.Identity) []chat.Line {
	var log []chat.Line

	for _, owner := range append(owners, cardinal.HostIdentity) {
		for _, e := range w.OwnedBy(owner) {
			if line, ok := cardinaltest.Get[chat.Line](w, e); ok {
				log = append(log, line)
			}
		}
	}

	slices.SortFunc(log, func(a, b chat.Line) int { return int(a.Seq) - int(b.Seq) })

	return log
}

// TestLockMatchesTheGame is the host's boot check: the types the manifest registers are the ones
// cardinal.lock pins, and the generated codecs were generated from that lock. It fails when a
// type changed and `world gen` was not run.
func TestLockMatchesTheGame(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, chat.Modules(chat.Config{Project: project})...)
	require.NoError(t, err)

	catalog, err := wire.BindText(shard.Schema(), chat.WireLock(), chat.WireCodecs()...)
	require.NoError(t, err, "run `world gen ./shards/chat/chat` and commit what it writes")

	// The messages between the shards are in the lock under the bridge module's name.
	_, ok := catalog.ByName("bridge.Said")
	assert.True(t, ok)
}

func TestSayWritesALineAndTellsTheGame(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	alice := w.Player("alice")

	said := w.Send(alice, chat.Say{Text: "hello"})
	w.Tick()
	require.NoError(t, said.Err())

	// The game shard has not reported alice, so she speaks under her identity.
	assert.Equal(t,
		[]chat.Line{{Seq: 1, Author: string(alice), Text: "hello", At: w.TickNum()}},
		lines(w, alice),
	)
	assert.Equal(t, []chat.Spoke{{Author: string(alice), Text: "hello"}}, cardinaltest.Events[chat.Spoke](w))

	posted := cardinaltest.Posted[bridge.Said](w)
	require.Len(t, posted, 1)
	assert.Equal(t, bridge.Game(project), posted[0].To)
	assert.Equal(t, bridge.Said{Player: alice, Text: "hello"}, posted[0].Body)

	// A line has something in it, and not too much.
	empty := w.Send(alice, chat.Say{})
	long := w.Send(alice, chat.Say{Text: string(make([]byte, chat.MaxText+1))})
	w.Tick()

	require.Error(t, empty.Err())
	require.ErrorContains(t, long.Err(), "at most")
	assert.True(t, cardinal.IsRejection(long.Err()))
	assert.Empty(t, cardinaltest.Posted[bridge.Said](w), "a rejected command posts nothing")
}

func TestTheChatHearsWhereAPlayerIs(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	alice := w.Player("alice")

	// The game shard's message arrives as a command whose sender is that shard.
	game := bridge.Game(project).Identity()

	joined := w.Send(game, bridge.Moved{Player: alice, Nickname: "Alice", X: 1, Y: 2})
	w.Tick()
	require.NoError(t, joined.Err())

	moved := w.Send(game, bridge.Moved{Player: alice, Nickname: "Alice", X: 3, Y: 4})
	w.Tick()
	require.NoError(t, moved.Err())

	// One member for the player, with the place the game last saw her.
	members := w.OwnedBy(alice)
	require.Len(t, members, 1)

	member, _ := cardinaltest.Get[chat.Member](w, members[0])
	assert.Equal(t, chat.Member{Nickname: "Alice", X: 3, Y: 4}, member)

	log := lines(w)
	require.Len(t, log, 2)
	assert.Equal(t, chat.Announcer, log[0].Author)
	assert.Equal(t, "Alice is at (1, 2)", log[0].Text)
	assert.Equal(t, "Alice is at (3, 4)", log[1].Text)

	// From now on she speaks under the name the game gave her.
	said := w.Send(alice, chat.Say{Text: "here"})
	w.Tick()
	require.NoError(t, said.Err())
	assert.Equal(t, []chat.Spoke{{Author: "Alice", Text: "here"}}, cardinaltest.Events[chat.Spoke](w))

	// Only a shard may send it.
	forged := w.Send(alice, bridge.Moved{Player: alice, Nickname: "Mallory"})
	w.Tick()
	require.ErrorIs(t, forged.Err(), cardinal.ErrSenderNotAllowed)
}

func TestTheLogKeepsItsNewestLines(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	alice := w.Player("alice")

	const extra = 7

	for i := range chat.MaxLines + extra {
		w.Send(alice, chat.Say{Text: fmt.Sprintf("line %d", i+1)})
		w.Tick()
	}

	log := lines(w, alice)
	require.Len(t, log, chat.MaxLines)
	assert.Equal(t, uint64(extra+1), log[0].Seq)
	assert.Equal(t, fmt.Sprintf("line %d", extra+1), log[0].Text)
	assert.Equal(t, chat.Log{Written: chat.MaxLines + extra}, cardinaltest.GetSingleton[chat.Log](w))
}

// TestChatIsDeterministic runs one scripted chat in two worlds and compares their digests after
// every tick: the property a replay of the shard's journal relies on.
func TestChatIsDeterministic(t *testing.T) {
	t.Parallel()

	build := func() *cardinaltest.World { return newWorld(t) }
	game := bridge.Game(project).Identity()

	cardinaltest.RequireDeterministic(t, 400, build, func(w *cardinaltest.World, tick int) {
		player := w.Player([]string{"alice", "bob", "carol"}[tick%3])

		switch {
		case tick%7 == 0:
			w.Send(game, bridge.Moved{Player: player, Nickname: "player", X: int32(tick % 17), Y: int32(tick % 13)})
		case tick%2 == 0:
			w.Send(player, chat.Say{Text: fmt.Sprintf("line %d", tick)})
		}

		// Acknowledge what the last tick posted, as a host does once the broker has it.
		for _, posted := range cardinaltest.Posted[bridge.Said](w) {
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
	w := cardinaltest.NewWithOptions(t, cardinal.ShardOptions{
		Outbox: cardinal.OutboxLimits{Messages: 1},
		Log:    slog.NewTextHandler(&logged, nil),
	}, chat.Modules(chat.Config{Project: project})...)

	alice := w.Player("alice")

	first := w.Send(alice, chat.Say{Text: "hello"})
	w.Tick()
	require.NoError(t, first.Err())
	require.Len(t, cardinaltest.Outbox[bridge.Said](w), 1)

	second := w.Send(alice, chat.Say{Text: "anyone?"})
	w.Tick()
	require.NoError(t, second.Err())

	log := lines(w, alice)
	require.Len(t, log, 2)
	assert.Equal(t, "anyone?", log[1].Text)

	assert.Empty(t, cardinaltest.Posted[bridge.Said](w), "a refused post is not posted")
	assert.Len(t, cardinaltest.Outbox[bridge.Said](w), 1)
	assert.Contains(t, logged.String(), "the game shard is not told what a player said")
	assert.Contains(t, logged.String(), cardinal.ErrOutboxFull.Error())
}
