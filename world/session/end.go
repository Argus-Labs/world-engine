// Package session implements Slim v4's WebSocket session server, authentication, player roster,
// input cursors, and Go WebSocket client.
package session

import (
	"fmt"

	worldsync "github.com/argus-labs/world-engine/world/sync"
)

// WebSocket application close codes (RFC 6455 private range 4000-4999) mapped 1-to-1 onto [StreamEnd].
const (
	CloseReplaced       = 4001 // Goodbye(REPLACED) -> EndSuperseded (terminal)
	CloseFlooded        = 4002 // Goodbye(FLOODED) -> EndFailed (terminal)
	CloseUnauthorized   = 4003 // Hello(UNAUTHORIZED) -> EndUnauthorized (refresh token & retry)
	CloseUpdateRequired = 4004 // Hello(UPDATE_REQUIRED) -> EndUpdateRequired (terminal, never retry)
	CloseLagged         = 4005 // Goodbye(LAGGED) -> EndUnavailable (auto-reconnect)
	CloseStopping       = 4006 // Goodbye(STOPPING) -> EndUnavailable (auto-reconnect)
	CloseServerOlder    = 4007 // Hello(SERVER_OLDER) -> EndUnavailable (retry)
	CloseRejected       = 4008 // Hello(REJECTED) -> EndFailed (terminal)
)

// StreamEnd classifies why a session ended for client recovery logic.
type StreamEnd uint8

const (
	// EndNone indicates the session has not ended.
	EndNone StreamEnd = iota
	// EndClosed indicates an unexpected socket/network close. Client may auto-reconnect.
	EndClosed
	// EndUnavailable indicates a transient server end (LAGGED, STOPPING, SERVER_OLDER). Auto-reconnect.
	EndUnavailable
	// EndSuperseded indicates a newer session of the same identity replaced this one. Do not auto-reconnect.
	EndSuperseded
	// EndUnauthorized indicates an invalid or expired token. Refresh credentials and retry.
	EndUnauthorized
	// EndUpdateRequired indicates the client schema is too old for the server. Terminal; never retry.
	EndUpdateRequired
	// EndFailed indicates a permanent protocol or policy refusal (FLOODED, REJECTED). Terminal.
	EndFailed
	// EndTimedOut indicates a handshake or command reply deadline expired.
	EndTimedOut
)

// String returns a human-readable name for e.
func (e StreamEnd) String() string {
	switch e {
	case EndNone:
		return "none"
	case EndClosed:
		return "closed"
	case EndUnavailable:
		return "unavailable"
	case EndSuperseded:
		return "superseded"
	case EndUnauthorized:
		return "unauthorized"
	case EndUpdateRequired:
		return "update_required"
	case EndFailed:
		return "failed"
	case EndTimedOut:
		return "timed_out"
	default:
		return fmt.Sprintf("unknown(%d)", e)
	}
}

// MayReconnect reports whether a client may automatically open a new session with the same credentials.
func (e StreamEnd) MayReconnect() bool {
	return e == EndClosed || e == EndUnavailable
}

// EndOfCloseCode maps an RFC 6455 close code onto [StreamEnd].
func EndOfCloseCode(code int) StreamEnd {
	switch code {
	case CloseReplaced:
		return EndSuperseded
	case CloseFlooded, CloseRejected:
		return EndFailed
	case CloseUnauthorized:
		return EndUnauthorized
	case CloseUpdateRequired:
		return EndUpdateRequired
	case CloseLagged, CloseStopping, CloseServerOlder, 1001:
		return EndUnavailable
	default:
		return EndClosed
	}
}

// EndOfGoodbye maps a [worldsync.GoodbyeReason] onto [StreamEnd].
func EndOfGoodbye(reason worldsync.GoodbyeReason) StreamEnd {
	switch reason {
	case worldsync.GoodbyeReplaced:
		return EndSuperseded
	case worldsync.GoodbyeLagged, worldsync.GoodbyeStopping:
		return EndUnavailable
	case worldsync.GoodbyeFlooded:
		return EndFailed
	default:
		return EndFailed
	}
}

// EndOfHelloStatus maps a non-OK [worldsync.HelloStatus] onto [StreamEnd] and its WS close code.
func EndOfHelloStatus(status worldsync.HelloStatus) (StreamEnd, int) {
	switch status {
	case worldsync.HelloOK:
		return EndNone, 0
	case worldsync.HelloUpdateRequired:
		return EndUpdateRequired, CloseUpdateRequired
	case worldsync.HelloUnauthorized:
		return EndUnauthorized, CloseUnauthorized
	case worldsync.HelloServerOlder:
		return EndUnavailable, CloseServerOlder
	case worldsync.HelloRejected:
		return EndFailed, CloseRejected
	default:
		return EndFailed, CloseRejected
	}
}

// CloseError reports a structured session end returned by [Client].
type CloseError struct {
	End     StreamEnd
	Code    int
	Message string
}

func (e *CloseError) Error() string {
	return fmt.Sprintf("session closed (%s, code %d): %s", e.End, e.Code, e.Message)
}
