// Package shards_test tests the project's two shards together: in one process with the test
// carrying their messages, and as real hosts that talk through a NATS server.
//
// It lives beside the shards and not at the root of the project: a package at the root has the
// module's name for its import path, and a project named after a package of Go's standard
// library ("arena", "log", "time") would then not build.
package shards_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/shardlink"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/chat"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/game"
)

const (
	// project is the project of the test shards.
	project = "test"
	// tickRate is the tick rate of the hosts: fast, so that a message crosses in a moment.
	tickRate = 100
	// timeout bounds every wait. It is long because a test machine may be busy.
	timeout = 2 * time.Minute
)

// -------------------------------------------------------------------------------------------------
// The two shards in one process
// -------------------------------------------------------------------------------------------------

// pair is the two shards as test worlds. No link and no broker: after every tick the test hands
// each shard what the other posted, as a command from the other shard, and acknowledges it, which
// is what the link does through NATS.
type pair struct {
	game *cardinaltest.World
	chat *cardinaltest.World
}

func newPair(t *testing.T) *pair {
	t.Helper()

	return &pair{
		game: cardinaltest.New(t, game.Modules(game.Config{Project: project})...),
		chat: cardinaltest.New(t, chat.Modules(chat.Config{Project: project})...),
	}
}

// tick runs one tick of both shards and carries their messages across.
func (p *pair) tick() {
	p.game.Tick()
	p.chat.Tick()

	for _, moved := range cardinaltest.Posted[bridge.Moved](p.game) {
		p.chat.Send(bridge.Game(project).Identity(), moved.Body)
		p.game.Ack(moved.ID)
	}

	for _, said := range cardinaltest.Posted[bridge.Said](p.chat) {
		p.game.Send(bridge.Chat(project).Identity(), said.Body)
		p.chat.Ack(said.ID)
	}
}

func TestAMoveInTheGameIsHeardInTheChat(t *testing.T) {
	t.Parallel()

	p := newPair(t)
	alice := p.game.Player("alice")

	p.game.Send(alice, game.Join{Nickname: "Alice", X: 1, Y: 2})
	p.tick() // The game shard posts.
	p.tick() // The chat shard takes it.

	assert.Equal(t,
		[]chat.Spoke{{Author: chat.Announcer, Text: "Alice is at (1, 2)"}},
		cardinaltest.Events[chat.Spoke](p.chat),
	)

	p.chat.Send(alice, chat.Say{Text: "hello"})
	p.tick() // The chat shard posts.
	p.tick() // The game shard takes it.

	avatars := p.game.OwnedBy(alice)
	require.Len(t, avatars, 1)

	speech, ok := cardinaltest.Get[game.Speech](p.game, avatars[0])
	require.True(t, ok)
	assert.Equal(t, "hello", speech.Text)

	// Every message was acknowledged: nothing is left to deliver.
	p.tick()
	assert.Empty(t, cardinaltest.Outbox[bridge.Moved](p.game))
	assert.Empty(t, cardinaltest.Outbox[bridge.Said](p.chat))
}

// TestTheShardsAreDeterministic plays one script on two pairs of shards and compares the digests
// of both shards after every tick. A shard's journal can be replayed only because the same
// inputs always give the same state.
func TestTheShardsAreDeterministic(t *testing.T) {
	t.Parallel()

	first, second := newPair(t), newPair(t)
	players := []string{"alice", "bob", "carol"}

	script := func(p *pair, tick int) {
		player := p.game.Player(players[tick%len(players)])

		switch {
		case tick < len(players):
			p.game.Send(player, game.Join{Nickname: players[tick], X: int32(tick), Y: 0})
		case tick%89 == 0:
			p.game.Send(player, game.Leave{})
		case tick%7 == 0:
			p.chat.Send(player, chat.Say{Text: "hello"})
		case tick%3 == 0:
			p.game.Send(player, game.Move{X: int32(tick % 17), Y: int32(tick % 13)})
		}
	}

	for tick := range 500 {
		script(first, tick)
		script(second, tick)

		first.tick()
		second.tick()

		require.Equal(t, first.game.Digest(), second.game.Digest(), "the game shards differ after tick %d", tick)
		require.Equal(t, first.chat.Digest(), second.chat.Digest(), "the chat shards differ after tick %d", tick)
	}

	// The script did something: messages crossed in both directions.
	assert.NotZero(t, cardinaltest.GetSingleton[chat.Log](first.chat).Written)
}

