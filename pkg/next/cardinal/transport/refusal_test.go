package transport_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// The content types the session service's RPCs travel under.
const (
	grpcContent           = "application/grpc+proto"
	connectStreamContent  = "application/connect+proto"
	connectMessageContent = "application/proto"
)

// connectVersion is the header a request of the Connect protocol names its version in.
const connectVersion = "Connect-Protocol-Version"

// refusedCall is one RPC of the session service as one protocol puts it on an HTTP/2 stream.
type refusedCall struct {
	name        string
	path        string
	contentType string
	// whole is set for an RPC whose request is one message, after which the client ends its half
	// of the stream: Subscribe and Send. Open's request stays open for as long as the session.
	whole bool
	// body is the request's first message as the protocol frames it.
	body []byte
}

// enveloped puts the five bytes before a message that gRPC and the streams of the Connect
// protocol put there: a byte of flags and the message's length.
func enveloped(t *testing.T, msg proto.Message) []byte {
	t.Helper()

	data, err := proto.Marshal(msg)
	require.NoError(t, err)

	prefix := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(data)))

	return append(prefix, data...)
}

// freshHello is the hello of a client that has just started.
func freshHello(h *harness) *cardinalv2.ClientHello {
	hash := h.catalog.SchemaHash()

	return &cardinalv2.ClientHello{ProtocolEpoch: h.catalog.Epoch(), SchemaHash: hash[:], ReconnectToken: []byte{}}
}

// refusedCalls returns the three RPCs of the session service, each in gRPC and in the Connect
// protocol, with a first message the shard would take from a caller it could name.
func refusedCalls(t *testing.T, h *harness) map[string]refusedCall {
	t.Helper()

	hello := freshHello(h)
	open := enveloped(t, &cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Hello{Hello: hello}})
	subscribe := enveloped(t, &cardinalv2.SubscribeRequest{Hello: hello})

	sendMessage := &cardinalv2.SendRequest{Commands: []*cardinalv2.Command{{Seq: 1, TypeId: h.putID}}}
	send := enveloped(t, sendMessage)

	sendPlain, err := proto.Marshal(sendMessage)
	require.NoError(t, err)

	const (
		openPath      = cardinalv2connect.SessionServiceOpenProcedure
		subscribePath = cardinalv2connect.SessionServiceSubscribeProcedure
		sendPath      = cardinalv2connect.SessionServiceSendProcedure
	)

	calls := make(map[string]refusedCall)

	for _, call := range []refusedCall{
		{name: "open/grpc", path: openPath, contentType: grpcContent, body: open},
		{name: "open/connect", path: openPath, contentType: connectStreamContent, body: open},
		{name: "subscribe/grpc", path: subscribePath, contentType: grpcContent, whole: true, body: subscribe},
		{name: "subscribe/connect", path: subscribePath, contentType: connectStreamContent, whole: true, body: subscribe},
		{name: "send/grpc", path: sendPath, contentType: grpcContent, whole: true, body: send},
		{name: "send/connect", path: sendPath, contentType: connectMessageContent, whole: true, body: sendPlain},
	} {
		calls[call.name] = call
	}

	return calls
}

// requireRefusal requires of the frames a refused stream ended with that they are a refusal and
// nothing a client could take for a broken stream: an answer that ends the stream, and no reset
// but the one that is no failure, which a stream whose request had ended does not get either.
// open says that the client's half of the stream was still open when the shard answered.
func requireRefusal(t *testing.T, contentType string, open bool, answer []h2Frame) {
	t.Helper()

	if open {
		assert.Equal(t, []uint32{h2NoError}, resets(answer), "the end of a stream its client had not ended: %s",
			frameNames(answer))
	} else {
		assert.Empty(t, resets(answer), "a request that had ended was reset: %s", frameNames(answer))
	}

	ended := false
	for _, frame := range answer {
		ended = ended || frame.ends()
	}

	assert.True(t, ended, "the answer did not end the stream: %s", frameNames(answer))

	// The Connect protocol writes the status in the body, where it can be read without a header
	// decoder. gRPC's is in the headers: the tests with real clients read it.
	if contentType != grpcContent {
		assert.Contains(t, bodyOf(answer), `"code":"unauthenticated"`)
	}
}

