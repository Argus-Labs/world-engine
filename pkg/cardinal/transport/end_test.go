package transport_test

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

	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// TestEndOfEveryStatus: the table under "How a stream ends" in FRAME.md, status by status. The C#
// client's GrpcTransport holds the same table, and its tests check it against the same list.
func TestEndOfEveryStatus(t *testing.T) {
	t.Parallel()

	ends := map[connect.Code]transport.StreamEnd{
		connect.CodeCanceled:           transport.EndClosed,
		connect.CodeUnknown:            transport.EndClosed,
		connect.CodeInvalidArgument:    transport.EndFailed,
		connect.CodeDeadlineExceeded:   transport.EndClosed,
		connect.CodeNotFound:           transport.EndFailed,
		connect.CodeAlreadyExists:      transport.EndClosed,
		connect.CodePermissionDenied:   transport.EndFailed,
		connect.CodeResourceExhausted:  transport.EndFailed,
		connect.CodeFailedPrecondition: transport.EndFailed,
		connect.CodeAborted:            transport.EndSuperseded,
		connect.CodeOutOfRange:         transport.EndClosed,
		connect.CodeUnimplemented:      transport.EndFailed,
		connect.CodeInternal:           transport.EndClosed,
		connect.CodeUnavailable:        transport.EndUnavailable,
		connect.CodeDataLoss:           transport.EndClosed,
		connect.CodeUnauthenticated:    transport.EndFailed,
	}

	// Every code there is has a row.
	for code := connect.CodeCanceled; code <= connect.CodeUnauthenticated; code++ {
		want, ok := ends[code]
		require.True(t, ok, "no row for %s", code)

		err := fmt.Errorf("receive on the session: %w", connect.NewError(code, errors.New("said the shard")))
		assert.Equal(t, want, transport.EndOf(err), "%s", code)
	}

	// A stream that just ended, and an error that is nobody's status, are the network's.
	assert.Equal(t, transport.EndClosed, transport.EndOf(io.EOF))
	assert.Equal(t, transport.EndClosed, transport.EndOf(io.ErrUnexpectedEOF))
	assert.Equal(t, transport.EndClosed, transport.EndOf(context.DeadlineExceeded))

	// A hello that refused the session is the mirror's error, whatever the stream ended with.
	assert.Equal(t, transport.EndFailed, transport.EndOf(fmt.Errorf("apply a server message: %w", replica.ErrRefused)))

	for end, may := range map[transport.StreamEnd]bool{
		transport.EndClosed: true, transport.EndUnavailable: true,
		transport.EndSuperseded: false, transport.EndFailed: false,
	} {
		assert.Equal(t, may, end.MayReconnect(), "%s", end)
	}
}

// TestEndOfEveryGoodbyeReason: the table under "The goodbye" in FRAME.md, reason by reason, and
// the goodbye before every status of the table above: the goodbye is the verdict. The C# client's
// Goodbye.EndOf holds the same table, and its GoodbyeTests the same rows.
func TestEndOfEveryGoodbyeReason(t *testing.T) {
	t.Parallel()

	ends := map[cardinalv2.GoodbyeReason]transport.StreamEnd{
		cardinalv2.GoodbyeReason_GOODBYE_REASON_UNSPECIFIED: transport.EndFailed,
		cardinalv2.GoodbyeReason_GOODBYE_REASON_REPLACED:    transport.EndSuperseded,
		cardinalv2.GoodbyeReason_GOODBYE_REASON_FLOODED:     transport.EndFailed,
		cardinalv2.GoodbyeReason_GOODBYE_REASON_LAGGED:      transport.EndUnavailable,
		cardinalv2.GoodbyeReason_GOODBYE_REASON_STALLED:     transport.EndUnavailable,
		cardinalv2.GoodbyeReason_GOODBYE_REASON_STOPPING:    transport.EndUnavailable,
		// A reason from after this build.
		99: transport.EndFailed,
	}

	// Every reason there is has a row.
	for number := range cardinalv2.GoodbyeReason_name {
		_, ok := ends[cardinalv2.GoodbyeReason(number)]
		require.True(t, ok, "no row for %s", cardinalv2.GoodbyeReason(number))
	}

	for reason, want := range ends {
		assert.Equal(t, want, transport.EndOfGoodbye(reason), "%s", reason)

		// Whatever the stream ended with after the goodbye.
		for code := connect.CodeCanceled; code <= connect.CodeUnauthenticated; code++ {
			err := &transport.GoodbyeError{
				Reason:  reason,
				Message: "said",
				Err:     connect.NewError(code, errors.New("then")),
			}
			assert.Equal(
				t,
				want,
				transport.EndOf(fmt.Errorf("receive on the session: %w", err)),
				"%s, then %s",
				reason,
				code,
			)
			assert.Equal(t, code, connect.CodeOf(err), "the status is still there to be read")
		}

		assert.Equal(
			t,
			want,
			transport.EndOf(&transport.GoodbyeError{Reason: reason, Err: io.ErrUnexpectedEOF}),
			"%s, then a reset",
			reason,
		)
	}
}

