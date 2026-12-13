package session_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world/replica"
	"github.com/argus-labs/world-engine/pkg/world/session"
	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
)

// TestEndOfEveryStatus: the table under "How a stream ends" in FRAME.md, status by status. The C#
// client's GrpcTransport holds the same table, and its tests check it against the same list.
func TestEndOfEveryStatus(t *testing.T) {
	t.Parallel()

	ends := map[connect.Code]session.StreamEnd{
		connect.CodeCanceled:           session.EndClosed,
		connect.CodeUnknown:            session.EndClosed,
		connect.CodeInvalidArgument:    session.EndFailed,
		connect.CodeDeadlineExceeded:   session.EndClosed,
		connect.CodeNotFound:           session.EndFailed,
		connect.CodeAlreadyExists:      session.EndClosed,
		connect.CodePermissionDenied:   session.EndFailed,
		connect.CodeResourceExhausted:  session.EndFailed,
		connect.CodeFailedPrecondition: session.EndFailed,
		connect.CodeAborted:            session.EndSuperseded,
		connect.CodeOutOfRange:         session.EndClosed,
		connect.CodeUnimplemented:      session.EndFailed,
		connect.CodeInternal:           session.EndClosed,
		connect.CodeUnavailable:        session.EndUnavailable,
		connect.CodeDataLoss:           session.EndClosed,
		connect.CodeUnauthenticated:    session.EndFailed,
	}

	// Every code there is has a row.
	for code := connect.CodeCanceled; code <= connect.CodeUnauthenticated; code++ {
		want, ok := ends[code]
		require.True(t, ok, "no row for %s", code)

		err := fmt.Errorf("receive on the session: %w", connect.NewError(code, errors.New("said the shard")))
		assert.Equal(t, want, session.EndOf(err), "%s", code)
	}

	// A stream that just ended, and an error that is nobody's status, are the network's.
	assert.Equal(t, session.EndClosed, session.EndOf(io.EOF))
	assert.Equal(t, session.EndClosed, session.EndOf(io.ErrUnexpectedEOF))
	assert.Equal(t, session.EndClosed, session.EndOf(context.DeadlineExceeded))

	// A hello that refused the session is the mirror's error, whatever the stream ended with.
	assert.Equal(t, session.EndFailed, session.EndOf(fmt.Errorf("apply a server message: %w", replica.ErrRefused)))

	for end, may := range map[session.StreamEnd]bool{
		session.EndClosed: true, session.EndUnavailable: true,
		session.EndSuperseded: false, session.EndFailed: false,
	} {
		assert.Equal(t, may, end.MayReconnect(), "%s", end)
	}
}

// TestEndOfEveryGoodbyeReason: the table under "The goodbye" in FRAME.md, reason by reason, and
// the goodbye before every status of the table above: the goodbye is the verdict. The C# client's
// Goodbye.EndOf holds the same table, and its GoodbyeTests the same rows.
func TestEndOfEveryGoodbyeReason(t *testing.T) {
	t.Parallel()

	ends := map[worldv2.GoodbyeReason]session.StreamEnd{
		worldv2.GoodbyeReason_GOODBYE_REASON_UNSPECIFIED: session.EndFailed,
		worldv2.GoodbyeReason_GOODBYE_REASON_REPLACED:    session.EndSuperseded,
		worldv2.GoodbyeReason_GOODBYE_REASON_FLOODED:     session.EndFailed,
		worldv2.GoodbyeReason_GOODBYE_REASON_LAGGED:      session.EndUnavailable,
		worldv2.GoodbyeReason_GOODBYE_REASON_STALLED:     session.EndUnavailable,
		worldv2.GoodbyeReason_GOODBYE_REASON_STOPPING:    session.EndUnavailable,
		// A reason from after this build.
		99: session.EndFailed,
	}

	// Every reason there is has a row.
	for number := range worldv2.GoodbyeReason_name {
		_, ok := ends[worldv2.GoodbyeReason(number)]
		require.True(t, ok, "no row for %s", worldv2.GoodbyeReason(number))
	}

	for reason, want := range ends {
		assert.Equal(t, want, session.EndOfGoodbye(reason), "%s", reason)

		// Whatever the stream ended with after the goodbye.
		for code := connect.CodeCanceled; code <= connect.CodeUnauthenticated; code++ {
			err := &session.GoodbyeError{
				Reason:  reason,
				Message: "said",
				Err:     connect.NewError(code, errors.New("then")),
			}
			assert.Equal(
				t,
				want,
				session.EndOf(fmt.Errorf("receive on the session: %w", err)),
				"%s, then %s",
				reason,
				code,
			)
			assert.Equal(t, code, connect.CodeOf(err), "the status is still there to be read")
		}

		assert.Equal(
			t,
			want,
			session.EndOf(&session.GoodbyeError{Reason: reason, Err: io.ErrUnexpectedEOF}),
			"%s, then a reset",
			reason,
		)
	}
}

// caller makes the session service's calls as one player, or as nobody, through the generated
// client, and returns what each call ended with.
type caller struct {
	t      *testing.T
	client worldv2connect.SessionServiceClient
	player string
}

func (c caller) name(header http.Header) {
	if c.player != "" {
		header.Set(session.DevPlayerIDHeader, c.player)
	}
}

