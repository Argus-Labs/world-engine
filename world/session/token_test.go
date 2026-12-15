package session_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/wire"
)

// runs returns how often the Put commands with the given values ran, in the order given.
func (h *harness) runs(values ...int64) []uint32 {
	h.mu.Lock()
	applied, _ := world.GetSingleton[Applied](h.shard)
	h.mu.Unlock()

	out := make([]uint32, 0, len(values))

	for _, value := range values {
		n, _ := applied.Runs.Get(value)
		out = append(out, n)
	}

	return out
}

func (h *harness) putPayload(value int64) []byte {
	h.t.Helper()

	codec, err := wire.CodecFor[Put](h.catalog)
	require.NoError(h.t, err)

	return codec.Append(nil, &Put{Value: value})
}

func requireReply(t *testing.T, c *client, seq uint64, want ...worldv2.ReplyCode) {
	t.Helper()

	var got []worldv2.ReplyCode

	for _, reply := range c.repliesTo(seq) {
		got = append(got, reply.Code)
	}

	require.Equal(t, want, got, "replies to command %d", seq)
}

const (
	codeOK       = worldv2.ReplyCode_REPLY_CODE_OK
	codeRejected = worldv2.ReplyCode_REPLY_CODE_REJECTED
	codeExpired  = worldv2.ReplyCode_REPLY_CODE_EXPIRED
)

// tokenLen is the length of the reconnect tokens the server makes: eight bytes that name the
// history of its journal and four that number the sequence space. A client must not rely on it.
const tokenLen = 12

func TestCanceledSubscriptionDoesNotDisplacePlayerDuringReservation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var reservations uint32

	h := newHarness(t, func(o *session.Options) {
		o.ReserveSpaces = func(from uint32) (uint32, uint32, error) {
			reservations++
			if reservations == 2 {
				// The gateway drops the second request during the disk write.
				cancel()
			}

			return from + reservations - 1, 1, nil
		}
	})
	live := h.open("alice", h.fresh()).join()

	body := enveloped(t, &worldv2.SubscribeRequest{Hello: freshHello(h)})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost,
		worldv2connect.SessionServiceSubscribeProcedure, bytes.NewReader(body))
	request.Header.Set(connectVersion, "1")
	request.Header.Set("Content-Type", connectStreamContent)
	request.Header.Set(session.DevPlayerIDHeader, "alice")

	_, handler := h.srv.Handler()
	handler.ServeHTTP(httptest.NewRecorder(), request)

	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Equal(t, uint64(1), h.srv.Stats().Opened)
	require.Zero(t, h.srv.Stats().Superseded)
	live.put(1, 42)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
	live.awaitTick(h.tick())
	requireReply(t, live, 1, codeOK)
}

func TestLateReconnectDoesNotReplaceANewerStream(t *testing.T) {
	t.Parallel()

	for _, forgotten := range []bool{false, true} {
		name := "retained"
		if forgotten {
			name = "forgotten"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, func(o *session.Options) { o.MaxSessions = 1 })
			first := h.open("alice", h.fresh()).join()
			late, retry := first.again(), first.again()
			require.Equal(t, uint64(1), late.hello.GetReconnectAttempt())
			require.Equal(t, uint64(2), retry.hello.GetReconnectAttempt())

			if forgotten {
				// A new shard can give the retry a different token. The
				// delayed request still carries the one the retry presented.
				h = newHarness(t, func(o *session.Options) { o.MaxSessions = 1 })
			}

			live := h.open("alice", retry).join()
			for _, req := range []clientOptions{late, retry} {
				stale := h.open("alice", req)
				require.False(t, stale.open(), "delayed reconnect became the active stream")
				requireCode(t, connect.CodeAborted, stale.ended())
			}

			require.True(t, live.open())
			live.put(1, 42)
			awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
			live.awaitTick(h.tick())
			requireReply(t, live, 1, codeOK)
			assert.Equal(t, []uint32{1}, h.runs(42))

			// A new client instance may still take over, as can a
			// legacy client that does not number attempts.
			legacy := live.again()
			legacy.hello.ReconnectAttempt = 0
			older := h.open("alice", legacy).join()

			requireCode(t, connect.CodeAborted, live.ended())
			h.open("alice", h.fresh()).join()
			requireCode(t, connect.CodeAborted, older.ended())
		})
	}
}