// TestRefusalLeavesNothingToReset: what a refusal is on the wire, frame by frame, with a client
// that sends its request slowly: the headers first, and the first message only when the shard has
// had every chance to answer the headers alone.
//
// A shard that answers the headers ends a stream its client is still writing to. The client's
// message then arrives on a stream the shard has closed, HTTP/2 makes the shard answer that with
// RST_STREAM(STREAM_CLOSED), and a client that comes to the reset before it has read the answer
// reports a broken stream where it was refused: .NET's does, when the reset comes while its
// request is not yet done with. So the shard waits for the request before it refuses the caller,
// and then there is nothing left to reset. A request of one message has ended, and the stream ends
// with the answer and no reset at all. Open's request never ends by itself: the shard ends the
// stream as HTTP/2 says a server ends one it has answered in full (RFC 9113, section 8.1), with
// RST_STREAM(NO_ERROR), which no client takes for a failure, after it has read the hello, the
// only message a client sends before it is answered.
func TestRefusalLeavesNothingToReset(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	calls := refusedCalls(t, h)

	// When every call is done: none of them left anything behind.
	t.Cleanup(func() {
		stats := h.srv.Stats()
		assert.Zero(t, stats.Opened)
		assert.Equal(t, uint64(len(calls)), stats.Unnamed)
	})

	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			conn := dialH2(t, h.http.URL)
			conn.request(call.path, call.contentType, connectVersion, "1")

			early := conn.settled()

			conn.data(call.body, call.whole)
			require.True(t, conn.awaitEnd(), "the shard never answered: %s", frameNames(conn.sent()))

			answer := conn.settled()

			t.Logf("%s: before the request's message: %s; in all: %s", name, frameNames(early), frameNames(answer))

			assert.Empty(t, early, "the shard answered a request it had not read: %s", frameNames(early))
			requireRefusal(t, call.contentType, !call.whole, answer)
		})
	}
}

// TestANamedCallerIsTurnedAwayAfterItsRequestToo: the other ways the shard turns a caller away at
// the start of its stream are decided by a handler, from the request's first message, so the same
// holds for them as for a caller the shard cannot name: nothing is answered before the request has
// arrived, a request of one message is not reset at all, and Open is ended with the reset that is
// no failure.
//
// What answers a request before any handler runs does not wait for it: a path nothing is mounted
// at, a procedure the service does not have, a request Connect does not take. None of those is
// the shard refusing a client of this protocol, and they are not this package's to delay: the
// test records what they look like and requires nothing of them.
func TestANamedCallerIsTurnedAwayAfterItsRequestToo(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.tick()

	t.Cleanup(func() { assert.Zero(t, h.srv.Stats().Opened, "a caller that is turned away gets no session") })

	other := freshHello(h)
	other.ProtocolEpoch++

	command := &cardinalv2.Command{Seq: 1, TypeId: h.putID}
	hello := &cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Hello{Hello: freshHello(h)}}

	const (
		openPath      = cardinalv2connect.SessionServiceOpenProcedure
		subscribePath = cardinalv2connect.SessionServiceSubscribeProcedure
		sendPath      = cardinalv2connect.SessionServiceSendProcedure
	)

	for i, tc := range []struct {
		name        string
		path        string
		contentType string
		// whole is set when the client ends its half of the stream with its message.
		whole   bool
		message proto.Message
		// handled is set for what a handler of the session service decides.
		handled bool
	}{
		{
			name: "open/the first message is not a hello", path: openPath, contentType: grpcContent, handled: true,
			message: &cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Command{Command: command}},
		},
		{
			name: "open/another protocol epoch", path: openPath, contentType: grpcContent, handled: true,
			message: &cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Hello{Hello: other}},
		},
		{
			name: "subscribe/another protocol epoch", path: subscribePath, contentType: grpcContent, handled: true,
			whole: true, message: &cardinalv2.SubscribeRequest{Hello: other},
		},
		{
			name: "subscribe/no hello", path: subscribePath, contentType: grpcContent, handled: true,
			whole: true, message: &cardinalv2.SubscribeRequest{},
		},
		{
			name: "send/no session", path: sendPath, contentType: grpcContent, handled: true,
			whole: true, message: &cardinalv2.SendRequest{Commands: []*cardinalv2.Command{command}},
		},
		{
			name: "a procedure the service does not have", contentType: grpcContent, message: hello,
			path: "/" + cardinalv2connect.SessionServiceName + "/Elsewhere",
		},
		{
			name: "a path nothing is mounted at", contentType: grpcContent, message: hello,
			path: "/worldengine.cardinal.v2.ElsewhereService/Open",
		},
		{
			name: "a content type Connect does not take", contentType: "text/plain", message: hello,
			path: openPath,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			conn := dialH2(t, h.http.URL)
			conn.request(tc.path, tc.contentType, transport.DevPlayerIDHeader, "erin"+strconv.Itoa(i))

			early := conn.settled()

			conn.data(enveloped(t, tc.message), tc.whole)
			require.True(t, conn.awaitEnd(), "nothing answered: %s", frameNames(conn.sent()))

			answer := conn.settled()

			t.Logf("%s: before the request's message: %s; in all: %s", tc.name, frameNames(early), frameNames(answer))

			if !tc.handled {
				return
			}

			assert.Empty(t, early, "the shard answered a request it had not read: %s", frameNames(early))

			if tc.whole {
				assert.Empty(t, resets(answer), "a request that had ended was reset: %s", frameNames(answer))
			} else {
				assert.Equal(t, []uint32{h2NoError}, resets(answer), "%s", frameNames(answer))
			}
		})
	}
}

