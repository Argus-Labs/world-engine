package session_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/session"
	worldsync "github.com/argus-labs/world-engine/world/sync"
)

type playerState struct{ Name string }

type handState struct{ Gold int32 }

type joinCmd struct{ Name string }

type chatEv struct{ Text string }

type sessGame struct {
	Roster  *session.Roster
	Cursors world.SyncPlayer[session.InputCursor]
	Players world.SyncMap[world.ID, playerState]
	Hands   world.SyncPlayer[handState]
	Join    session.PlayerCommand[joinCmd]
	Chat    world.Event[chatEv]
}

func newSessGame(reg *world.Registry) *sessGame {
	roster := session.NewRoster(reg, session.WithGrace(200*time.Millisecond))

	return &sessGame{
		Roster:  roster,
		Cursors: session.NewInputCursors(reg),
		Players: world.NewSyncMap[world.ID, playerState](reg, "game.Player"),
		Hands:   world.NewSyncPlayer[handState](reg, "game.Hand"),
		Join:    session.NewPlayerCommand[joinCmd](reg, roster, "game.Join"),
		Chat:    world.NewEvent[chatEv](reg, "game.Chat"),
	}
}

func (g *sessGame) Update(ctx *world.Context) {
	g.Roster.Process(ctx)

	for id, cmd := range g.Join.All(ctx) {
		g.Players.Set(id, playerState{Name: cmd.Body.Name})
		g.Hands.Set(cmd.Sender, handState{Gold: 50})
		g.Chat.Broadcast(ctx, chatEv{Text: "hello:" + cmd.Body.Name})
		g.Chat.To(ctx, cmd.Sender, chatEv{Text: "secret:" + cmd.Body.Name})
	}
}

func startTestServer(t *testing.T, opts session.Options) (*world.World, *session.Server, *httptest.Server, func()) {
	t.Helper()

	w, err := world.New(world.MakeFactory(newSessGame))
	require.NoError(t, err)

	builder := worldsync.NewBuilder(w)
	srv := session.NewServer(w, builder, opts)
	httpSrv := httptest.NewServer(srv)

	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				inputs := srv.Poll()
				inputs = srv.Inputs(inputs)

				res, tickErr := w.Tick(inputs...)
				if tickErr == nil {
					srv.Publish(builder.BuildTick(res))
				}
			}
		}
	}()

	cleanup := func() {
		close(stop)
		<-done

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		_ = srv.Shutdown(ctx)

		httpSrv.Close()
		_ = w.Close()
	}

	return w, srv, httpSrv, cleanup
}