// TestCommandOlderThanTheWindowIsAnsweredExpired: a command whose number the shard no longer
// remembers does not run and is not dropped in silence: it is answered REPLY_CODE_EXPIRED, on the
// session it came in on, every time it is asked.
func TestCommandOlderThanTheWindowIsAnsweredExpired(t *testing.T) {
	t.Parallel()

	// The narrowest window a server takes, and twelve numbers more than it. A command sent again
	// carries a value no first command has, so that the test sees whether it ran.
	const (
		window = session.MinDedupeWindow
		sent   = window + 12
		again  = 1000
	)

	h := newHarness(t, func(o *session.Options) { o.DedupeWindow, o.CommandRate = window, -1 })
	first := h.open("alice", h.fresh()).join()
	late := h.srv.ReaderOf(world.PlayerIdentity("alice"))

	for seq := uint64(1); seq <= sent; seq++ {
		first.put(seq, int64(seq))
	}

	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == sent })
	first.awaitTick(h.tick())

	// Number 13 is the oldest of the 128 the shard remembers: a repeat, which this session has
	// had its answer to. Number 12 is one older: the shard cannot say whether it ran.
	first.put(13, again)
	first.put(12, again)
	awaitStats(t, h, func(s session.Stats) bool { return s.Duplicate == 1 && s.Stale == 1 })
	first.awaitTick(h.tick())

	requireReply(t, first, 13, codeOK)
	requireReply(t, first, 12, codeOK, codeExpired)

	// Asked again, it is told again: nothing is remembered of a number that old.
	first.put(12, again)
	awaitStats(t, h, func(s session.Stats) bool { return s.Stale == 2 })
	first.awaitTick(h.tick())
	requireReply(t, first, 12, codeOK, codeExpired, codeExpired)

	// One that arrives from a session that has been replaced is not answered: its client is not
	// listening there, and asks again on the session it has now.
	second := h.open("alice", first.again())
	requireCode(t, connect.CodeAborted, first.ended())
	second.join()

	late(5, h.putID, h.putPayload(again))
	awaitStats(t, h, func(s session.Stats) bool { return s.Stale == 3 })
	second.awaitTick(h.tick())
	requireReply(t, second, 5)

	second.put(5, again)
	awaitStats(t, h, func(s session.Stats) bool { return s.Stale == 4 })
	second.awaitTick(h.tick())
	requireReply(t, second, 5, codeExpired)

	assert.Equal(t, []uint32{1, 1, 1, 0}, h.runs(5, 12, 13, again))
	assert.Equal(t, uint64(sent), h.srv.Stats().Admitted)
}

// TestClientThatStartsOverIsServed: a client instance that has just started, an application that
// was restarted or a second device, holds no reconnect token and counts its commands from 1. The
// shard gives it a sequence space of its own: its commands run, and it is never sent what the
// shard remembers of the instance before it.
func TestClientThatStartsOverIsServed(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", h.fresh()).join()
	first.put(1, -1)
	first.put(2, 20)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 2 })
	first.awaitTick(h.tick())
	requireReply(t, first, 1, codeRejected)
	requireReply(t, first, 2, codeOK)

	first.cancel()
	awaitStats(t, h, func(s session.Stats) bool { return s.Closed == 1 })

	second := h.open("alice", h.fresh()).join()

	require.Len(t, first.token(), tokenLen)
	require.Len(t, second.token(), tokenLen)
	assert.NotEqual(t, first.token(), second.token(), "a new instance is told a new token")

	second.put(1, 30)
	second.put(2, 40)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 4 })
	second.awaitTick(h.tick())

	// Its command 1 ran and was accepted: the rejection remembered under the first instance's
	// number 1 is of another sequence space.
	requireReply(t, second, 1, codeOK)
	requireReply(t, second, 2, codeOK)
	assert.Equal(t, []uint32{1, 1, 1}, h.runs(20, 30, 40))

	stats := h.srv.Stats()
	assert.Zero(t, stats.Duplicate)
	assert.Zero(t, stats.Replayed)
	assert.Equal(t, uint64(1), stats.Restarted)
}