// TestRefusalWaitsForTheWholeHello: Open's request is read by hand up to the end of its first
// message, since the request itself never ends. A hello that arrives in pieces, cut inside the
// five bytes that say how long it is and again inside the message, is waited for to its last
// byte.
func TestRefusalWaitsForTheWholeHello(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	calls := refusedCalls(t, h)

	for _, name := range []string{"open/grpc", "open/connect"} {
		call := calls[name]

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			conn := dialH2(t, h.http.URL)
			conn.request(call.path, call.contentType, connectVersion, "1")

			const prefix = 5

			half := prefix + (len(call.body)-prefix)/2
			for _, piece := range [][]byte{call.body[:2], call.body[2:half]} {
				conn.data(piece, false)

				early := conn.settled()
				require.Empty(t, early, "the shard answered a hello it had part of: %s", frameNames(early))
			}

			conn.data(call.body[half:], false)
			require.True(t, conn.awaitEnd(), "the shard never answered: %s", frameNames(conn.sent()))

			requireRefusal(t, call.contentType, true, conn.settled())
		})
	}
}

// TestRefusalReadsNoMoreOfOpenThanItsHello: the bytes behind the hello of a refused Open are not
// waited for. A client that sends a command right behind its hello is refused when the hello has
// arrived, and the rest is not read.
func TestRefusalReadsNoMoreOfOpenThanItsHello(t *testing.T) {
	t.Parallel()

	// Long enough that a shard that waited for more than the hello would still be waiting.
	const wait = time.Minute

	h := newHarness(t, func(o *transport.Options) { o.RefusalWait = wait })
	call := refusedCalls(t, h)["open/grpc"]

	conn := dialH2(t, h.http.URL)
	asked := time.Now()

	conn.request(call.path, call.contentType, testStreamIDHeader, "hello")

	// The hello and the first bytes of a second message in one frame: the second is never whole.
	conn.data(append(bytes.Clone(call.body), 0, 0, 0), false)

	require.True(t, conn.awaitEnd(), "the shard never answered: %s", frameNames(conn.sent()))
	requireRefusal(t, call.contentType, true, conn.settled())

	exited := awaitExit(t, h, "hello", 10*time.Second)
	assert.Less(t, exited.Sub(asked), wait/2)
}

