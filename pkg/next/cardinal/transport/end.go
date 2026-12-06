package transport

import (
	"errors"

	"connectrpc.com/connect"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
)

// StreamEnd is what the end of a session's stream means for a client that wants its session back:
// the table under "How a stream ends" in FRAME.md. The C# client's StreamEnd is the same table.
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

// EndOf says what err means for a client that wants its session back. err is the error a
// session's stream ended with, from [Client.Open] or [ClientSession.Receive], or the error
// [replica.Mirror.Apply] returned for the shard's hello: a stream whose hello refused the session
// ends with a bare [io.EOF] afterwards, which says nothing, so a client that applies its stream to
// a mirror asks about the mirror's error when there is one.
func EndOf(err error) StreamEnd {
	if errors.Is(err, replica.ErrRefused) {
		return EndFailed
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