// TestCommandsOfAReplacedInstanceNeverReachItsSuccessor: when a new instance takes an identity
// over, nothing of the old instance's sequence space is answered to it. A command of the old
// instance that still waits for a tick is dropped, and so is one that arrives afterwards: either
// would be answered under a number the new instance uses for a command of its own.
func TestCommandsOfAReplacedInstanceNeverReachItsSuccessor(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", h.fresh()).join()
	late := h.srv.ReaderOf(world.PlayerIdentity("alice"))

	// Taken by the shard and waiting for a tick, as on a shard that is paused.
	first.put(1, 7)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })

	second := h.open("alice", h.fresh())

	requireCode(t, connect.CodeAborted, first.ended())
	second.join()

	stats := h.srv.Stats()
	assert.Equal(t, uint64(1), stats.Restarted)
	assert.Equal(t, uint64(1), stats.Orphaned, "the command that waited for a tick")

	late(2, h.putID, h.putPayload(8))
	awaitStats(t, h, func(s session.Stats) bool { return s.Orphaned == 2 })

	second.put(1, 9)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 2 })
	second.awaitTick(h.tick())
	second.awaitTick(h.tick())

	requireReply(t, second, 1, codeOK)
	requireReply(t, second, 2)
	assert.Equal(t, []uint32{0, 0, 1}, h.runs(7, 8, 9))
}

// TestReconnectIntoTheSameSequenceSpace: a client that comes back with the token it was told goes
// on in its sequence space, whether its old stream had ended or is ended by the new one. The
// command it sends again runs once, and its reply is the one the shard remembers.
func TestReconnectIntoTheSameSequenceSpace(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", h.fresh()).join()
	first.put(1, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
	first.awaitTick(h.tick())
	requireReply(t, first, 1, codeOK)

	// Command 2 runs when its client has gone.
	first.put(2, 6)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 2 })
	first.cancel()
	awaitStats(t, h, func(s session.Stats) bool { return s.Closed == 1 })
	h.tick()

	second := h.open("alice", first.again()).join()
	assert.Equal(t, first.token(), second.token(), "the same sequence space")

	second.put(2, 6)
	second.put(3, 7)
	awaitStats(t, h, func(s session.Stats) bool { return s.Replayed == 1 && s.Admitted == 3 })
	second.awaitTick(h.tick())
	requireReply(t, second, 2, codeOK)
	requireReply(t, second, 3, codeOK)

	// The same instance opens another session while this one is open: the shard ends the older
	// one, and the sequence space goes on.
	third := h.open("alice", second.again())
	requireCode(t, connect.CodeAborted, second.ended())
	third.join()
	assert.Equal(t, first.token(), third.token())

	third.put(3, 7)
	awaitStats(t, h, func(s session.Stats) bool { return s.Replayed == 2 })
	third.awaitTick(h.tick())
	requireReply(t, third, 3, codeOK)

	assert.Equal(t, []uint32{1, 1, 1}, h.runs(5, 6, 7))

	stats := h.srv.Stats()
	assert.Zero(t, stats.Restarted)
	assert.Zero(t, stats.Orphaned)
}

// TestReconnectWithATokenTheShardNoLongerHolds: a client is told a new token, and so that the
// commands it has no reply to are lost and its numbers start over, when another instance took its
// identity over meanwhile, and when the shard has forgotten the identity.
func TestReconnectWithATokenTheShardNoLongerHolds(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *session.Options) { o.Retention = time.Millisecond })

	first := h.open("alice", h.fresh()).join()
	first.put(1, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
	first.awaitTick(h.tick())

	// Another instance takes the identity over, and the first one comes back.
	other := h.open("alice", h.fresh())

	requireCode(t, connect.CodeAborted, first.ended())
	other.join()

	back := h.open("alice", first.again())

	requireCode(t, connect.CodeAborted, other.ended())
	back.join()

	assert.NotEqual(t, first.token(), other.token())
	assert.NotEqual(t, first.token(), back.token(), "the space the first instance counted in is gone")
	assert.NotEqual(t, other.token(), back.token())

	// Its number 1 is a new command now, not a repeat of the one that ran.
	back.put(1, 6)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 2 })
	back.awaitTick(h.tick())
	requireReply(t, back, 1, codeOK)

	// The identity has no session for longer than the shard remembers one.
	back.cancel()
	awaitStats(t, h, func(s session.Stats) bool { return s.Closed == 3 })

	for range 600 {
		h.poll()
	}

	forgotten := h.open("alice", back.again()).join()
	assert.NotEqual(t, back.token(), forgotten.token(), "the shard forgot the identity's sequence space")

	forgotten.put(1, 7)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 3 })
	forgotten.awaitTick(h.tick())
	requireReply(t, forgotten, 1, codeOK)

	assert.Equal(t, []uint32{1, 1, 1}, h.runs(5, 6, 7))
	assert.Zero(t, h.srv.Stats().Duplicate)
}

