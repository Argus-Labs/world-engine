package session

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/sync/testdata/loadtest"
	"github.com/argus-labs/world-engine/world/wire"
)

// A real builder with writers that do not run until the test drains them.
func publishGrid(tb testing.TB, players int) (*Server, *world.World, []*session) {
	tb.Helper()

	var game *loadtest.Game

	sim, err := world.New(func(reg *world.Registry) world.Game {
		g := loadtest.New(reg).(*loadtest.Game)
		game = g

		return g
	})
	require.NoError(tb, err)

	catalog, err := wire.ReflectCatalog(sim.Schema())
	require.NoError(tb, err)
	require.NoError(tb, sim.BindCodecs(catalog.Codecs()))

	require.NoError(tb, sim.Do(func(ctx *world.Context) {
		for i := range 2048 {
			e := ctx.Entities.Spawn(world.HostIdentity)
			game.Points.Set(e, loadtest.Point{X: float64(i)})
		}
	}))

	builder, err := sync.NewBuilder(sim, catalog)
	require.NoError(tb, err)
	srv, err := New(Options{Catalog: catalog, Builder: builder, TickRate: 20, Authenticator: DevAuthenticator{}})
	require.NoError(tb, err)

	clients := make([]*session, players)

	for i := range clients {
		id := world.PlayerIdentity(fmt.Sprintf("viewer%d", i))
		key, err := builder.Connect(id, nil)
		require.NoError(tb, err)

		client := srv.newSession(tb.Context(), id)
		tb.Cleanup(client.close)
		client.syncID = key
		srv.tick.bySyncID[key] = client
		srv.tick.live[id] = client
		clients[i] = client
	}

	return srv, sim, clients
}

