package shardclient_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"

	"github.com/argus-labs/world-engine/cli/internal/shardclient"
)

// goodbyeShard plays a shard that takes the command and then ends the session, saying why, and
// then ends the stream with a status that says the opposite.
type goodbyeShard struct {
	worldv2connect.UnimplementedSessionServiceHandler

	sent chan struct{}
}

func (s *goodbyeShard) Subscribe(
	ctx context.Context, _ *connect.Request[worldv2.SubscribeRequest],
	stream *connect.ServerStream[worldv2.ServerMessage],
) error {
	if err := stream.Send(
		&worldv2.ServerMessage{Kind: &worldv2.ServerMessage_Hello{Hello: &worldv2.ServerHello{
			Status: worldv2.HelloStatus_HELLO_STATUS_OK,
		}}},
	); err != nil {
		return err
	}

	select {
	case <-s.sent:
	case <-ctx.Done():
		return ctx.Err()
	}

	if err := stream.Send(
		&worldv2.ServerMessage{Kind: &worldv2.ServerMessage_Goodbye{Goodbye: &worldv2.Goodbye{
			Reason:  worldv2.GoodbyeReason_GOODBYE_REASON_REPLACED,
			Message: "session superseded by a newer session for this identity",
		}}},
	); err != nil {
		return err
	}

	return connect.NewError(connect.CodeUnavailable, errors.New("a status that says the opposite"))
}

func (s *goodbyeShard) Send(
	context.Context, *connect.Request[worldv2.SendRequest],
) (*connect.Response[worldv2.SendResponse], error) {
	close(s.sent)

	return connect.NewResponse(&worldv2.SendResponse{}), nil
}

// TestSendToASessionTheShardEnds: a goodbye before the reply is why no reply came, whatever status
// the stream ends with.
func TestSendToASessionTheShardEnds(t *testing.T) {
	t.Parallel()

	shard := &goodbyeShard{sent: make(chan struct{})}
	mux := http.NewServeMux()
	mux.Handle(worldv2connect.NewSessionServiceHandler(shard))

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	client := shardclient.New(server.URL, shardclient.Management{}) // The test drives the session service only.
	desc := &shardclient.Description{IntrospectResponse: &worldv2.IntrospectResponse{}}

	_, err := client.Send(t.Context(), desc, "tester", 1, nil, shardclient.AsPlayer("tester"))
	require.ErrorIs(t, err, shardclient.ErrNoReply)
	require.ErrorIs(t, err, shardclient.ErrEnded)
	assert.ErrorContains(t, err, "(replaced): session superseded by a newer session for this identity")
}

// hangingShard accepts the session and Send, signals inAwait when Client.await
// polls GetState (proving Send has returned and the client is awaiting a reply),
// and holds the stream open until ctx ends.
type hangingShard struct {
	worldv2connect.UnimplementedSessionServiceHandler
	worldv2connect.UnimplementedDebugServiceHandler

	awaitOnce sync.Once
	inAwait   chan struct{}
}

func (s *hangingShard) Subscribe(
	ctx context.Context, _ *connect.Request[worldv2.SubscribeRequest],
	stream *connect.ServerStream[worldv2.ServerMessage],
) error {
	if err := stream.Send(
		&worldv2.ServerMessage{Kind: &worldv2.ServerMessage_Hello{Hello: &worldv2.ServerHello{
			Status: worldv2.HelloStatus_HELLO_STATUS_OK,
		}}},
	); err != nil {
		return err
	}

	<-ctx.Done()

	return ctx.Err()
}

func (s *hangingShard) Send(
	context.Context, *connect.Request[worldv2.SendRequest],
) (*connect.Response[worldv2.SendResponse], error) {
	return connect.NewResponse(&worldv2.SendResponse{}), nil
}

func (s *hangingShard) GetState(
	context.Context, *connect.Request[worldv2.GetStateRequest],
) (*connect.Response[worldv2.GetStateResponse], error) {
	if s.inAwait != nil {
		s.awaitOnce.Do(func() { close(s.inAwait) })
	}

	return connect.NewResponse(&worldv2.GetStateResponse{IsPaused: false}), nil
}

// TestSendCanceledWhileAwaitingReply verifies caller cancellation while awaiting
// a reply (after Send has returned) yields [context.Canceled] instead of ErrNoReply.
func TestSendCanceledWhileAwaitingReply(t *testing.T) {
	t.Parallel()

	shard := &hangingShard{inAwait: make(chan struct{})}
	mux := http.NewServeMux()
	mux.Handle(worldv2connect.NewSessionServiceHandler(shard))
	mux.Handle(worldv2connect.NewDebugServiceHandler(shard))

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	client := shardclient.New(server.URL, shardclient.Management{URL: server.URL})
	desc := &shardclient.Description{IntrospectResponse: &worldv2.IntrospectResponse{}}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() {
		<-shard.inAwait
		cancel()
	}()

	_, err := client.Send(ctx, desc, "tester", 1, nil, shardclient.AsPlayer("tester"))
	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, shardclient.ErrNoReply)
}

// triggeredDeadlineContext is a [context.Context] that expires with [context.DeadlineExceeded]
// once expire is called, letting tests fire a reply timeout deterministically after a barrier.
type triggeredDeadlineContext struct {
	done chan struct{}
	once sync.Once
}

func newTriggeredDeadlineContext() *triggeredDeadlineContext {
	return &triggeredDeadlineContext{done: make(chan struct{})}
}

func (c *triggeredDeadlineContext) expire() { c.once.Do(func() { close(c.done) }) }

func (*triggeredDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }

func (c *triggeredDeadlineContext) Done() <-chan struct{} { return c.done }

func (c *triggeredDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (*triggeredDeadlineContext) Value(any) any { return nil }

// TestSendDeadlineExceededHasClearMessage verifies a reply timeout wraps
// [context.DeadlineExceeded] with a clear message instead of a bare context error.
func TestSendDeadlineExceededHasClearMessage(t *testing.T) {
	t.Parallel()

	shard := &hangingShard{inAwait: make(chan struct{})}
	mux := http.NewServeMux()
	mux.Handle(worldv2connect.NewSessionServiceHandler(shard))
	mux.Handle(worldv2connect.NewDebugServiceHandler(shard))

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	client := shardclient.New(server.URL, shardclient.Management{URL: server.URL})
	desc := &shardclient.Description{IntrospectResponse: &worldv2.IntrospectResponse{}}

	ctx := newTriggeredDeadlineContext()
	testDone := t.Context().Done()

	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-shard.inAwait:
			ctx.expire()
		case <-testDone:
			ctx.expire()
		}
	})
	t.Cleanup(func() {
		ctx.expire()
		wg.Wait()
	})

	_, err := client.Send(ctx, desc, "tester", 1, nil, shardclient.AsPlayer("tester"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, shardclient.ErrNoReply)
	assert.Contains(t, err.Error(), "timed out waiting for shard reply")
}
