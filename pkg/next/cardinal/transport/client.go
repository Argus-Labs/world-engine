package transport

import (
	"context"
	"fmt"
	"net/http"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// Client opens sessions on a shard from a Go program: a test, a tool, a bot. It hands the server's
// messages over as the bytes they arrived as, which is what a replica.Mirror applies.
//
// A program that wants the generated message types instead uses
// cardinalv2connect.NewSessionServiceClient: both speak the same protocol.
type Client struct {
	open *connect.Client[Message, Message]
}

// NewClient returns a client of the shard at baseURL. A session is a bidirectional stream, which
// needs HTTP/2: for a shard without TLS, pass the client NewH2CClient returns.
func NewClient(httpClient connect.HTTPClient, baseURL string, opts ...connect.ClientOption) *Client {
	opts = append([]connect.ClientOption{clientCodec()}, opts...)

	return &Client{
		open: connect.NewClient[Message, Message](
			httpClient, baseURL+cardinalv2connect.SessionServiceOpenProcedure, opts...,
		),
	}
}

// NewH2CClient returns an HTTP client that speaks unencrypted HTTP/2, and the function that
// closes its idle connections.
func NewH2CClient() (*http.Client, func()) {
	transport := &http.Transport{Protocols: new(http.Protocols)}
	transport.Protocols.SetUnencryptedHTTP2(true)

	return &http.Client{Transport: transport}, transport.CloseIdleConnections
}

// Open opens a session and sends hello. header carries the caller's credentials: the
// X-Player-Id header for a shard in DEV auth mode, or an Authorization bearer token. The session
// ends when ctx does.
//
// The hello says which sequence space the caller's command numbers are counted in, and the
// caller is the one who knows. [replica.Mirror.Hello] writes the hello of a client that follows
// FRAME.md: the stream epoch and the reconnect token of the last hello the mirror applied, or the
// token field with no bytes in it for a mirror that has seen none, which makes the shard start a
// sequence space for it. A hello built by hand without the token field (a nil ReconnectToken) is
// that of a client from before the token: the shard serves it in the space its identity already
// has, so the caller must go on counting where that identity's last session stopped.
//
// A caller that holds on to its count and to its unanswered commands when the shard starts again
// says so in the hello ([replica.Mirror.KeepSequenceSpace] makes the mirror's hellos say it), and
// then learns from the mirror whether the shard went on in its space
// ([replica.Mirror.SequenceSpaceKept]): if it did, the caller sends its unanswered commands again
// under their numbers, and if not it gives them up and counts from 1.
//
// A session that ends with the Connect code "aborted" was replaced by a newer session of the same
// identity. The caller must not open another by itself for that reason: two programs that both
// did would replace each other for ever.
func (c *Client) Open(ctx context.Context, hello *cardinalv2.ClientHello, header http.Header) (*ClientSession, error) {
	stream := c.open.CallBidiStream(ctx)

	for name, values := range header {
		for _, value := range values {
			stream.RequestHeader().Add(name, value)
		}
	}

	sess := &ClientSession{stream: stream}

	// Ending ctx must end the session. The HTTP/2 client does not see a context end while it
	// waits for more of an open request body, which a session's is for as long as it lives, so
	// the stream is closed here.
	sess.stop = context.AfterFunc(ctx, sess.end)

	if err := sess.send(&cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Hello{Hello: hello}}); err != nil {
		// A send that fails says only that the stream is over: the reason is what Receive returns.
		if _, cause := stream.Receive(); cause != nil {
			err = cause
		}

		sess.stop()
		sess.end()

		return nil, err
	}

	return sess, nil
}

// ClientSession is one open session. Send and Receive may be called from different goroutines,
// each from one at a time.
type ClientSession struct {
	stream *connect.BidiStreamForClient[Message, Message]
	out    Message
	stop   func() bool
}

// end closes both halves of the stream. Connect allows it beside a Send or a Receive.
func (s *ClientSession) end() {
	_ = s.stream.CloseRequest()
	_ = s.stream.CloseResponse()
}

// Send sends one command. Its reply arrives in the frame of the tick that ran it. The numbering
// is the caller's to keep by the rules of FRAME.md: seq counts up from 1 inside one sequence
// space and ends at [MaxSeq] when the hello sent the token field, is never 128 or more above the
// caller's oldest command without a reply, and a command that is sent again after a reconnect
// into the same space goes under the number it had.
func (s *ClientSession) Send(seq uint64, typeID uint32, payload []byte) error {
	return s.send(&cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Command{
		Command: &cardinalv2.Command{Seq: seq, TypeId: typeID, Payload: payload},
	}})
}

func (s *ClientSession) send(msg *cardinalv2.ClientMessage) error {
	data, err := proto.MarshalOptions{}.MarshalAppend(s.out.Data[:0], msg)
	if err != nil {
		return fmt.Errorf("transport: encode a client message: %w", err)
	}

	s.out.Data = data

	if err := s.stream.Send(&s.out); err != nil {
		return fmt.Errorf("transport: send on a session stream: %w", err)
	}

	return nil
}

// Receive returns the next ServerMessage, encoded. The bytes are the caller's. It returns the
// error the stream ended with: [io.EOF] after a hello that refused the session, and otherwise a
// Connect error whose code says why (connect.CodeOf): "aborted" for a session a newer one
// replaced, "unavailable" for one that lagged or whose shard is stopping, "unauthenticated" for a
// caller the shard cannot name. [EndOf] says what the error means for a client that wants its
// session back.
func (s *ClientSession) Receive() ([]byte, error) {
	msg, err := s.stream.Receive()
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller reads the Connect code and io.EOF off it
	}

	return msg.Data, nil
}

// Close ends the session from the client's side.
func (s *ClientSession) Close() error {
	s.stop()

	if err := s.stream.CloseRequest(); err != nil {
		return fmt.Errorf("transport: close a session stream: %w", err)
	}

	if err := s.stream.CloseResponse(); err != nil {
		return fmt.Errorf("transport: close a session stream: %w", err)
	}

	return nil
}