// TestTheShardsAgreeOnTheMessagesTheyExchange compares the two shards' locks. Each shard numbers
// the fields of a bridge type in its own cardinal.lock, and a message is decoded by the numbers of
// the shard that receives it, so the two must pin the same fields: a field added to a bridge type
// needs `world gen` on both shards. What one shard posts the other must take as a command.
func TestTheShardsAgreeOnTheMessagesTheyExchange(t *testing.T) {
	t.Parallel()

	gameLock, err := wire.ParseLock(game.WireLock())
	require.NoError(t, err)

	chatLock, err := wire.ParseLock(chat.WireLock())
	require.NoError(t, err)

	exchanged := 0

	for _, theirs := range gameLock.Types {
		if !strings.HasPrefix(theirs.Name, bridge.ModuleName+".") {
			continue
		}

		exchanged++

		ours, ok := chatLock.Type(theirs.Name)
		require.True(t, ok, "the chat shard's lock has no %s", theirs.Name)

		assert.Equal(t, theirs.Fields, ours.Fields, "the shards number the fields of %s differently", theirs.Name)
		assert.Equal(t, theirs.Reserved, ours.Reserved, "the shards retired different fields of %s", theirs.Name)

		kinds := []wire.Kind{theirs.Kind, ours.Kind}
		slices.Sort(kinds)
		assert.Equal(t, []wire.Kind{wire.KindCommand, wire.KindOutbox}, kinds,
			"%s must be an outbox of one shard and a command of the other", theirs.Name)
	}

	assert.Equal(t, 2, exchanged, "the bridge has two messages: bridge.Moved and bridge.Said")

	for _, ours := range chatLock.Types {
		if strings.HasPrefix(ours.Name, bridge.ModuleName+".") {
			_, ok := gameLock.Type(ours.Name)
			assert.True(t, ok, "the game shard's lock has no %s", ours.Name)
		}
	}
}

// -------------------------------------------------------------------------------------------------
// The two shards as hosts
// -------------------------------------------------------------------------------------------------

// probe is a host.Link through which the test drives a shard: it admits the commands the test
// queues, as the session service admits a client's, and shows the test every tick the shard
// committed. The host calls it from the goroutine that ticks the shard.
type probe struct {
	// watch is called after every committed tick with the shard between two ticks.
	watch func(shard *cardinal.Shard, res *cardinal.TickResult)

	shard *cardinal.Shard

	mu       sync.Mutex
	queued   []cardinal.Input
	seq      uint64
	rejected []string
}

var _ host.Link = (*probe)(nil)

// send queues a command for the shard's next tick.
func (p *probe) send(from cardinal.Identity, command any) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.seq++
	p.queued = append(p.queued, cardinal.Input{Sender: from, Seq: p.seq, Body: command})
}

// refused returns the replies to the test's commands that were not ok.
func (p *probe) refused() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Clone(p.rejected)
}

func (p *probe) Recovered(shard *cardinal.Shard, _ uint64, _ cardinal.TickNum) error {
	p.shard = shard

	return nil
}

func (p *probe) Admit(dst []cardinal.Input) []cardinal.Input {
	p.mu.Lock()
	defer p.mu.Unlock()

	dst = append(dst, p.queued...)
	p.queued = p.queued[:0]

	return dst
}

func (p *probe) Committed(res *cardinal.TickResult, replies []cardinal.Reply) {
	p.mu.Lock()

	for _, reply := range replies {
		if !reply.OK() {
			p.rejected = append(p.rejected, string(reply.Code)+": "+reply.Message)
		}
	}

	p.mu.Unlock()

	if p.watch != nil {
		p.watch(p.shard, res)
	}
}

func (*probe) Durable(cardinal.TickNum) {}

func (*probe) Close(context.Context) error { return nil }