// TestSweepKeepsAnIdentityWhoseSessionIsOnItsWay: a client that was told its sequence space is
// still there is never served from a memory that has gone since. The session of this test opens,
// sends a command again and ends between a poll's taking the inbox and its sweep, when its
// identity had been idle for longer than the shard remembers one: the registry no longer has the
// session, and the tick loop has yet to hear of it. The sweep must leave the identity alone, or
// the command, which ran once, runs again.
func TestSweepKeepsAnIdentityWhoseSessionIsOnItsWay(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *session.Options) { o.Retention = time.Minute })

	first := h.open("alice", h.fresh()).join()
	first.put(1, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
	first.awaitTick(h.tick())
	requireReply(t, first, 1, codeOK)

	first.cancel()
	awaitStats(t, h, func(s session.Stats) bool { return s.Closed == 1 })

	// Idle for far longer than the retention. From here on the test does not poll: what arrives
	// stays in the inbox.
	h.mu.Lock()
	h.srv.Poll()
	h.srv.Age(1 << 30)
	h.mu.Unlock()

	second := h.open("alice", first.again())
	late := h.srv.ReaderOf(world.PlayerIdentity("alice"))

	assert.Equal(t, first.token(), second.token(), "the handler found the token: the client is told to go on")

	second.put(1, 5)
	require.Eventually(t, func() bool { return h.srv.Waiting() == 2 }, 10*time.Second, time.Millisecond,
		"the opening and the command are in the inbox")

	second.cancel()
	require.Eventually(t, func() bool { return h.srv.Sessions() == 0 && h.srv.Waiting() == 3 },
		10*time.Second, time.Millisecond, "the session left the registry")

	h.mu.Lock()
	h.srv.Sweep()
	h.mu.Unlock()

	senders, tokens := h.srv.Remembered()
	assert.Equal(t, 1, senders, "the memory of the identity")
	assert.Equal(t, 1, tokens, "and the token that names it")

	h.tick()

	stats := h.srv.Stats()
	assert.Equal(t, uint64(1), stats.Admitted, "the command ran once, on the first session")
	assert.Equal(t, uint64(1), stats.Duplicate)
	assert.Equal(t, []uint32{1}, h.runs(5))

	// Nothing is on its way now, and the identity is still as idle: the next sweep forgets it, and
	// a command of the session that arrives after that is dropped, not run.
	h.mu.Lock()
	h.srv.Sweep()
	h.mu.Unlock()

	senders, tokens = h.srv.Remembered()
	assert.Zero(t, senders)
	assert.Zero(t, tokens)

	late(1, h.putID, h.putPayload(5))
	h.tick()

	stats = h.srv.Stats()
	assert.Equal(t, uint64(1), stats.Admitted)
	assert.Equal(t, uint64(1), stats.Orphaned)
	assert.Equal(t, []uint32{1}, h.runs(5))

	senders, _ = h.srv.Remembered()
	assert.Zero(t, senders, "a command makes no sender: only an opening does")
}

// TestTokenNamesItsSpaceWhateverTheStreamEpoch: a token names a sequence space of one history of
// the shard, and the stream epoch a client names beside it has no say: a client that names the
// space its identity has goes on in it, and its numbers are the ones the shard remembers.
func TestTokenNamesItsSpaceWhateverTheStreamEpoch(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", h.fresh()).join()
	first.put(1, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
	first.awaitTick(h.tick())

	opts := first.again()
	opts.hello.StreamEpoch++

	second := h.open("alice", opts)

	requireCode(t, connect.CodeAborted, first.ended())
	second.join()
	assert.Equal(t, first.token(), second.token())

	second.put(1, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Duplicate == 1 })
	second.awaitTick(h.tick())

	requireReply(t, second, 1, codeOK)
	assert.Equal(t, []uint32{1}, h.runs(5))
}