// caller makes the session service's calls as one player, or as nobody, through the generated
// client, and returns what each call ended with.
type caller struct {
	t      *testing.T
	client cardinalv2connect.SessionServiceClient
	player string
}

func (c caller) name(header http.Header) {
	if c.player != "" {
		header.Set(transport.DevPlayerIDHeader, c.player)
	}
}

// subscribe opens a session with the hello and returns what its stream ended with: the refusal of
// its hello, as a mirror reports it, when the shard sent one.
func (c caller) subscribe(hello *cardinalv2.ClientHello) error {
	req := connect.NewRequest(&cardinalv2.SubscribeRequest{Hello: hello})
	c.name(req.Header())

	stream, err := c.client.Subscribe(c.t.Context(), req)
	if err != nil {
		return err //nolint:wrapcheck // the test reads the Connect code off it
	}

	defer func() { _ = stream.Close() }()

	for stream.Receive() {
		if status := stream.Msg().GetHello().GetStatus(); status != cardinalv2.HelloStatus_HELLO_STATUS_OK {
			return fmt.Errorf("%w: %s", replica.ErrRefused, status)
		}
	}

	return stream.Err() //nolint:wrapcheck // the test reads the Connect code off it
}

// send sends the commands and returns what the call ended with.
func (c caller) send(commands ...*cardinalv2.Command) error {
	req := connect.NewRequest(&cardinalv2.SendRequest{Commands: commands})
	c.name(req.Header())

	_, err := c.client.Send(c.t.Context(), req)

	return err //nolint:wrapcheck // the test reads the Connect code off it
}

// open opens a session whose first message is first, and returns what its stream ended with.
func (c caller) open(first *cardinalv2.ClientMessage) error {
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
	command := &cardinalv2.Command{Seq: 1, TypeId: h.putID}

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
				first := &cardinalv2.ClientMessage_Command{Command: command}

				return erin.open(&cardinalv2.ClientMessage{Kind: first})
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
				erin.client = cardinalv2connect.NewSessionServiceClient(httpClient, h.http.URL+"/elsewhere")

				return erin.subscribe(freshHello(h))
			},
			code: connect.CodeUnimplemented,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := cardinalv2connect.NewSessionServiceClient(httpClient, h.http.URL)

			err := tc.call(caller{t: t, client: client, player: "erin"}, caller{t: t, client: client})
			require.Error(t, err)

			if tc.code == 0 {
				require.ErrorIs(t, err, replica.ErrRefused)
			} else {
				require.Equal(t, tc.code, connect.CodeOf(err), "%v", err)
			}

			assert.Equal(t, transport.EndFailed, transport.EndOf(err), "%v", err)
			assert.False(t, transport.EndOf(err).MayReconnect())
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
	assert.Equal(t, transport.EndUnavailable, transport.EndOf(err))
	assert.True(t, transport.EndOf(err).MayReconnect())
}