func TestWebSocketHandshakeBidirectionalAndCloseCodes(t *testing.T) {
	t.Parallel()

	auth := session.AuthFunc(func(_ context.Context, tok, dev string) (world.Identity, error) {
		switch tok {
		case "expired":
			return "", session.ErrUnauthorized
		case "banned":
			return "", session.ErrAuthRejected
		case "valid":
			return world.Identity(dev), nil
		default:
			return "", session.ErrUnauthorized
		}
	})

	w, _, httpSrv, cleanup := startTestServer(t, session.Options{Auth: auth})
	defer cleanup()

	wsURL := "ws" + httpSrv.URL[4:]
	schema := w.Schema()
	schema.SchemaRevision = 5
	schema.AcceptedHashes = []string{"ancestor-hash-4"}

	// 1. Unauthorized -> 4003 EndUnauthorized.
	_, err := session.Dial(t.Context(), wsURL, session.ClientOptions{
		SchemaHash: schema.SchemaHash, SchemaRevision: 5, AuthToken: "expired", DevPlayer: "alice",
	})

	var ce *session.CloseError
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, session.EndUnauthorized, ce.End)
	assert.Equal(t, session.CloseUnauthorized, ce.Code)

	// 2. Rejected -> 4008 EndFailed.
	_, err = session.Dial(t.Context(), wsURL, session.ClientOptions{
		SchemaHash: schema.SchemaHash, SchemaRevision: 5, AuthToken: "banned", DevPlayer: "alice",
	})
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, session.EndFailed, ce.End)
	assert.Equal(t, session.CloseRejected, ce.Code)

	// 3. Old incompatible client -> 4004 EndUpdateRequired (terminal!).
	_, err = session.Dial(t.Context(), wsURL, session.ClientOptions{
		SchemaHash: "ancient-hash", SchemaRevision: 1, AuthToken: "valid", DevPlayer: "alice",
	})
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, session.EndUpdateRequired, ce.End)
	assert.Equal(t, session.CloseUpdateRequired, ce.Code)
	assert.False(t, ce.End.MayReconnect())

	// 4. Newer incompatible client against older server -> 4007 EndUnavailable (retryable!).
	_, err = session.Dial(t.Context(), wsURL, session.ClientOptions{
		SchemaHash: "future-hash", SchemaRevision: 9, AuthToken: "valid", DevPlayer: "alice",
	})
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, session.EndUnavailable, ce.End)
	assert.Equal(t, session.CloseServerOlder, ce.Code)
	assert.True(t, ce.End.MayReconnect())

	// 5. Bidirectional compatibility: newer client carrying server's hash in AcceptedHashes succeeds!
	cNewer, err := session.Dial(t.Context(), wsURL, session.ClientOptions{
		SchemaHash:     "future-compat-hash",
		SchemaRevision: 6,
		AcceptedHashes: []string{schema.SchemaHash},
		AuthToken:      "valid",
		DevPlayer:      "alice",
	})
	require.NoError(t, err)

	defer func() { _ = cNewer.Close() }()

	// 6. Older client using an ancestor hash in server's AcceptedHashes succeeds (and supersedes cNewer!).
	cOlder, err := session.Dial(t.Context(), wsURL, session.ClientOptions{
		SchemaHash:     "ancestor-hash-4",
		SchemaRevision: 4,
		AuthToken:      "valid",
		DevPlayer:      "alice",
	})
	require.NoError(t, err)

	defer func() { _ = cOlder.Close() }()

	// cNewer must receive Superseded (4001).
	for {
		_, nextErr := cNewer.NextTick(time.Now().Add(2 * time.Second))
		if nextErr != nil {
			require.ErrorAs(t, nextErr, &ce)
			assert.Equal(t, session.EndSuperseded, ce.End)
			assert.False(t, ce.End.MayReconnect())

			break
		}
	}

	// Send Join command on cOlder and verify reply + interleaved Broadcast/To events + SyncMap + SyncPlayer!
	seq, err := session.Send(cOlder, "game.Join", joinCmd{Name: "Alice"})
	require.NoError(t, err)

	coder, err := msgpack.CompileTyped[chatEv]()
	require.NoError(t, err)

	deadline := time.Now().Add(2 * time.Second)
	for {
		dt, nextErr := cOlder.NextTick(deadline)
		require.NoError(t, nextErr)

		if len(dt.Replies) == 0 {
			continue
		}

		require.Len(t, dt.Replies, 1)
		assert.Equal(t, seq, dt.Replies[0].Seq)
		assert.Equal(t, world.ReplyOK, dt.Replies[0].Code)
		require.Len(t, dt.Events, 2)

		var e0, e1 chatEv
		require.NoError(t, coder.Decode(dt.Events[0].Payload, unsafe.Pointer(&e0)))
		require.NoError(t, coder.Decode(dt.Events[1].Payload, unsafe.Pointer(&e1)))
		assert.Equal(t, "hello:Alice", e0.Text)
		assert.Equal(t, "secret:Alice", e1.Text)
		assert.Contains(t, cOlder.Mirror().PlayerVars, msgpack.TypeID("game.Hand"))
		assert.Len(t, cOlder.Mirror().Maps[msgpack.TypeID("game.Player")], 1)

		break
	}
}

func TestShutdownSendsStopping4006(t *testing.T) {
	t.Parallel()

	w, srv, httpSrv, cleanup := startTestServer(t, session.Options{})
	defer cleanup()

	c, err := session.Dial(t.Context(), "ws"+httpSrv.URL[4:], session.ClientOptions{
		SchemaHash: w.Schema().SchemaHash, SchemaRevision: 1, DevPlayer: "bob",
	})
	require.NoError(t, err)

	defer func() { _ = c.Close() }()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	require.NoError(t, srv.Shutdown(ctx))

	deadline := time.Now().Add(2 * time.Second)
	for {
		_, nextErr := c.NextTick(deadline)
		if nextErr != nil {
			var ce *session.CloseError
			require.ErrorAs(t, nextErr, &ce)
			assert.Equal(t, session.EndUnavailable, ce.End)
			assert.Equal(t, session.CloseStopping, ce.Code)

			break
		}
	}
}