// startBroker runs a NATS server with JetStream inside the test, on a port the system picks.
func startBroker(t *testing.T) string {
	t.Helper()

	srv := natstest.RunServer(&server.Options{
		Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true,
		JetStream: true, StoreDir: t.TempDir(),
	})

	t.Cleanup(func() {
		srv.Shutdown()
		srv.WaitForShutdown()
	})

	return srv.ClientURL()
}

// shardOptions is what serve needs to run one of the two shards.
type shardOptions struct {
	name    string
	journal string
	nats    string
	lock    string
	codecs  []wire.Generated
	config  []byte
	modules []cardinal.ModuleDef
	probe   *probe
}

// serve boots a shard the way its main does, with a file journal, and serves it on a port the
// system picks until the returned function is called, which stops it cleanly.
func serve(t *testing.T, opts shardOptions) func() {
	t.Helper()

	log := zerolog.New(zerolog.NewTestWriter(t)).Level(zerolog.WarnLevel)

	h, err := host.New(host.Options{
		Project:      project,
		ShardID:      opts.name,
		TickRate:     tickRate,
		Listen:       "127.0.0.1:0", // never the default port: other things run on this machine
		JournalDir:   opts.journal,
		Lock:         opts.lock,
		Codecs:       opts.codecs,
		ModuleConfig: opts.config,
		AuthMode:     transport.AuthModeDev,
		Links: []host.Link{
			shardlink.New(shardlink.Options{
				Address:  cardinal.ShardAddress(project, opts.name),
				URL:      opts.nats,
				Lock:     opts.lock,
				Codecs:   opts.codecs,
				TickRate: tickRate,
				Log:      log,
			}),
			opts.probe,
		},
		Log: log,
	}, opts.modules...)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- h.Serve(ctx) }()

	var once sync.Once

	stop := func() {
		once.Do(func() {
			cancel()

			select {
			case err := <-done:
				require.NoError(t, err, "the %s shard did not stop cleanly", opts.name)
			case <-time.After(timeout):
				require.Fail(t, "the shard did not stop", "the %s shard was still running after %s", opts.name, timeout)
			}
		})
	}

	t.Cleanup(stop)

	return stop
}

func gameShard(journal, nats string, p *probe) shardOptions {
	cfg := game.Config{Project: project}

	return shardOptions{
		name: bridge.GameShard, journal: journal, nats: nats, probe: p,
		lock: game.WireLock(), codecs: game.WireCodecs(), config: cfg.Encode(), modules: game.Modules(cfg),
	}
}

func chatShard(journal, nats string, p *probe) shardOptions {
	cfg := chat.Config{Project: project}

	return shardOptions{
		name: bridge.ChatShard, journal: journal, nats: nats, probe: p,
		lock: chat.WireLock(), codecs: chat.WireCodecs(), config: cfg.Encode(), modules: chat.Modules(cfg),
	}
}

// seen is what the test's probes have collected, read and written under its lock.
type seen struct {
	mu sync.Mutex
	// lines are the texts of the lines the chat shard wrote, in order.
	lines []string
	// speech is what stands over the avatar of the player under watch in the game shard.
	speech string
	// avatars is how many avatars that player has in the game shard.
	avatars int
	// owed is how many posted messages each shard still holds in its outbox.
	owedByGame, owedByChat int
}

