package session

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/sync/testdata/loadtest"
	"github.com/argus-labs/world-engine/world/wire"
)

// A real builder with writers that do not run until the test drains them.
func publishGrid(tb testing.TB, players int) (*Server, *world.World, []*session) {
	tb.Helper()

	sim, err := world.New(loadtest.Module(1))
	require.NoError(tb, err)
	catalog, err := wire.BindText(sim.Schema(), loadtest.WireLock(), loadtest.WireCodecs()...)
	require.NoError(tb, err)

	for i := range 2048 {
		_, err = sim.Spawn(world.HostIdentity, loadtest.Point{X: float64(i)})
		require.NoError(tb, err)
	}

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
		res, err := sim.Tick(world.Input{Sender: client.identity, Body: loadtest.Step{Amount: i + 1}})
		require.NoError(t, err)
		require.NoError(t, builder.Reply(client.syncID, 12, worldv2.ReplyCode_REPLY_CODE_REJECTED, "late"))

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