// TestRefusalDoesNotWaitForEver: a caller the shard cannot name that sends its request's headers
// and nothing else is refused when Options.RefusalWait has passed, and its handler is gone. It is
// not refused before, when its request might still come.
func TestRefusalDoesNotWaitForEver(t *testing.T) {
	t.Parallel()

	const wait = 400 * time.Millisecond

	h := newHarness(t, func(o *transport.Options) { o.RefusalWait = wait })

	for name, call := range refusedCalls(t, h) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			conn := dialH2(t, h.http.URL)
			asked := time.Now()

			conn.request(call.path, call.contentType, connectVersion, "1", testStreamIDHeader, name)

			require.True(t, conn.awaitEnd(), "the shard never answered: %s", frameNames(conn.sent()))
			assert.GreaterOrEqual(t, time.Since(asked), wait, "the shard did not wait for the request")

			// The request is still open, whichever RPC it is of.
			requireRefusal(t, call.contentType, true, conn.settled())

			exited := awaitExit(t, h, name, 10*time.Second)
			assert.GreaterOrEqual(t, exited.Sub(asked), wait)
		})
	}
}

// TestRefusalIsNotHeldByAClientThatDoesNotRead: the refusal is a write like any other, and in the
// Connect protocol its status travels as data, which HTTP/2 lets a client hold back: one that
// gives its stream no window is never sent it. Such a caller does not keep its stream, or the
// goroutine that serves it, past the refusal's write deadline: Options.RefusalWait and
// Options.TeardownGrace after the shard decided to refuse it.
func TestRefusalIsNotHeldByAClientThatDoesNotRead(t *testing.T) {
	t.Parallel()

	const (
		wait  = 300 * time.Millisecond
		grace = 300 * time.Millisecond
	)

	h := newHarness(t, func(o *transport.Options) { o.RefusalWait, o.TeardownGrace = wait, grace })
	call := refusedCalls(t, h)["subscribe/connect"]

	// No window at all: the shard may send headers on the stream, and not a byte of data.
	conn := dialH2(t, h.http.URL, 0)
	asked := time.Now()

	conn.request(call.path, call.contentType, connectVersion, "1")
	conn.data(call.body, true)

	// The shard has the whole request at once, and nothing it may send but the response's
	// headers. They are waited for as long as a busy machine takes to send them, and the quiet
	// after them shows that no data follows: settled alone gives a frame that must be there only
	// h2Quiet. It gives the stream up when the deadline passes, which is the only way out; that
	// reset is checked below, whenever it comes.
	require.Eventually(t, func() bool { return len(conn.sent()) > 0 }, h2Answer, time.Millisecond,
		"the shard sent a client with no window nothing, not even the response's headers")

	var held []h2Frame

	for _, frame := range conn.settled() {
		if frame.kind != h2RSTStream {
			held = append(held, frame)
		}
	}

	require.Equal(t, "HEADERS", frameNames(held), "what a client with no window is sent")

	require.True(t, conn.awaitEnd(), "the shard held the stream: %s", frameNames(conn.sent()))
	assert.GreaterOrEqual(t, time.Since(asked), wait+grace, "the shard gave the stream up before its deadline")
	assert.Equal(t, []uint32{h2InternalError}, resets(conn.settled()))
}

// TestRefusalReadsNoMoreThanItsBound: a caller the shard cannot name whose request is larger than
// the shard reads of such a request is refused when that much has arrived, and its handler is
// gone: the rest is not waited for.
func TestRefusalReadsNoMoreThanItsBound(t *testing.T) {
	t.Parallel()

	// Long enough that a handler that waited for the rest of the request would still be there.
	const wait = time.Minute

	h := newHarness(t, func(o *transport.Options) { o.RefusalWait = wait })

	// The request never ends, and is more than the bound long when the shard answers.
	body, feed := io.Pipe()
	defer func() { _ = feed.Close() }()

	go func() {
		chunk := make([]byte, 64<<10)

		for {
			if _, err := feed.Write(chunk); err != nil {
				return
			}
		}
	}()

	req, err := http.NewRequestWithContext(
		t.Context(), http.MethodPost, h.http.URL+cardinalv2connect.SessionServiceSendProcedure, body,
	)
	require.NoError(t, err)

	req.Header.Set("Content-Type", connectMessageContent)
	req.Header.Set(connectVersion, "1")
	req.Header.Set(testStreamIDHeader, "large")

	asked := time.Now()

	resp, err := (&http.Client{Transport: h2cTransport(t, 0)}).Do(req)
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	answer, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Contains(t, string(answer), `"code":"unauthenticated"`)

	exited := awaitExit(t, h, "large", 10*time.Second)
	assert.Less(t, exited.Sub(asked), wait/2, "the handler waited for a request it had read enough of")
}