// TestTheShardsTalkThroughNATS runs both shards as the hosts their mains run, each with a file
// journal and a link to a NATS server the test starts: a player joins and moves in the game
// shard and the chat shard says so, the player says something in the chat shard and the game
// shard shows it, and the game shard still has the player after a restart.
func TestTheShardsTalkThroughNATS(t *testing.T) {
	t.Parallel()

	nats := startBroker(t)
	alice := cardinal.PlayerIdentity("alice")

	var saw seen

	watchGame := func(shard *cardinal.Shard, _ *cardinal.TickResult) {
		saw.mu.Lock()
		defer saw.mu.Unlock()

		saw.avatars, saw.speech = 0, ""

		for e := range shard.OwnedBy(alice) {
			saw.avatars++

			if speech, ok := cardinal.Get[game.Speech](shard, e); ok {
				saw.speech = speech.Text
			}
		}

		saw.owedByGame = len(cardinal.OutboxOf[bridge.Moved](shard))
	}

	watchChat := func(shard *cardinal.Shard, res *cardinal.TickResult) {
		saw.mu.Lock()
		defer saw.mu.Unlock()

		for _, spoke := range cardinal.EventsOf[chat.Spoke](res.Changes) {
			saw.lines = append(saw.lines, spoke.Author+": "+spoke.Text)
		}

		saw.owedByChat = len(cardinal.OutboxOf[bridge.Said](shard))
	}

	eventually := func(what string, holds func() bool) {
		t.Helper()

		require.Eventually(t, func() bool {
			saw.mu.Lock()
			defer saw.mu.Unlock()

			return holds()
		}, timeout, 5*time.Millisecond, what)
	}

	gameJournal, chatJournal := t.TempDir(), t.TempDir()
	gameProbe, chatProbe := &probe{watch: watchGame}, &probe{watch: watchChat}

	stopGame := serve(t, gameShard(gameJournal, nats, gameProbe))
	serve(t, chatShard(chatJournal, nats, chatProbe))

	// A player joins and moves in the game shard, and the chat shard hears of both, in order.
	gameProbe.send(alice, game.Join{Nickname: "Alice", X: 1, Y: 2})
	gameProbe.send(alice, game.Move{X: 3, Y: 4})

	eventually("the chat shard did not hear of the join and the move", func() bool { return len(saw.lines) >= 2 })

	// The player says something in the chat shard, and the game shard shows it.
	chatProbe.send(alice, chat.Say{Text: "hello"})

	eventually("the game shard did not hear what the player said", func() bool { return saw.speech == "hello" })
	eventually("a shard still holds a message the other has taken", func() bool {
		return saw.owedByGame == 0 && saw.owedByChat == 0
	})

	// The game shard stops and starts again on its journal: the player is still there, and the
	// chat shard was told nothing twice.
	stopGame()

	saw.mu.Lock()
	saw.avatars = 0
	saw.mu.Unlock()

	restarted := &probe{watch: watchGame}
	serve(t, gameShard(gameJournal, nats, restarted))

	eventually("the game shard lost the player in the restart", func() bool { return saw.avatars == 1 })

	restarted.send(alice, game.Move{X: 5, Y: 6})

	eventually("the chat shard did not hear of the move after the restart", func() bool { return len(saw.lines) >= 4 })

	saw.mu.Lock()
	defer saw.mu.Unlock()

	assert.Equal(t, []string{
		chat.Announcer + ": Alice is at (1, 2)",
		chat.Announcer + ": Alice is at (3, 4)",
		"Alice: hello",
		chat.Announcer + ": Alice is at (5, 6)",
	}, saw.lines)

	assert.Empty(t, gameProbe.refused())
	assert.Empty(t, chatProbe.refused())
	assert.Empty(t, restarted.refused())
}

// TestAShardServesWithoutTheBroker starts the game shard with no NATS server to reach. The
// shard serves its players all the same, and keeps what it posts until a broker is there.
func TestAShardServesWithoutTheBroker(t *testing.T) {
	t.Parallel()

	alice := cardinal.PlayerIdentity("alice")

	var saw seen

	p := &probe{watch: func(shard *cardinal.Shard, _ *cardinal.TickResult) {
		saw.mu.Lock()
		defer saw.mu.Unlock()

		saw.avatars = 0
		for range shard.OwnedBy(alice) {
			saw.avatars++
		}

		saw.owedByGame = len(cardinal.OutboxOf[bridge.Moved](shard))
	}}

	// Nothing listens on port 1.
	serve(t, gameShard(t.TempDir(), "nats://127.0.0.1:1", p))

	p.send(alice, game.Join{Nickname: "Alice"})

	require.Eventually(t, func() bool {
		saw.mu.Lock()
		defer saw.mu.Unlock()

		return saw.avatars == 1 && saw.owedByGame == 1
	}, timeout, 5*time.Millisecond, "the game shard did not take the player in, or did not keep its message")

	assert.Empty(t, p.refused())
}
