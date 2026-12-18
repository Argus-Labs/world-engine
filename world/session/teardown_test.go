package session_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3/worldv3connect"
	"github.com/argus-labs/world-engine/world/session"
)

// connectEnvelope is the five bytes the Connect protocol puts before each message of a stream: a
// byte of flags and the message's length.
const connectEnvelope = 5

// connectEndStream is the flag of the envelope that ends a stream of the Connect protocol.
const connectEndStream = 0x02

// TestStoppedReaderCannotHoldTheEndOfItsStream: not every write of a session stream is a session's.
// The refusal of a client that must update is written before there is a session, and the end of
// every stream is written by Connect after the handler has returned; in the Connect protocol both
// are flow-controlled like any message. A client whose window has no room for one of them, and
// who never reads, holds the handler only for the teardown grace.
func TestStoppedReaderCannotHoldTheEndOfItsStream(t *testing.T) {
	t.Parallel()

	// Long enough that a handler nobody holds is gone well before it, so that leaving at the grace
	// and not before shows the client did hold it.
	const grace = 500 * time.Millisecond

	h := newHarness(t, func(o *session.Options) { o.TeardownGrace = grace })

	hash := h.catalog.SchemaHash()
	hello, err := proto.Marshal(&worldv3.SubscribeRequest{
		Hello: &worldv3.ClientHello{ProtocolEpoch: h.catalog.Epoch() + 1, SchemaHash: hash[:]},
	})
	require.NoError(t, err)

	request := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(hello)))
	request = append(request, hello...)

	// subscribe asks for a session of another protocol epoch, as a client of the Connect protocol
	// does, and returns the response without reading any of its body.
	subscribe := func(id string, window int) *http.Response {
		req, err := http.NewRequestWithContext(
			t.Context(), http.MethodPost, h.http.URL+worldv3connect.SessionServiceSubscribeProcedure,
			bytes.NewReader(request),
		)
		require.NoError(t, err)

		req.Header.Set("Content-Type", "application/connect+proto")
		req.Header.Set("Connect-Protocol-Version", "1")
		req.Header.Set(testStreamIDHeader, id)
		req.Header.Set(session.DevPlayerIDHeader, id)

		resp, err := (&http.Client{Transport: h2cTransport(t, window)}).Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		t.Cleanup(func() { _ = resp.Body.Close() })

		return resp
	}

	// A client that reads is told to update, and then its stream ends. What it read says how many
	// bytes the refusal takes of a window.
	reads := subscribe("reads", 0)

	whole, err := io.ReadAll(reads.Body)
	require.NoError(t, err)
	require.Greater(t, len(whole), connectEnvelope)

	refusal := connectEnvelope + int(binary.BigEndian.Uint32(whole[1:connectEnvelope]))
	require.Greater(t, len(whole), refusal, "the stream's end follows the refusal")
	require.Equal(t, byte(connectEndStream), whole[refusal]&connectEndStream)

	awaitExit(t, h, "reads", 30*time.Second)

	for _, held := range []struct {
		name   string
		window int
		// read is how much of the refusal the client has when its stream is reset.
		read int
	}{
		// The refusal fills the window, and the end of the stream has no room.
		{name: "end", window: refusal, read: refusal},
		// The refusal itself has no room.
		{name: "refusal", window: refusal - 1, read: refusal - 1},
	} {
		t.Run(held.name, func(t *testing.T) {
			t.Parallel()

			asked := time.Now()
			resp := subscribe(held.name, held.window)

			exited := awaitExit(t, h, held.name, 30*time.Second)
			assert.GreaterOrEqual(t, exited.Sub(asked), grace, "nothing held the handler")

			// The stream was reset, so the client that reads at last gets what was in its window
			// and no end.
			got, err := io.ReadAll(resp.Body)
			require.Error(t, err)
			assert.Equal(t, whole[:held.read], got)
		})
	}
}

// TestShutdownTinyTeardownGraceWithStuckWriter verifies that Shutdown with an already-canceled
// context and a tiny TeardownGrace (1 ms) gives the HTTP/2 reset and handler unwind enough cushion
// to return nil cleanly instead of spuriously reporting open sessions.
func TestShutdownTinyTeardownGraceWithStuckWriter(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *session.Options) {
		o.QueueBytes = 256 << 20
		o.LagLimit = time.Minute
		o.TeardownGrace = time.Millisecond
	})

	stalled := h.open("alice", clientOptions{window: 64 << 10}).join()
	resume := stalled.stall()
	t.Cleanup(resume)

	for n := uint64(1); n <= 20; n++ {
		h.blast(n, 32<<10)
		h.tick()
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.NoError(t, h.srv.Shutdown(ctx))
}

// TestShutdownWithGraceShortensAlreadyArmedTeardown verifies that ShutdownWithGrace tightens a
// deadline that was already armed under the longer normal-operation TeardownGrace (e.g. a
// superseded session whose writer stalled right before shutdown).
func TestShutdownWithGraceShortensAlreadyArmedTeardown(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *session.Options) {
		o.QueueBytes = 256 << 20
		o.LagLimit = time.Minute
		o.TeardownGrace = 10 * time.Second
	})

	stalled := h.open("alice", clientOptions{window: 64 << 10}).join()
	resume := stalled.stall()
	t.Cleanup(resume)

	for n := uint64(1); n <= 20; n++ {
		h.blast(n, 32<<10)
		h.tick()
	}

	h.open("alice", clientOptions{}).join()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	began := time.Now()

	require.NoError(t, h.srv.ShutdownWithGrace(ctx, 100*time.Millisecond))
	assert.Less(t, time.Since(began), 2*time.Second,
		"ShutdownWithGrace must shorten pre-existing teardown timers instead of waiting for TeardownGrace")
}
