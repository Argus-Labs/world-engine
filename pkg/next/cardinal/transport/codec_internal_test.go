package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"connectrpc.com/validate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// h2cClient returns an HTTP client that speaks unencrypted HTTP/2, which a bidirectional stream
// needs.
func h2cClient(t *testing.T) *http.Client {
	t.Helper()

	transport := &http.Transport{Protocols: new(http.Protocols)}
	transport.Protocols.SetUnencryptedHTTP2(true)
	t.Cleanup(transport.CloseIdleConnections)

	return &http.Client{Transport: transport}
}

// TestFrameCodecInteroperates: a handler that sends encoded bytes through the session codec is
// read by a client built from the generated code exactly as if it had sent the generated
// messages, over every protocol a Connect handler serves, compressed or not, with the
// interceptors the transport installs in place.
func TestFrameCodecInteroperates(t *testing.T) {
	t.Parallel()

	// A frame large enough to be compressed and one that is not.
	big := &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Tick{Tick: &cardinalv2.TickFrame{
		Tick: 7,
		Events: []*cardinalv2.EventBatch{{
			TypeId: 3, Payloads: [][]byte{[]byte(strings.Repeat("compressible ", 400))},
		}},
	}}}
	hello := &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Hello{Hello: &cardinalv2.ServerHello{
		ProtocolEpoch: 4, StreamEpoch: 99, Status: cardinalv2.HelloStatus_HELLO_STATUS_OK, TickRate: 20,
	}}}

	otelInterceptor, err := otelconnect.NewInterceptor()
	require.NoError(t, err)

	handler := connect.NewBidiStreamHandler(
		cardinalv2connect.SessionServiceOpenProcedure,
		func(_ context.Context, stream *connect.BidiStream[cardinalv2.ClientMessage, Message]) error {
			first, err := stream.Receive()
			if err != nil {
				return err
			}

			if first.GetHello().GetProtocolEpoch() != 4 {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("no hello"))
			}

			for _, msg := range []*cardinalv2.ServerMessage{hello, big} {
				data, err := proto.Marshal(msg)
				if err != nil {
					return err
				}

				if err := stream.Send(&Message{Data: data}); err != nil {
					return err
				}
			}

			// Echo every command as a reply frame until the client stops sending.
			for {
				msg, err := stream.Receive()
				if errors.Is(err, io.EOF) {
					return nil
				}

				if err != nil {
					return err
				}

				reply := &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Tick{Tick: &cardinalv2.TickFrame{
					Tick: msg.GetCommand().GetSeq(),
					Replies: []*cardinalv2.Reply{
						{Seq: msg.GetCommand().GetSeq(), Code: cardinalv2.ReplyCode_REPLY_CODE_OK},
					},
				}}}

				data, err := proto.Marshal(reply)
				if err != nil {
					return err
				}

				if err := stream.Send(&Message{Data: data}); err != nil {
					return err
				}
			}
		},
		handlerCodecs(),
		connect.WithInterceptors(otelInterceptor, validate.NewInterceptor()),
		connect.WithCompressMinBytes(1024),
	)

	mux := http.NewServeMux()
	mux.Handle(cardinalv2connect.SessionServiceOpenProcedure, handler)

	server := httptest.NewUnstartedServer(mux)
	server.Config.Protocols = h2cProtocols()
	server.Start()
	t.Cleanup(server.Close)

	for name, opts := range map[string][]connect.ClientOption{
		"connect":          nil,
		"connect gzip":     {connect.WithSendGzip()},
		"connect json":     {connect.WithProtoJSON()},
		"grpc":             {connect.WithGRPC()},
		"grpc gzip":        {connect.WithGRPC(), connect.WithSendGzip()},
		"grpc-web":         {connect.WithGRPCWeb()},
		"no compression":   {connect.WithAcceptCompression("gzip", nil, nil)},
		"session codec":    {clientCodec()},
		"session and grpc": {clientCodec(), connect.WithGRPC()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := cardinalv2connect.NewSessionServiceClient(h2cClient(t), server.URL, opts...)
			stream := client.Open(t.Context())

			require.NoError(t, stream.Send(&cardinalv2.ClientMessage{
				Kind: &cardinalv2.ClientMessage_Hello{Hello: &cardinalv2.ClientHello{ProtocolEpoch: 4}},
			}))

			got, err := stream.Receive()
			require.NoError(t, err)
			assert.True(t, proto.Equal(hello, got), "hello: %v", got)

			got, err = stream.Receive()
			require.NoError(t, err)
			assert.True(t, proto.Equal(big, got), "large frame")

			for seq := uint64(1); seq <= 3; seq++ {
				require.NoError(t, stream.Send(&cardinalv2.ClientMessage{
					Kind: &cardinalv2.ClientMessage_Command{Command: &cardinalv2.Command{Seq: seq, TypeId: 1}},
				}))

				got, err = stream.Receive()
				require.NoError(t, err)
				assert.Equal(t, seq, got.GetTick().GetReplies()[0].GetSeq())
			}

			require.NoError(t, stream.CloseRequest())

			_, err = stream.Receive()
			require.ErrorIs(t, err, io.EOF)
			require.NoError(t, stream.CloseResponse())
		})
	}
}

// TestFrameCodecRawClient: a Go client that uses Message for both directions gets the server's
// bytes untouched, which is what a replica.Mirror takes.
func TestFrameCodecRawClient(t *testing.T) {
	t.Parallel()

	want, err := proto.Marshal(&cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Tick{
		Tick: &cardinalv2.TickFrame{Tick: 12},
	}})
	require.NoError(t, err)

	handler := connect.NewBidiStreamHandler(
		cardinalv2connect.SessionServiceOpenProcedure,
		func(_ context.Context, stream *connect.BidiStream[cardinalv2.ClientMessage, Message]) error {
			msg, err := stream.Receive()
			if err != nil {
				return err
			}

			if msg.GetHello().GetStreamEpoch() != 5 {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("the hello did not arrive whole"))
			}

			return stream.Send(&Message{Data: want})
		},
		handlerCodecs(),
	)

	mux := http.NewServeMux()
	mux.Handle(cardinalv2connect.SessionServiceOpenProcedure, handler)

	server := httptest.NewUnstartedServer(mux)
	server.Config.Protocols = h2cProtocols()
	server.Start()
	t.Cleanup(server.Close)

	client := connect.NewClient[Message, Message](
		h2cClient(t), server.URL+cardinalv2connect.SessionServiceOpenProcedure, clientCodec(),
	)
	stream := client.CallBidiStream(t.Context())

	helloBytes, err := proto.Marshal(&cardinalv2.ClientMessage{
		Kind: &cardinalv2.ClientMessage_Hello{Hello: &cardinalv2.ClientHello{StreamEpoch: 5}},
	})
	require.NoError(t, err)
	require.NoError(t, stream.Send(&Message{Data: helloBytes}))

	got, err := stream.Receive()
	require.NoError(t, err)
	assert.Equal(t, want, got.Data)
	require.NoError(t, stream.CloseRequest())
	require.NoError(t, stream.CloseResponse())
}