// TestRefusalLeavesAnHTTP1ConnectionUsable: over HTTP/1.1 the deadlines a refusal is read and
// written under are the connection's, and a connection is kept for the next request. A refused
// call must leave neither behind: the session that is opened on the same connection afterwards,
// by a caller the shard names, streams on past the time either deadline was set for.
func TestRefusalLeavesAnHTTP1ConnectionUsable(t *testing.T) {
	t.Parallel()

	const (
		wait  = 200 * time.Millisecond
		grace = 200 * time.Millisecond
	)

	h := newHarness(t, func(o *transport.Options) { o.RefusalWait, o.TeardownGrace = wait, grace })

	stop := h.ticks(10 * time.Millisecond)
	defer stop()

	// One connection, kept between requests.
	tr := &http.Transport{MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1}
	defer tr.CloseIdleConnections()

	client := cardinalv2connect.NewSessionServiceClient(&http.Client{Transport: tr}, h.http.URL)

	// reused says, for each call, whether its request went out on a connection that was there.
	var (
		mu     sync.Mutex
		reused []bool
	)

	traced := func() context.Context {
		return httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				mu.Lock()
				defer mu.Unlock()

				reused = append(reused, info.Reused)
			},
		})
	}

	_, err := client.Send(traced(), connect.NewRequest(&cardinalv2.SendRequest{
		Commands: []*cardinalv2.Command{{Seq: 1, TypeId: h.putID}},
	}))
	requireCode(t, connect.CodeUnauthenticated, err)

	refused := time.Now()

	subscribe := connect.NewRequest(&cardinalv2.SubscribeRequest{Hello: freshHello(h)})
	subscribe.Header().Set(transport.DevPlayerIDHeader, "carol")

	ctx, cancel := context.WithCancel(traced())
	defer cancel()

	stream, err := client.Subscribe(ctx, subscribe)
	require.NoError(t, err)

	defer func() { _ = stream.Close() }()

	mu.Lock()
	require.Equal(t, []bool{false, true}, reused, "the session did not open on the refused call's connection")
	mu.Unlock()

	// Frames keep coming until well after both deadlines of the refusal.
	var last cardinal.TickNum

	for time.Since(refused) < 3*(wait+grace) {
		require.True(t, stream.Receive(), "the session's stream ended: %v", stream.Err())

		if frame := stream.Msg().GetTick(); frame != nil {
			last = cardinal.TickNum(frame.GetTick())
		}
	}

	assert.NotZero(t, last, "the session got no tick frame")
}

// TestRefusalIsUnauthenticatedWhateverTheAuthenticatorSays: an authenticator's refusal reaches the
// client as "unauthenticated" also when the authenticator returned an error that names no status,
// which a client would otherwise be told as "unknown" and might try again.
func TestRefusalIsUnauthenticatedWhateverTheAuthenticatorSays(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *transport.Options) { o.Authenticator = bareAuthenticator{} })

	err := h.openError("alice", clientOptions{})
	requireCode(t, connect.CodeUnauthenticated, err)
	require.ErrorContains(t, err, "nobody is let in")
	assert.False(t, transport.EndOf(err).MayReconnect())

	// A status the authenticator does name is the client's to read: this one says to come back.
	err = h.openError("busy", clientOptions{})
	requireCode(t, connect.CodeUnavailable, err)
	assert.True(t, transport.EndOf(err).MayReconnect())

	assert.Equal(t, uint64(2), h.srv.Stats().Unnamed)
}

// bareAuthenticator names nobody, with an error that is not a Connect error, except for the
// caller "busy", whom it refuses with a status of its own.
type bareAuthenticator struct{}

func (bareAuthenticator) Authenticate(_ context.Context, req *http.Request) (cardinal.Identity, error) {
	if req.Header.Get(transport.DevPlayerIDHeader) == "busy" {
		return "", connect.NewError(connect.CodeUnavailable, errors.New("the key set cannot be read"))
	}

	return "", errors.New("nobody is let in")
}