// subscribe opens a session with the hello and returns what its stream ended with: the refusal of
// its hello, as a mirror reports it, when the shard sent one.
func (c caller) subscribe(hello *worldv2.ClientHello) error {
	req := connect.NewRequest(&worldv2.SubscribeRequest{Hello: hello})
	c.name(req.Header())

	stream, err := c.client.Subscribe(c.t.Context(), req)
	if err != nil {
		return err //nolint:wrapcheck // the test reads the Connect code off it
	}

	defer func() { _ = stream.Close() }()

	for stream.Receive() {
		if status := stream.Msg().GetHello().GetStatus(); status != worldv2.HelloStatus_HELLO_STATUS_OK {
			return fmt.Errorf("%w: %s", replica.ErrRefused, status)
		}
	}

	return stream.Err() //nolint:wrapcheck // the test reads the Connect code off it
}

// send sends the commands and returns what the call ended with.
func (c caller) send(commands ...*worldv2.Command) error {
	req := connect.NewRequest(&worldv2.SendRequest{Commands: commands})
	c.name(req.Header())

	_, err := c.client.Send(c.t.Context(), req)

	return err //nolint:wrapcheck // the test reads the Connect code off it
}

// open opens a session whose first message is first, and returns what its stream ended with.
func (c caller) open(first *worldv2.ClientMessage) error {
	stream := c.client.Open(c.t.Context())
	c.name(stream.RequestHeader())

	defer func() {
		_ = stream.CloseRequest()
		_ = stream.CloseResponse()
	}()

	if err := stream.Send(first); err != nil {
		return err //nolint:wrapcheck // the test reads the Connect code off it
	}

	_, err := stream.Receive()

	return err //nolint:wrapcheck // the test reads the Connect code off it
}

// TestHowAStreamBegins: every way a caller is turned away at the start of a stream, or with its
// Send, as a client sees it: the status, and that a client may not come back by itself after any
// of them. None leaves a session behind.
func TestHowAStreamBegins(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.tick()

	t.Cleanup(func() {
		assert.Zero(t, h.srv.Stats().Opened)
		assert.Zero(t, h.srv.Sessions())
	})

	httpClient := &http.Client{Transport: h2cTransport(t, 0)}
	other := h.catalog.Epoch() + 1
	command := &worldv2.Command{Seq: 1, TypeId: h.putID}

	otherEpoch := freshHello(h)
	otherEpoch.ProtocolEpoch = other

	for _, tc := range []struct {
		name string
		// call makes the call, as the player erin or as nobody.
		call func(erin, nobody caller) error
		// code is the status the call ends with, or zero for a hello that refuses the session.
		code connect.Code
	}{
		{
			name: "open/no identity",
			call: func(caller, caller) error { return h.openError("", h.fresh()) },
			code: connect.CodeUnauthenticated,
		},
		{
			name: "subscribe/no identity",
			call: func(_, nobody caller) error { return nobody.subscribe(freshHello(h)) },
			code: connect.CodeUnauthenticated,
		},
		{
			name: "send/no identity",
			call: func(_, nobody caller) error { return nobody.send(command) },
			code: connect.CodeUnauthenticated,
		},
		{
			name: "open/another protocol epoch",
			call: func(caller, caller) error {
				opts := h.fresh()
				opts.epoch = &other

				return h.openError("erin", opts)
			},
		},
		{
			name: "subscribe/another protocol epoch",
			call: func(erin, _ caller) error { return erin.subscribe(otherEpoch) },
		},
		{
			name: "open/the first message is not a hello",
			call: func(erin, _ caller) error {
				first := &worldv2.ClientMessage_Command{Command: command}

				return erin.open(&worldv2.ClientMessage{Kind: first})
			},
			code: connect.CodeInvalidArgument,
		},
		{
			name: "subscribe/no hello",
			call: func(erin, _ caller) error { return erin.subscribe(nil) },
			code: connect.CodeInvalidArgument,
		},
		{
			name: "send/no session",
			call: func(erin, _ caller) error { return erin.send(command) },
			code: connect.CodeFailedPrecondition,
		},
		{
			name: "send/no commands",
			call: func(erin, _ caller) error { return erin.send() },
			code: connect.CodeInvalidArgument,
		},
		{
			// The host's other paths: a shard that does not speak this protocol, or no shard.
			name: "an address that serves no session service",
			call: func(erin, _ caller) error {
				erin.client = worldv2connect.NewSessionServiceClient(httpClient, h.http.URL+"/elsewhere")

				return erin.subscribe(freshHello(h))
			},
			code: connect.CodeUnimplemented,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := worldv2connect.NewSessionServiceClient(httpClient, h.http.URL)

			err := tc.call(caller{t: t, client: client, player: "erin"}, caller{t: t, client: client})
			require.Error(t, err)

			if tc.code == 0 {
				require.ErrorIs(t, err, replica.ErrRefused)
			} else {
				require.Equal(t, tc.code, connect.CodeOf(err), "%v", err)
			}

			assert.Equal(t, session.EndFailed, session.EndOf(err), "%v", err)
			assert.False(t, session.EndOf(err).MayReconnect())
		})
	}
}

// TestAStoppingShardIsComeBackTo: the one refusal at the start of a stream that a client comes
// back from by itself is the one of a shard that is stopping.
func TestAStoppingShardIsComeBackTo(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	require.NoError(t, h.srv.Shutdown(t.Context()))

	err := h.openError("erin", h.fresh())
	requireCode(t, connect.CodeUnavailable, err)
	assert.Equal(t, session.EndUnavailable, session.EndOf(err))
	assert.True(t, session.EndOf(err).MayReconnect())
}
