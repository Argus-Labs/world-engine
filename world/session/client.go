package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	worldsync "github.com/argus-labs/world-engine/world/sync"
)

// Client opens sessions on a shard from a Go program: a test, a tool, a bot. It hands the server's
// messages over as the bytes they arrived as, which is what a worldsync.Mirror applies.
//
// A program that wants the generated message types instead uses
// worldv2connect.NewSessionServiceClient: both speak the same protocol.
type Client struct {
	calls *connect.Client[Message, Message]
}

// NewClient returns a client of the shard at baseURL. A session is a bidirectional stream, which
// needs HTTP/2: for a shard without TLS, pass the client NewH2CClient returns.
func NewClient(httpClient connect.HTTPClient, baseURL string, opts ...connect.ClientOption) *Client {
	opts = append([]connect.ClientOption{clientCodec()}, opts...)

	return &Client{
		calls: connect.NewClient[Message, Message](
			httpClient, baseURL+worldv2connect.SessionServiceOpenProcedure, opts...,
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

// DevPlayer returns the headers for a local player on a DEV server.
func DevPlayer(id string) http.Header {
	return http.Header{DevPlayerIDHeader: {id}}
}

// Bearer returns the headers for a signed-in player. Pass the game token
// without the Bearer prefix. Obtain a current token before opening a new session.
func Bearer(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

// Open opens a session and sends hello. Pass [DevPlayer] or [Bearer] for
// the built-in providers, or headers for a custom authenticator.
// The session ends when ctx does.
//
// The hello says which sequence space the caller's command numbers are counted in, and the
// caller is the one who knows. [worldsync.Mirror.Hello] writes the hello of a client that follows
// FRAME.md: the stream epoch and the reconnect token of the last hello the mirror applied, or the
// token field with no bytes in it for a mirror that has seen none, which makes the shard start a
// sequence space for it. A hello built by hand without the token field (a nil ReconnectToken) is
// taken the same way.
//
// The caller learns from the mirror whether the shard went on in its space
// ([worldsync.Mirror.SequenceSpaceKept]), whether the shard is the process the caller was told the
// token by or one that started again since: if it did, the caller sends its unanswered commands
// again under their numbers, and if not it gives them up and counts from 1.
//
// A session that ends with the Connect code "aborted" was replaced by a newer session of the same
// identity. The caller must not open another by itself for that reason: two programs that both
// did would replace each other for ever.
//
// A shard that ends the session says why in a goodbye first, and the session answers it: it stops
// sending and closes its half of the stream, so that the reason reaches the caller whatever
// becomes of the stream: see [ClientSession.Receive] and [GoodbyeError].
func (c *Client) Open(ctx context.Context, hello *worldv2.ClientHello, header http.Header) (*ClientSession, error) {
	stream := c.calls.CallBidiStream(ctx)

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

	if err := sess.send(&worldv2.ClientMessage{Kind: &worldv2.ClientMessage_Hello{Hello: hello}}); err != nil {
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
	// goodbye is the goodbye the shard said, once it has: nothing is sent after it.
	goodbye atomic.Pointer[worldv2.Goodbye]
	// sending is held while a message is written, and while the session's half of the stream is
	// closed after a goodbye: the half is closed between two messages, never inside one.
	sending sync.Mutex
	// closeReqOnce ensures CloseRequest runs at most once across answer, end and Close.
	closeReqOnce sync.Once
	closeReqErr  error
}

func (s *ClientSession) closeRequest() error {
	s.closeReqOnce.Do(func() {
		s.closeReqErr = s.stream.CloseRequest()
	})

	return s.closeReqErr
}

// end closes both halves of the stream. Connect allows it beside a Send or a Receive.
func (s *ClientSession) end() {
	_ = s.closeRequest()
	_ = s.stream.CloseResponse()
}

// Send sends one command. Its reply arrives in the frame of the tick that ran it. The numbering
// is the caller's to keep by the rules of FRAME.md: seq counts up from 1 inside one sequence
// space and ends at [MaxSeq], is never 128 or more above the caller's oldest command without a
// reply, and a command that is sent again after a reconnect into the same space goes under the
// number it had.
func (s *ClientSession) Send(seq uint64, typeID uint32, payload []byte) error {
	return s.send(&worldv2.ClientMessage{Kind: &worldv2.ClientMessage_Command{
		Command: &worldv2.Command{Seq: seq, TypeId: typeID, Payload: payload},
	}})
}

func (s *ClientSession) send(msg *worldv2.ClientMessage) error {
	s.sending.Lock()
	defer s.sending.Unlock()

	// The shard takes nothing more on this stream, and what is sent after its goodbye could meet
	// a stream it has closed.
	if goodbye := s.goodbye.Load(); goodbye != nil {
		return fmt.Errorf("transport: send on a session stream: %w",
			&GoodbyeError{Reason: goodbye.GetReason(), Message: goodbye.GetMessage()})
	}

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
//
// A shard that ends the session says so in a goodbye, the last message Receive returns. The
// session answers it before Receive returns it: from then on Send sends nothing and fails, and
// the session's half of the stream is closed, which lets the shard end its own. The error the
// next call returns is a [GoodbyeError] around whatever the stream ended with: the goodbye is why
// the session ended, even when the stream broke before its status arrived.
func (s *ClientSession) Receive() ([]byte, error) {
	msg, err := s.stream.Receive()
	if err != nil {
		if goodbye := s.goodbye.Load(); goodbye != nil {
			return nil, &GoodbyeError{Reason: goodbye.GetReason(), Message: goodbye.GetMessage(), Err: err}
		}

		return nil, err
	}

	if s.goodbye.Load() == nil {
		if goodbye, ok := worldsync.GoodbyeIn(msg.Data); ok {
			s.answer(goodbye)
		}
	}

	return msg.Data, nil
}

// answer does what a client does when it has read a goodbye: nothing more is sent, and the
// session's half of the stream is closed. A message that is being written is let through first,
// on a goroutine of its own so that Receive does not wait for it: cutting it in two would leave
// the shard with a stream that broke where one that ended was meant.
func (s *ClientSession) answer(goodbye *worldv2.Goodbye) {
	s.goodbye.Store(goodbye)

	if s.sending.TryLock() {
		defer s.sending.Unlock()

		_ = s.closeRequest()

		return
	}

	go func() {
		s.sending.Lock()
		defer s.sending.Unlock()

		_ = s.closeRequest()
	}()
}

// Close ends the session from the client's side.
func (s *ClientSession) Close() error {
	s.stop()

	reqErr := s.closeRequest()
	respErr := s.stream.CloseResponse()

	if err := errors.Join(reqErr, respErr); err != nil {
		return fmt.Errorf("transport: close a session stream: %w", err)
	}

	return nil
}