func TestPublishOwnsQueuedFrames(t *testing.T) {
	t.Parallel()

	srv, sim, clients := publishGrid(t, 3)
	builder := srv.opts.Builder

	var sent uint64

	// Put the shared frame both before and after one with a private
	// header. Leave all the messages queued through two more builds.
	var want [3][][]byte

	for i, client := range clients {
		res, err := sim.Tick(world.InputItem{Sender: client.identity, Body: loadtest.Step{Amount: i + 1}})
		require.NoError(t, err)
		require.NoError(t, builder.Reply(client.syncID, 12, worldv3.ReplyCode_REPLY_CODE_REJECTED, "late"))

		res.Replies = srv.Committed(res.Tick, res.Replies)
		frames, err := builder.Build(res)
		require.NoError(t, err)

		for j, frame := range frames {
			want[j] = append(want[j], frame.AppendTo(nil))
			sent += uint64(frame.Len())
		}

		srv.Publish(res.Tick, frames)
	}

	require.Equal(t, sent, srv.Stats().FrameBytes)

	for i, client := range clients {
		var got [][]byte

		err := client.writeQueued(func(msg *Message) error {
			got = append(got, msg.appendTo(nil))
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, want[i], got)
	}
}

type interleaveEvent struct {
	Label string
}

type interleaveGame struct {
	events world.Event[interleaveEvent]
	alice  world.Identity
	bob    world.Identity
}

func (g *interleaveGame) Update(ctx *world.Context) {
	// Emit 7 interleaved events so alice's frame splits b.shared at multiple cut points
	// (producing >4 parts, exercising Message.extra alongside shared-span deduplication).
	g.events.Broadcast(ctx, interleaveEvent{Label: "b1"})
	g.events.To(ctx, g.alice, interleaveEvent{Label: "a1"})
	g.events.Broadcast(ctx, interleaveEvent{Label: "b2"})
	g.events.To(ctx, g.alice, interleaveEvent{Label: "a2"})
	g.events.To(ctx, g.bob, interleaveEvent{Label: "bob1"})
	g.events.Broadcast(ctx, interleaveEvent{Label: "b3"})
	g.events.To(ctx, g.alice, interleaveEvent{Label: "a3"})
	g.events.Broadcast(ctx, interleaveEvent{Label: "b4"})
}

func TestPublishDeduplicatesSplitSharedSpansAndOverflowParts(t *testing.T) {
	t.Parallel()

	alice := world.PlayerIdentity("alice")
	bob := world.PlayerIdentity("bob")
	carol := world.PlayerIdentity("carol")

	sim, err := world.New(func(reg *world.Registry) world.Game {
		return &interleaveGame{
			events: world.NewEvent[interleaveEvent](reg, "test.Interleave"),
			alice:  alice,
			bob:    bob,
		}
	})
	require.NoError(t, err)

	catalog, err := wire.ReflectCatalog(sim.Schema())
	require.NoError(t, err)
	require.NoError(t, sim.BindCodecs(catalog.Codecs()))

	builder, err := sync.NewBuilder(sim, catalog)
	require.NoError(t, err)

	srv, err := New(Options{Catalog: catalog, Builder: builder, TickRate: 20, Authenticator: DevAuthenticator{}})
	require.NoError(t, err)

	ids := []world.Identity{alice, bob, carol}
	clients := make([]*session, len(ids))
	mirrors := make([]*sync.Mirror, len(ids))

	for i, id := range ids {
		sid, err := builder.Connect(id, nil)
		require.NoError(t, err)

		m := sync.NewMirror(catalog)
		parts, err := builder.Baseline(sid)
		require.NoError(t, err)

		for _, part := range parts {
			require.NoError(t, m.Apply(part))
		}

		client := srv.newSession(t.Context(), id)
		t.Cleanup(client.close)
		client.syncID = sid
		srv.tick.bySyncID[sid] = client
		srv.tick.live[id] = client
		clients[i] = client
		mirrors[i] = m
	}

	res, err := sim.Tick()
	require.NoError(t, err)
	srv.Committed(res.Tick, res.Replies)

	frames, err := builder.Build(res)
	require.NoError(t, err)
	require.Greater(t, len(frames[0].Parts()), 4, "alice's frame should overflow Message.rest into Message.extra")

	srv.Publish(res.Tick, frames)

	// Run another build so builder buffers are overwritten before we read queued messages.
	res2, err := sim.Tick()
	require.NoError(t, err)
	srv.Committed(res2.Tick, res2.Replies)
	_, err = builder.Build(res2)
	require.NoError(t, err)

	// Verify shared parts across alice, bob, and carol alias the same single arena copy
	// (no duplicate copy of b.shared per session) and decode in exact emission order.
	var (
		aliceMsg Message
		carolMsg Message
	)

	wantLabels := [][]string{
		{"b1", "a1", "b2", "a2", "b3", "a3", "b4"},
		{"b1", "b2", "bob1", "b3", "b4"},
		{"b1", "b2", "b3", "b4"},
	}

	for i, client := range clients {
		var raw []byte

		err := client.writeQueued(func(msg *Message) error {
			if i == 0 {
				aliceMsg = *msg
			}

			if i == 2 {
				carolMsg = *msg
			}

			raw = msg.appendTo(nil)

			return nil
		})
		require.NoError(t, err)
		require.NoError(t, mirrors[i].Apply(raw))

		var got []string
		for _, ev := range mirrors[i].Events() {
			got = append(got, ev.Value().(interleaveEvent).Label)
		}

		assert.Equal(t, wantLabels[i], got, "identity %s", ids[i])
	}

	assert.NotEmpty(t, aliceMsg.extra, "alice's Message should use extra overflow parts")

	// Carol's single shared part covers [sharedHead:end]; alice's shared slices (rest[0], rest[2],
	// extra[1], extra[3]) are sub-slices inside that same single copied span.
	carolFull := carolMsg.Data
	require.NotEmpty(t, carolFull)
	require.NotEmpty(t, aliceMsg.rest[0])

	// Check that alice's first shared slice bytes match a subslice of carol's single shared copy
	// and point inside carolFull's backing array (not a separate copy).
	found := false

	for off := 0; off+len(aliceMsg.rest[0]) <= len(carolFull); off++ {
		if &carolFull[off] == &aliceMsg.rest[0][0] {
			found = true
			break
		}
	}

	assert.True(t, found, "alice's shared event span must alias carol's single shared copy in the arena")
}

// BenchmarkPublish times queuing a grid update for 256 sessions. Only the
// sessions receiving replies need private headers. No socket I/O is timed.
func BenchmarkPublish(b *testing.B) {
	const players = 256

	for _, replies := range []int{0, players / 2, players} {
		b.Run(fmt.Sprintf("replies=%d", replies), func(b *testing.B) {
			srv, sim, clients := publishGrid(b, players)
			res, err := sim.Tick()
			require.NoError(b, err)

			for _, client := range clients[:replies] {
				res.Replies = append(res.Replies, world.Reply{Sender: client.identity, Seq: 1, Code: world.CodeOK})
			}

			res.Replies = srv.Committed(res.Tick, res.Replies)
			frames, err := srv.opts.Builder.Build(res)
			require.NoError(b, err)
			b.ReportAllocs()

			for b.Loop() {
				srv.Publish(res.Tick, frames)

				for _, client := range clients {
					<-client.ready
					client.queue = client.queue[:0]
					client.queuedBytes = 0
				}
			}
		})
	}
}