// TestShardRestartStartsEverySequenceSpaceOver: a shard that starts again has another stream
// epoch and remembers nothing. A client that comes back with the epoch and the token of the shard
// before it is told the new epoch and a new token, and its numbers start over.
func TestShardRestartStartsEverySequenceSpaceOver(t *testing.T) {
	t.Parallel()

	before := newHarness(t, nil)

	first := before.open("alice", before.fresh()).join()
	first.put(1, 5)
	awaitStats(t, before, func(s session.Stats) bool { return s.Admitted == 1 })
	first.awaitTick(before.tick())
	requireReply(t, first, 1, codeOK)

	after := newHarness(t, func(o *session.Options) { o.StreamEpoch = 78 })

	second := after.open("alice", first.again()).join()

	second.with(func() {
		epoch, ok := second.mirror.StreamEpoch()
		assert.True(t, ok)
		assert.Equal(t, uint64(78), epoch)
	})
	assert.NotEqual(t, first.token(), second.token())

	second.put(1, 6)
	awaitStats(t, after, func(s session.Stats) bool { return s.Admitted == 1 })
	second.awaitTick(after.tick())
	requireReply(t, second, 1, codeOK)
	assert.Equal(t, []uint32{0, 1}, after.runs(5, 6))
}

// TestSendNamesItsSequenceSpace: the unary Send finds the caller's session by its identity alone.
// A client that says which sequence space its commands are counted in is refused once another
// instance of its identity has the session, so that its numbers never land in that instance's
// space; a request that names no space is taken for the session there is.
func TestSendNamesItsSequenceSpace(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.tick()

	httpClient := &http.Client{Transport: h2cTransport(t, 0)}
	service := worldv2connect.NewSessionServiceClient(httpClient, h.http.URL, connect.WithGRPC())

	subscribe := connect.NewRequest(&worldv2.SubscribeRequest{Hello: h.fresh().hello})
	subscribe.Header().Set(session.DevPlayerIDHeader, "carol")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stream, err := service.Subscribe(ctx, subscribe)
	require.NoError(t, err)

	messages := make(chan *worldv2.ServerMessage, 64)

	go func() {
		defer close(messages)

		for stream.Receive() {
			messages <- stream.Msg()
		}
	}()

	mine := nextMessage(t, messages).GetHello().GetReconnectToken()
	require.Len(t, mine, tokenLen)

	send := func(token []byte, seq uint64, value int64) error {
		req := connect.NewRequest(&worldv2.SendRequest{
			Commands:       []*worldv2.Command{{Seq: seq, TypeId: h.putID, Payload: h.putPayload(value)}},
			ReconnectToken: token,
		})
		req.Header().Set(session.DevPlayerIDHeader, "carol")

		_, err := service.Send(t.Context(), req)

		return err
	}

	// Its own session: taken.
	require.NoError(t, send(mine, 1, 3))
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
	h.tick()

	// Another instance of the identity takes the session over.
	other := h.open("carol", h.fresh()).join()

	err = send(mine, 2, 4)
	requireCode(t, connect.CodeFailedPrecondition, err)
	require.ErrorContains(t, err, "another instance")

	// With the token of the session there is, and with none, the commands are that session's.
	require.NoError(t, send(other.token(), 1, 5))
	require.NoError(t, send(nil, 2, 6))
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 3 })
	other.awaitTick(h.tick())

	requireReply(t, other, 1, codeOK)
	requireReply(t, other, 2, codeOK)
	assert.Equal(t, []uint32{1, 0, 1, 1}, h.runs(3, 4, 5, 6))
}

func TestSweepForgetsFailedAttachment(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	_, err := h.builder.Connect(world.PlayerIdentity("bob"), nil)
	require.NoError(t, err)

	// The new tick has not been handed to the builder. The next opening
	// will fail before the session attaches to the builder, so there is nothing to detach.
	_, err = h.shard.Tick()
	require.NoError(t, err)

	c := h.open("alice", h.fresh())
	h.poll()
	require.Error(t, c.ended())
	awaitStats(t, h, func(s session.Stats) bool { return s.Closed == 1 })

	senders, tokens := h.srv.Remembered()
	require.Equal(t, 1, senders)
	require.Equal(t, 1, tokens)

	h.poll()
	h.srv.Age(1 << 30)
	h.srv.Sweep()
	senders, tokens = h.srv.Remembered()
	assert.Zero(t, senders)
	assert.Zero(t, tokens)
}
