package shardv2_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"

	"github.com/argus-labs/world-engine/cli/internal/shardv2"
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

	client := shardv2.New(server.URL, shardv2.Management{}) // The test drives the session service only.
	desc := &shardv2.Description{IntrospectResponse: &worldv2.IntrospectResponse{}}

	_, err := client.Send(t.Context(), desc, "tester", 1, nil, shardv2.AsPlayer("tester"))
	require.ErrorIs(t, err, shardv2.ErrNoReply)
	require.ErrorIs(t, err, shardv2.ErrEnded)
	assert.ErrorContains(t, err, "(replaced): session superseded by a newer session for this identity")
}
