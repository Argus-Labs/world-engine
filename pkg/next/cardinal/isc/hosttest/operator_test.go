package hosttest_test

import (
	"context"
	"testing"
	"time"

	rpc "connectrpc.com/connect"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// operatorToken is the management token of the shards of TestAnOperatorResolvesParkedDestinations.
const operatorToken = "a-long-random-operator-token"

// limitInbox sets the largest message the broker stores in a shard's inbox stream: 0 for none. A
// smaller limit than the messages a shard posts there makes the broker refuse them for good. The
// shard's own link sets its stream's configuration again at the start of every reader session,
// which undoes the limit: a test limits the inbox of a shard that is not running.
func (w *world) limitInbox(s *shard, bytes int32) {
	w.t.Helper()

	name := inboxStream(s.game.address())

	ctx, cancel := context.WithTimeout(w.t.Context(), 10*time.Second)
	defer cancel()

	stream, err := w.js.Stream(ctx, name)
	require.NoError(w.t, err)

	info, err := stream.Info(ctx)
	require.NoError(w.t, err)

	config := info.Config

	config.MaxMsgSize = -1
	if bytes > 0 {
		config.MaxMsgSize = bytes
	}

	_, err = w.js.UpdateStream(ctx, config)
	require.NoError(w.t, err)
}

// deadLetters returns the dead letters in a shard's own dead-letter stream, in order.
func (w *world) deadLetters(s *shard) []*jetstream.RawStreamMsg {
	w.t.Helper()

	ctx, cancel := context.WithTimeout(w.t.Context(), 10*time.Second)
	defer cancel()

	stream, err := w.js.Stream(ctx, deadStream(s.game.address()))
	require.NoError(w.t, err)

	info, err := stream.Info(ctx)
	require.NoError(w.t, err)

	var out []*jetstream.RawStreamMsg

	for seq := info.State.FirstSeq; info.State.Msgs > 0 && seq <= info.State.LastSeq; seq++ {
		msg, err := stream.GetMsg(ctx, seq)
		require.NoError(w.t, err)

		out = append(out, msg)
	}

	return out
}

// operator is a client of a shard's link service, on its management listener, with the token.
type operator struct {
	t    *testing.T
	to   string
	link cardinalv2connect.LinkServiceClient
}

func newOperator(t *testing.T, s *shard, to *shard, opts ...rpc.ClientOption) *operator {
	t.Helper()

	s.mu.Lock()
	url := s.management
	s.mu.Unlock()

	require.NotEmpty(t, url, "the shard did not log its management address")

	httpClient, closeIdle := transport.NewH2CClient()
	t.Cleanup(closeIdle)

	return &operator{
		t: t, to: string(to.game.address()),
		link: cardinalv2connect.NewLinkServiceClient(httpClient, url, opts...),
	}
}

// parked returns what the shard lists as parked.
func (o *operator) parked() []*cardinalv2.ParkedDestination {
	o.t.Helper()

	got, err := o.link.Parked(o.t.Context(), rpc.NewRequest(&cardinalv2.ParkedRequest{}))
	require.NoError(o.t, err)

	return got.Msg.GetDestinations()
}

// waiting reports whether the destination is parked.
func (o *operator) waiting() bool {
	o.t.Helper()

	for _, p := range o.parked() {
		if p.GetAddress() == o.to {
			return true
		}
	}

	return false
}

// TestAnOperatorResolvesParkedDestinations runs two shard processes with a management token and
// makes the broker refuse, for good, every message east posts to west: west's inbox stream is
// told to store nothing so large, while west is stopped. East's link parks the destination, and
// an operator, through the link service on east's management listener:
//
//   - is refused without the token;
//   - finds west parked, with the broker's reason, the refused message and what waits behind it;
//   - once the stream takes the messages again, retries: they go, in order, and west applies
//     every one exactly once;
//   - after the stream refuses them again, drops them one by one: each is a dead letter in
//     east's own dead-letter stream, without its body, east's outbox empties, and west applies
//     none of them.
//
// Then both shards stop cleanly, and east's journal replays (review F12).
func TestAnOperatorResolvesParkedDestinations(t *testing.T) {
	w := newWorld(t, worldOptions{env: []string{"CARDINAL_MANAGEMENT_TOKEN=" + operatorToken}})

	for _, s := range w.shards() {
		w.start(s)
	}

	// West's link makes its inbox stream, on a goroutine of its own; then west stops, so that
	// nothing undoes a limit on it.
	w.await("west's inbox stream", func() bool {
		_, ok := w.stream(inboxStream(w.west.game.address()))

		return ok
	})
	w.stop(w.west)

	anonymous := newOperator(t, w.east, w.west)
	op := newOperator(t, w.east, w.west, rpc.WithInterceptors(rpc.UnaryInterceptorFunc(
		func(next rpc.UnaryFunc) rpc.UnaryFunc {
			return func(ctx context.Context, req rpc.AnyRequest) (rpc.AnyResponse, error) {
				req.Header().Set("Authorization", "Bearer "+operatorToken)

				return next(ctx, req)
			}
		})))

	_, err := anonymous.link.Parked(t.Context(), rpc.NewRequest(&cardinalv2.ParkedRequest{}))
	require.Equal(t, rpc.CodeUnauthenticated, rpc.CodeOf(err), "%v", err)
	require.Empty(t, op.parked())

	// The broker refuses everything east posts to west: the first letter parks the destination,
	// and the ones after it wait.
	w.limitInbox(w.west, 16)
	w.setRate(w.east, 1, 1)
	w.await("east to park west", op.waiting)
	w.await("letters to wait behind the refused one", func() bool { return w.east.status().Outbox >= 5 })
	w.setRate(w.east, 0, 0)

	parked := op.parked()
	require.Len(t, parked, 1)
	require.Equal(t, op.to, parked[0].GetAddress())
	require.Contains(t, parked[0].GetReason(), "maximum")
	require.Positive(t, parked[0].GetTick())
	require.Positive(t, parked[0].GetMessages())
	require.Positive(t, parked[0].GetBytes())
	require.Positive(t, parked[0].GetParkedAtUnixNano())

	state, ok := w.stream(inboxStream(w.west.game.address()))
	require.True(t, ok)
	require.Zero(t, state.Msgs, "a letter went past the refused one")

	// Retry, once the broker takes the letters: all of them go, in order.
	w.limitInbox(w.west, 0)
	w.start(w.west)

	_, err = anonymous.link.Retry(t.Context(), rpc.NewRequest(&cardinalv2.RetryRequest{Address: op.to}))
	require.Equal(t, rpc.CodeUnauthenticated, rpc.CodeOf(err), "%v", err)

	_, err = op.link.Retry(t.Context(), rpc.NewRequest(&cardinalv2.RetryRequest{Address: op.to}))
	require.NoError(t, err)

	w.await("west to apply every letter east posted", func() bool { return matched(w.east, w.west) })
	require.Empty(t, op.parked())

	_, err = op.link.Retry(t.Context(), rpc.NewRequest(&cardinalv2.RetryRequest{Address: op.to}))
	require.Equal(t, rpc.CodeNotFound, rpc.CodeOf(err), "%v", err)

	sent := w.east.status().Ledger.Sent
	got := w.west.status().Ledger.got(w.east.game.address(), w.east.game.life)

	// Drop, while the broker refuses them again: each letter is a dead letter of east's, and west
	// sees none of them.
	w.stop(w.west)
	w.limitInbox(w.west, 16)
	w.setRate(w.east, 1, 1)
	w.await("east to park west again", op.waiting)
	w.setRate(w.east, 0, 0)

	posted := w.east.status().Ledger.Sent.Count - sent.Count
	require.Positive(t, posted)

	dropped := uint64(0)

	w.await("an operator to drop every letter that waits", func() bool {
		if w.east.status().Outbox == 0 && !op.waiting() {
			return true
		}

		if op.waiting() {
			_, err := op.link.Drop(t.Context(), rpc.NewRequest(&cardinalv2.DropRequest{Address: op.to}))
			if err == nil {
				dropped++
			}
		}

		return false
	})

	require.Equal(t, posted, dropped)
	require.Equal(t, posted, w.east.status().Link.Dropped)

	state, ok = w.stream(inboxStream(w.west.game.address()))
	require.True(t, ok)
	require.Zero(t, state.Msgs, "a dropped letter reached west's inbox")

	dead := w.deadLetters(w.east)
	require.Len(t, dead, int(posted))

	for _, msg := range dead {
		require.Equal(t, string(isc.DeadRejected), msg.Header.Get(isc.HeaderDeadReason))
		require.Contains(t, msg.Header.Get(isc.HeaderDeadDetail), "dropped by an operator")
		require.Empty(t, msg.Data)
	}

	// West comes back to nothing of them.
	w.limitInbox(w.west, 0)
	w.start(w.west)
	require.Equal(t, got, w.west.status().Ledger.got(w.east.game.address(), w.east.game.life),
		"west applied a dropped letter")

	for _, s := range w.shards() {
		w.stop(s)
	}

	t.Logf("retried %d letters, dropped %d; %s", sent.Count, dropped, w.replay(w.east))
}
