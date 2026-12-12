package transport

import (
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"

	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// -------------------------------------------------------------------------------------------------
// Callers the shard cannot name
// -------------------------------------------------------------------------------------------------

// Who a caller is, is decided from its request's headers, before any of the body is read and
// before any handler runs. The answer to a caller that is refused waits all the same, for the
// request to be as far along as its client takes it before it can know the answer.
//
// The reason is how HTTP/2 ends a stream. A server that answers while the request is still open
// ends the stream with RST_STREAM(NO_ERROR) after its answer, which tells the client to stop
// sending and is no failure (RFC 9113, section 8.1). What the client had already sent then
// arrives on a closed stream, and the server must answer that with RST_STREAM(STREAM_CLOSED),
// which is one. A client that comes to that reset before it has read the answer reports a
// broken stream where it was refused, and a broken stream is something a client tries again:
// .NET's HTTP/2 client reported one refusal in twenty that way, and the caller that came back
// was refused again, for ever.
//
// So the shard reads what the client sends unasked, and drops it, and only then refuses:
//
//   - A request of one message (Subscribe, Send) is read to its end. The client has then closed
//     its half of the stream, the answer closes the other, and no reset is sent at all.
//   - Open's request has no end. It is read up to the end of its first message, the hello, which
//     is all a client sends before the shard has answered it. The stream then ends with the
//     answer and RST_STREAM(NO_ERROR), as every session stream the shard ends does, and nothing
//     of the client's is on its way to a closed stream.
//
// Nothing of what is read is kept, decoded or looked at, and it is read for a bounded time and
// up to a bounded size: see [Options.RefusalWait] and refusedRequestBytes. Over HTTP/1.1 a
// server reads a request before it answers it in any case, and the same code runs there.

// DefaultRefusalWait is how long a request that is going to be refused may take to arrive.
const DefaultRefusalWait = 5 * time.Second

// refusedRequestBytes is how much of a request that is going to be refused is read. It is the
// flow-control window an HTTP/2 stream starts with here: what a client can have sent before the
// shard has read anything.
const refusedRequestBytes = 1 << 20

// envelopePrefix is the length of what gRPC, gRPC-Web and the streams of the Connect protocol put
// before each message: a byte of flags and the message's length.
const envelopePrefix = 5

// identified returns next behind the authenticator. A request the authenticator names reaches
// next with its identity, which IdentityFromContext returns. Any other is turned away here: this
// is the one place that decides who is calling, for the session streams and for the unary Send
// alike.
func (s *Server) identified(next http.Handler) http.Handler {
	// The default codecs: an error's details are the only thing the writer encodes.
	refusals := connect.NewErrorWriter()

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := s.opts.Authenticator.Authenticate(r.Context(), r)
		if err != nil {
			s.turnAway(refusals, w, r, err)

			return
		}

		next.ServeHTTP(w, r.WithContext(authn.SetInfo(r.Context(), id)))
	})
}

// turnAway refuses a request whose caller the authenticator did not name, once the request has
// arrived as far as it will. The caller gets no session, and nothing of it reaches a handler, an
// interceptor or the tick loop: it holds this goroutine and its stream for at most
// Options.RefusalWait and Options.TeardownGrace together.
func (s *Server) turnAway(refusals *connect.ErrorWriter, w http.ResponseWriter, r *http.Request, cause error) {
	s.stats.unnamed.Add(1)

	// An authenticator's refusal is "unauthenticated" by its contract. One that returns a bare
	// error would otherwise reach the client as "unknown", which a client may take for a failure
	// that passes.
	if _, named := errors.AsType[*connect.Error](cause); !named {
		cause = connect.NewError(connect.CodeUnauthenticated, cause)
	}

	// The read waits for a client that is slow to send, and the write for one that does not
	// read. Both deadlines are the stream's own over HTTP/2, where the server drops them with
	// the stream. Over HTTP/1.1 they are the connection's, and the server takes them off again
	// before it reads the connection's next request.
	now := time.Now()
	control := http.NewResponseController(w)
	_ = control.SetReadDeadline(now.Add(s.opts.RefusalWait))
	_ = control.SetWriteDeadline(now.Add(s.opts.RefusalWait + s.opts.TeardownGrace))

	awaitRequest(r)

	// A write that fails has nobody left to tell.
	_ = refusals.Write(w, r, cause)
}

// awaitRequest reads, and drops, what a client sends before it has the answer to its request's
// headers: all of a request that ends, and the first message of Open's, which does not. It
// returns early when the request's read deadline passes, when the request breaks, and at
// refusedRequestBytes.
func awaitRequest(r *http.Request) {
	limit := int64(refusedRequestBytes)

	if r.URL.Path == cardinalv2connect.SessionServiceOpenProcedure {
		var prefix [envelopePrefix]byte

		if _, err := io.ReadFull(r.Body, prefix[:]); err != nil {
			return
		}

		limit = min(limit, int64(binary.BigEndian.Uint32(prefix[1:])))
	}

	_, _ = io.CopyN(io.Discard, r.Body, limit)
}
