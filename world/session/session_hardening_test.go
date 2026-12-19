package session_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/session"
	worldsync "github.com/argus-labs/world-engine/world/sync"
)

type floodCmd struct {
	N int32
}

type floodGame struct {
	cmd world.Command[floodCmd]
}

func (g *floodGame) Update(ctx *world.Context) {
	for range g.cmd.All(ctx) {
	}
}

// #5: Command budget must be per-session, and a legal 250-command batch must not kick the sender
// or any other connected session.
func TestPerSessionCommandBudgetIsolation(t *testing.T) {
	w, err := world.New(world.MakeFactory(func(reg *world.Registry) *floodGame {
		return &floodGame{cmd: world.NewCommand[floodCmd](reg, "flood.Cmd")}
	}))
	require.NoError(t, err)

	builder := worldsync.NewBuilder(w)
	srv := session.NewServer(w, builder, session.Options{
		Auth:               session.DevAuthenticator{},
		Schema:             w.Schema(),
		TickRateHz:         20,
		MaxBatchSize:       256,
		MaxPendingCommands: 256,
	})

	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_ = srv.Shutdown(ctx)
	}()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	tickLoopDone := make(chan struct{})
	stopTick := make(chan struct{})

	go func() {
		defer close(tickLoopDone)

		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()

		var in []world.InputItem

		for {
			select {
			case <-stopTick:
				return
			case <-ticker.C:
				in = append(in[:0], srv.Poll()...)
				in = srv.Inputs(in)

				res, err := w.Tick(in...)
				if err == nil {
					srv.Publish(builder.BuildTick(res))
				}
			}
		}
	}()

	defer func() {
		close(stopTick)
		<-tickLoopDone
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	clientA, err := session.Dial(
		ctx,
		wsURL,
		session.ClientOptions{SchemaHash: w.Schema().SchemaHash, DevPlayer: "alice"},
	)
	require.NoError(t, err)

	defer func() { _ = clientA.Close() }()

	clientB, err := session.Dial(ctx, wsURL, session.ClientOptions{SchemaHash: w.Schema().SchemaHash, DevPlayer: "bob"})
	require.NoError(t, err)

	defer func() { _ = clientB.Close() }()

	coder, err := msgpack.CompileTyped[floodCmd]()
	require.NoError(t, err)

	_ = coder

	// Send 250 legal commands from Alice (below 256 per-session limit) and 10 from Bob.
	var lastA, lastB uint64

	for i := range 250 {
		seq, sendErr := session.Send(clientA, "flood.Cmd", floodCmd{N: int32(i)})
		require.NoError(t, sendErr)

		lastA = seq
	}

	for i := range 10 {
		seq, sendErr := session.Send(clientB, "flood.Cmd", floodCmd{N: int32(i)})
		require.NoError(t, sendErr)

		lastB = seq
	}

	waitSeq := func(c *session.Client, target uint64) {
		deadline := time.Now().Add(5 * time.Second)
		for {
			dt, nErr := c.NextTick(deadline)
			require.NoError(t, nErr)

			for _, r := range dt.Replies {
				if r.Seq == target {
					require.Equal(t, world.ReplyOK, r.Code)
					return
				}
			}
		}
	}

	waitSeq(clientA, lastA)
	waitSeq(clientB, lastB)
}

type failHelloSendTransport struct {
	hello []byte
	read  bool
}

func (f *failHelloSendTransport) Recv(time.Time) ([]byte, error) {
	if !f.read {
		f.read = true
		return f.hello, nil
	}

	return nil, errors.New("eof")
}
func (f *failHelloSendTransport) Send([]byte, time.Duration) error { return errors.New("broken pipe") }
func (f *failHelloSendTransport) SendPrepared(*session.PreparedFrame, time.Duration) error {
	return errors.New("broken pipe")
}
func (f *failHelloSendTransport) Ping(time.Duration) error { return nil }
func (f *failHelloSendTransport) SetReadLimit(int64)       {}
func (f *failHelloSendTransport) Close(int, string) error  { return nil }

// Failed ServerHello write must not leave a ghost session in pendingJoin / active.
func TestFailedHelloWriteLeavesNoGhostSession(t *testing.T) {
	w, err := world.New(world.MakeFactory(func(reg *world.Registry) *floodGame {
		return &floodGame{cmd: world.NewCommand[floodCmd](reg, "flood.Cmd")}
	}))
	require.NoError(t, err)

	builder := worldsync.NewBuilder(w)
	srv := session.NewServer(w, builder, session.Options{
		Auth:   session.DevAuthenticator{},
		Schema: w.Schema(),
	})

	tr := &failHelloSendTransport{
		hello: worldsync.EncodeClientHello(w.Schema().SchemaHash, 1, nil, "", "ghost"),
	}
	srv.ServeTransport(t.Context(), tr)

	sigs := srv.Poll()
	require.Empty(t, sigs, "failed hello write must not emit Connected or add ghost session")
	require.Zero(t, srv.ConnectedCount())
}
