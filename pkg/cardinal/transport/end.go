package transport

import (
	"errors"
	"fmt"

	"connectrpc.com/connect"

	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// StreamEnd is what the end of a session's stream means for a client that wants its session back:
// the table under "How a stream ends" in FRAME.md. The C# client's StreamEnd is the same table.
//
// The ends of an established session that the shard chooses, each said in a goodbye
// ([EndOfGoodbye]), and then ended with its status ([EndOf]). What the
// client does: after EndSuperseded it fails the commands that wait and comes back only when its
// user asks; after EndFailed it keeps them and does not come back by itself; after
// EndUnavailable it keeps them and may come back at once.
//
//	cause (session.go)   goodbye reason        status               end
//	errSuperseded        REPLACED              aborted              EndSuperseded
//	errFlooded           FLOODED               resource exhausted   EndFailed
//	errOversized         FLOODED               resource exhausted   EndFailed
//	errLagged            LAGGED                unavailable          EndUnavailable
//	errStalled           STALLED               unavailable          EndUnavailable
//	errClosing           STOPPING              unavailable          EndUnavailable
//	                     UNSPECIFIED, unknown  any                  EndFailed
//
// errClientGone, the client's own end of the stream or of its connection, is said to nobody.
type StreamEnd uint8

// The ends of a stream.
const (
	// EndClosed is a stream that ended without the shard saying why: the network failed, a
	// deadline passed, or the client closed it. A new stream may be opened.
	EndClosed StreamEnd = iota + 1
	// EndUnavailable is a stream the shard ended and that may be opened again at once: the client
	// fell behind, the shard's journal did, or the shard is stopping ("unavailable").
	EndUnavailable
	// EndSuperseded is a stream the shard ended because a newer session of the same identity
	// replaced it ("aborted"). The client must not open a new stream by itself for this reason:
	// two instances that both did would replace each other for ever.
	EndSuperseded
	// EndFailed is a stream the shard refused, or ended, for a reason the same call would meet
	// again: a caller it cannot name, a client of another protocol epoch, a request that is not
	// one, more commands than it takes. A new stream needs something to have changed first: the
	// credentials, the client's version, the client's code.
	EndFailed
)

// String names the end as the C# client does.
func (e StreamEnd) String() string {
	switch e {
	case EndClosed:
		return "closed"
	case EndUnavailable:
		return "unavailable"
	case EndSuperseded:
		return "superseded"
	case EndFailed:
		return "failed"
	default:
		return "none"
	}
}

// MayReconnect reports whether a client may open a new stream by itself after one that ended this
// way. It may not after a stream a newer session replaced, which comes back only when its user
// asks, and not after one the shard refused, which would be refused again.
func (e StreamEnd) MayReconnect() bool {
	return e == EndClosed || e == EndUnavailable
}

// GoodbyeError is the end of a session the shard said goodbye to: what [ClientSession.Receive]
// returns once the stream has ended after a goodbye. The goodbye is why the session ended,
// whatever the stream then ended with: [EndOf] reads the reason and nothing else of the error.
type GoodbyeError struct {
	// Reason is the shard's reason, and Message its words for it, for a log.
	Reason  cardinalv2.GoodbyeReason
	Message string
	// Err is what the stream ended with after the goodbye: the status of the RPC as a Connect
	// error, or whatever the transport made of a stream that broke first. It says nothing about
	// why the session ended.
	Err error
}

func (e *GoodbyeError) Error() string {
	return fmt.Sprintf("the shard ended the session (%s): %s", goodbyeName(e.Reason), e.Message)
}

// Unwrap returns what the stream ended with, so that the status is still there to be read.
func (e *GoodbyeError) Unwrap() error {
	return e.Err
}

// End is what the goodbye means for a client that wants its session back: see [EndOfGoodbye].
func (e *GoodbyeError) End() StreamEnd {
	return EndOfGoodbye(e.Reason)
}

// goodbyeName names a reason for a log: "replaced", or the number of one this build does not know.
func goodbyeName(reason cardinalv2.GoodbyeReason) string {
	switch reason {
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_REPLACED:
		return "replaced"
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_FLOODED:
		return "flooded"
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_LAGGED:
		return "lagged"
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_STALLED:
		return "stalled"
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_STOPPING:
		return "stopping"
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_UNSPECIFIED:
		return "no reason given"
	default:
		return fmt.Sprintf("reason %d", int32(reason))
	}
}

// EndOfGoodbye says what a goodbye with the reason means for a client that wants its session
// back: the table under "How a stream ends" in FRAME.md. A reason this build does not know is
// [EndFailed]: the client does not come back by itself.
func EndOfGoodbye(reason cardinalv2.GoodbyeReason) StreamEnd {
	switch reason {
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_REPLACED:
		return EndSuperseded
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_LAGGED,
		cardinalv2.GoodbyeReason_GOODBYE_REASON_STALLED,
		cardinalv2.GoodbyeReason_GOODBYE_REASON_STOPPING:
		return EndUnavailable
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_FLOODED, cardinalv2.GoodbyeReason_GOODBYE_REASON_UNSPECIFIED:
		return EndFailed
	default:
		// A reason that was added after this build. It is either safe for a client to read as
		// one after which it stays away, or it is not sent to a client that does not say it
		// knows it.
		return EndFailed
	}
}

// EndOf says what err means for a client that wants its session back. err is the error a
// session's stream ended with, from [Client.Open] or [ClientSession.Receive], or the error
// [replica.Mirror.Apply] returned for the shard's hello: a stream whose hello refused the session
// ends with a bare [io.EOF] afterwards, which says nothing, so a client that applies its stream to
// a mirror asks about the mirror's error when there is one.
//
// A stream the shard said goodbye on ended for the goodbye's reason, whatever came after it: the
// status the shard ended the stream with, or a reset that got to the client first.
func EndOf(err error) StreamEnd {
	if errors.Is(err, replica.ErrRefused) {
		return EndFailed
	}

	if goodbye, ok := errors.AsType[*GoodbyeError](err); ok {
		return goodbye.End()
	}

	//nolint:exhaustive // every code that is not named is the default's
	switch connect.CodeOf(err) {
	case connect.CodeAborted:
		return EndSuperseded
	case connect.CodeUnavailable:
		return EndUnavailable
	case connect.CodeUnauthenticated, connect.CodePermissionDenied, connect.CodeResourceExhausted,
		connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeNotFound,
		connect.CodeUnimplemented:
		return EndFailed
	default:
		// A deadline, a cancellation, a connection that broke, the stream's plain end: nothing a
		// new stream may not cure.
		return EndClosed
	}
}
