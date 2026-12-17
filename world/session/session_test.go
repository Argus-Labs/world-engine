package session_test

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// TestSessionHandshakeBaselineAndFrames: a session gets a hello, a baseline taken at a tick
// boundary and then one frame per tick; a command's reply travels in the frame of the tick that
// ran it, to its sender alone, with the command's effects.
func TestSessionHandshakeBaselineAndFrames(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.tick()
	h.tick()

	alice := h.open("alice", clientOptions{}).join()
	bob := h.open("bob", clientOptions{}).join()

	alice.with(func() {
		epoch, ok := alice.mirror.StreamEpoch()
		require.True(t, ok)
		assert.Equal(t, uint64(77), epoch)
		assert.Equal(t, uint32(testTickRate), alice.mirror.TickRate())
	})

	alice.put(1, 42)
	alice.put(2, -1)

	var ran world.TickNum

	require.Eventually(t, func() bool {
		ran = h.tick()

		return len(alice.repliesTo(2)) == 1
	}, 10*time.Second, time.Millisecond)

	alice.awaitTick(ran)
	bob.awaitTick(ran)

	ok := alice.repliesTo(1)
	require.Len(t, ok, 1)
	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_OK, ok[0].Code)

	rejected := alice.repliesTo(2)
	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_REJECTED, rejected[0].Code)
	assert.Equal(t, "negative", rejected[0].Message)

	alice.with(func() {
		assert.Zero(t, alice.mirror.Gaps(), "a session gets a frame for every tick")

		clock, _ := worldsync.GetSingleton[Clock](alice.mirror)
		assert.Equal(t, uint64(alice.mirror.Tick()), clock.Ticks)

		applied, _ := worldsync.GetSingleton[Applied](alice.mirror)
		runs, _ := applied.Runs.Get(42)
		assert.Equal(t, uint32(1), runs)
		assert.Equal(t, 1, worldsync.Len[Note](alice.mirror), "the owner sees its own row")
	})

	bob.with(func() {
		assert.Empty(t, bob.replies, "a reply goes to its sender only")
		assert.Zero(t, worldsync.Len[Note](bob.mirror), "an Owner row goes to its owner only")
	})
}

// TestSessionRefusesAnotherProtocolEpoch: a client generated from another protocol epoch is told
// UPDATE_REQUIRED and its stream ends.
func TestSessionRefusesAnotherProtocolEpoch(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	old := h.catalog.Epoch() + 1

	c := h.open("alice", clientOptions{epoch: &old})
	require.ErrorIs(t, c.ended(), worldsync.ErrRefused)
	assert.Equal(t, uint64(1), h.srv.Stats().Refused)
	assert.Zero(t, h.srv.Sessions())
}

// TestSessionNeedsAnIdentity: a request the authenticator refuses opens no session.
func TestSessionNeedsAnIdentity(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	requireCode(t, connect.CodeUnauthenticated, h.openError("", clientOptions{}))
	assert.Zero(t, h.srv.Stats().Opened)
}

// TestSessionReplacementSupersedesOldStream: one live session per identity. The newest wins and
// the older stream ends with a status the client can tell from an error.
func TestSessionReplacementSupersedesOldStream(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", clientOptions{}).join()
	second := h.open("alice", clientOptions{}).join()

	err := first.ended()
	requireCode(t, connect.CodeAborted, err)
	require.ErrorContains(t, err, "superseded")

	second.awaitTick(h.tick())
	assert.True(t, second.open())
	assert.Equal(t, 1, h.srv.Sessions())

	// The replies of the identity follow it to the session it has now.
	second.put(1, 7)
	require.Eventually(t, func() bool {
		h.tick()

		return len(second.repliesTo(1)) == 1
	}, 10*time.Second, time.Millisecond)
}

// TestSessionRapidSequentialReplacement: every replacement ends the stream before it, and the
// last one is served.
func TestSessionRapidSequentialReplacement(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	streams := make([]*client, 0, 10)
	for range 10 {
		streams = append(streams, h.open("alice", clientOptions{}))
	}

	last := streams[len(streams)-1].join()

	for _, old := range streams[:len(streams)-1] {
		requireCode(t, connect.CodeAborted, old.ended())
	}

	last.awaitTick(h.tick())
	assert.True(t, last.open())
	assert.Equal(t, 1, h.srv.Sessions())
}

// TestSessionConcurrentReplacementLeavesOneStream: sessions of one identity opened at the same
// time leave exactly one.
func TestSessionConcurrentReplacementLeavesOneStream(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	const racers = 12

	streams := make([]*client, racers)

	var wg sync.WaitGroup

	for i := range streams {
		wg.Go(func() { streams[i] = h.open("alice", clientOptions{}) })
	}

	wg.Wait()

	require.Eventually(t, func() bool {
		h.tick()

		open := 0

		for _, c := range streams {
			if c.open() {
				open++
			}
		}

		return open == 1 && h.srv.Stats().Superseded == racers-1
	}, 10*time.Second, time.Millisecond)

	var survivor *client

	for _, c := range streams {
		if c.open() {
			survivor = c

			continue
		}

		requireCode(t, connect.CodeAborted, c.ended())
	}

	survivor.awaitTick(h.tick())
	assert.Equal(t, 1, h.srv.Sessions())
}

// TestSessionSupersedeNeverDeliversDuplicateReplies: black-box regression test for the supersede
// ordering fix (c086742f8). Rapidly replacing live sessions while commands are continuously ticked
// must never deliver a command's reply to both the superseded stream and its replacement.
func TestSessionSupersedeNeverDeliversDuplicateReplies(t *testing.T) {
	h := newHarness(t, func(o *session.Options) {
		o.CommandRate = -1
		o.CommandBurst = 1 << 20
		o.MaxPending = 1 << 20
		o.QueueBytes = 64 << 20
		o.LagLimit = time.Minute
		o.GoodbyeWait = -1
	})

	codec, err := wire.CodecFor[Put](h.catalog)
	require.NoError(t, err)

	payload := codec.Append(nil, &Put{Value: 1})

	// Run a tight tick loop concurrently so Poll/Tick/Publish continually race register().
	stopBG := make(chan struct{})
	ticksDone := make(chan error, 1)

	procs := runtime.GOMAXPROCS(0)

	go func() {
		for {
			select {
			case <-stopBG:
				ticksDone <- nil

				return
			default:
				if _, tickErr := h.tickErr(); tickErr != nil {
					ticksDone <- tickErr

					return
				}

				if procs == 1 {
					time.Sleep(100 * time.Microsecond)
				}
			}
		}
	}()

	// Contend on the server's registry mutex via its public Sessions() method so s.mu stays
	// contended and starvation handoff parks register() right after s.mu.Unlock(). On a single
	// processor s.mu cannot contend in parallel and spin contenders burn full preemption slices,
	// so skip them when GOMAXPROCS == 1 and scale contenders to GOMAXPROCS otherwise.
	var contenders sync.WaitGroup

	if procs > 1 {
		for range min(max(procs-1, 1), 16) {
			contenders.Go(func() {
				for i := 0; ; i++ {
					select {
					case <-stopBG:
						return
					default:
						_ = h.srv.Sessions()

						if procs <= 4 && i&63 == 0 {
							runtime.Gosched()
						}
					}
				}
			})
		}
	}

	stopAll := func() {
		select {
		case <-stopBG:
		default:
			close(stopBG)
		}

		contenders.Wait()
	}

	t.Cleanup(func() {
		stopAll()

		select {
		case <-ticksDone:
		default:
		}
	})

	const (
		players      = 6
		replacements = 400
	)

	var (
		wg        sync.WaitGroup
		stopEarly atomic.Bool
		errMu     sync.Mutex
		workerErr error
	)

	for p := range players {
		wg.Go(func() {
			if runErr := runSupersedePlayer(t, h, p, replacements, payload, &stopEarly); runErr != nil {
				errMu.Lock()
				if workerErr == nil {
					workerErr = runErr
				}
				errMu.Unlock()

				stopEarly.Store(true)
			}
		})
	}

	wg.Wait()
	stopAll()
	require.NoError(t, <-ticksDone)
	require.NoError(t, workerErr)
}

func waitSupersedeCond(cond func() bool) bool {
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}

		time.Sleep(100 * time.Microsecond)
	}

	return true
}

func openSupersedeStream(h *harness, player string, opts clientOptions) (*client, error) {
	c, err := h.tryOpen(player, opts)
	if err != nil {
		return nil, err
	}

	if !waitSupersedeCond(func() bool {
		var got bool

		c.with(func() { got = c.applied > 0 || c.err != nil })

		return got
	}) {
		return nil, fmt.Errorf("stream %s got no hello", c.id)
	}

	return c, nil
}

func runSupersedePlayer(
	t *testing.T, h *harness, p, replacements int, payload []byte, stopEarly *atomic.Bool,
) error {
	t.Helper()

	player := fmt.Sprintf("supersede-%d", p)
	// Alternate across two HTTP/2 connections so the superseded stream's writer and the
	// replacement handshake do not serialize on a single serverConn.
	httpClients := [2]*http.Client{
		{Transport: h2cTransport(t, 0)},
		{Transport: h2cTransport(t, 0)},
	}

	cur, err := openSupersedeStream(h, player, clientOptions{via: httpClients[0]})
	if err != nil {
		return err
	}

	if !waitSupersedeCond(cur.ready) {
		return fmt.Errorf("player %d initial stream never became ready", p)
	}

	seen := make(map[uint64]int)

	var seq uint64

	for r := 0; r < replacements && !stopEarly.Load(); r++ {
		next, stepErr := runSupersedeStep(h, player, p, r, cur, httpClients[(r+1)%2], payload, &seq, seen)
		if stepErr != nil {
			return stepErr
		}

		cur = next
	}

	if stopEarly.Load() {
		return nil
	}

	// Send a final sentinel command on the surviving stream and verify its reply arrives.
	seq++

	finalSeq := seq
	if sendErr := cur.sess.Send(finalSeq, h.putID, payload); sendErr != nil {
		return fmt.Errorf("player %d final send failed: %w", p, sendErr)
	}

	if !waitSupersedeCond(func() bool { return len(cur.repliesTo(finalSeq)) == 1 }) {
		return fmt.Errorf("player %d never received final reply", p)
	}

	var dupeErr error

	cur.with(func() {
		for s, replies := range cur.replies {
			seen[s] += len(replies)
			if seen[s] > 1 && dupeErr == nil {
				dupeErr = fmt.Errorf("player %d final seq %d delivered %d times", p, s, seen[s])
			}
		}
	})

	if dupeErr != nil {
		return dupeErr
	}

	if len(seen) == 0 {
		return fmt.Errorf("player %d observed no command replies", p)
	}

	return nil
}

func runSupersedeStep(
	h *harness, player string, p, round int, old *client, via *http.Client,
	payload []byte, seq *uint64, seen map[uint64]int,
) (*client, error) {
	// Put a command on the wire before opening next and keep a light trickle going so the tick
	// that attaches next stays fast while carrying replies for this player.
	*seq++
	_ = old.sess.Send(*seq, h.putID, payload)

	stopSend := make(chan struct{})
	sendDone := make(chan struct{})

	go func() {
		defer close(sendDone)

		for {
			select {
			case <-stopSend:
				return
			default:
			}

			*seq++
			if err := old.sess.Send(*seq, h.putID, payload); err != nil {
				return
			}

			time.Sleep(150 * time.Microsecond)
		}
	}()

	opts := old.again()
	opts.via = via

	next, err := openSupersedeStream(h, player, opts)
	if err != nil {
		close(stopSend)
		<-sendDone

		return nil, err
	}

	// Let next receive at least its baseline and one tick frame before closing or superseding it,
	// so a frame published to both old and next is observed on both.
	if !waitSupersedeCond(func() bool {
		var applied int

		next.with(func() { applied = next.applied })

		return applied >= 3 || !next.open()
	}) {
		close(stopSend)
		<-sendDone

		return nil, fmt.Errorf("player %d round %d replacement never received frame", p, round)
	}

	close(stopSend)
	<-sendDone
	<-old.done

	if code := connect.CodeOf(old.ended()); code != connect.CodeAborted {
		return nil, fmt.Errorf("player %d round %d superseded stream ended with %v, want aborted", p, round, code)
	}

	var dupeErr error

	old.with(func() {
		for s, replies := range old.replies {
			seen[s] += len(replies)
			if seen[s] > 1 && dupeErr == nil {
				dupeErr = fmt.Errorf("player %d round %d seq %d delivered %d times", p, round, s, seen[s])
			}
		}
	})

	// Also check whether next already received any seq that old received.
	next.with(func() {
		for s, replies := range next.replies {
			if seen[s]+len(replies) > 1 && dupeErr == nil {
				dupeErr = fmt.Errorf("player %d round %d seq %d delivered to both old and next", p, round, s)
			}
		}
	})

	if dupeErr != nil {
		return nil, dupeErr
	}

	return next, nil
}

// TestCommandRunsOnceAcrossReconnects: a sequence number runs at most once, whatever the client
// repeats, and a client that repeats a command after a reconnect is given the reply it missed.
func TestCommandRunsOnceAcrossReconnects(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	first := h.open("alice", h.fresh()).join()

	// Twice in one tick: one runs.
	first.put(1, 5)
	first.put(1, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 && s.Duplicate == 1 })
	first.awaitTick(h.tick())
	require.Len(t, first.repliesTo(1), 1)

	// Again on the session that already has the reply: nothing runs and nothing is sent.
	first.put(1, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Duplicate == 2 })
	first.awaitTick(h.tick())
	require.Len(t, first.repliesTo(1), 1)

	// A new session never saw that reply: repeating the command gets it, from memory.
	second := h.open("alice", first.again()).join()
	second.put(1, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Replayed == 1 })
	second.awaitTick(h.tick())

	replayed := second.repliesTo(1)
	require.Len(t, replayed, 1)
	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_OK, replayed[0].Code)

	// A command whose session ends before its tick still runs, once. Its reply reaches the next
	// session when that one asks.
	second.put(2, 6)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 2 })
	second.cancel()
	awaitStats(t, h, func(s session.Stats) bool { return s.Closed == 2 })
	h.tick()

	third := h.open("alice", second.again()).join()
	third.put(2, 6)
	awaitStats(t, h, func(s session.Stats) bool { return s.Replayed == 2 })
	third.awaitTick(h.tick())
	require.Len(t, third.repliesTo(2), 1)

	h.mu.Lock()
	applied, _ := world.GetSingleton[Applied](h.shard)
	h.mu.Unlock()

	for _, value := range []int64{5, 6} {
		runs, _ := applied.Runs.Get(value)
		assert.Equal(t, uint32(1), runs, "command with value %d", value)
	}
}

// TestRepeatFromASessionThatWasReplaced: a repeated command is answered from memory only on the
// session it came in on. A session's reader asks whether its session has ended and then puts the
// command in the inbox, and the session that replaces its own can register in between: a command
// of the old session then reaches the tick loop after the new session has. It says nothing about
// what the new session's client holds. That client either had the reply on the old session, or
// repeats the command itself and is answered then, once.
func TestRepeatFromASessionThatWasReplaced(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	codec, err := wire.CodecFor[Put](h.catalog)
	require.NoError(t, err)

	// The first session's client has its reply to command 1.
	first := h.open("alice", h.fresh()).join()
	late := h.srv.ReaderOf(world.PlayerIdentity("alice"))

	first.put(1, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
	first.awaitTick(h.tick())
	require.Len(t, first.repliesTo(1), 1)

	// Command 2 runs when its session's client has gone: nobody has its reply.
	first.put(2, 6)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 2 })
	first.cancel()
	awaitStats(t, h, func(s session.Stats) bool { return s.Closed == 1 })
	h.tick()

	second := h.open("alice", first.again()).join()

	// Both arrive again from the first session's reader, now that the second session is the
	// identity's. Neither is answered there.
	late(1, h.putID, codec.Append(nil, &Put{Value: 5}))
	late(2, h.putID, codec.Append(nil, &Put{Value: 6}))
	awaitStats(t, h, func(s session.Stats) bool { return s.Duplicate == 2 })
	second.awaitTick(h.tick())

	assert.Empty(t, second.repliesTo(1), "the client had this reply on its first session")
	assert.Empty(t, second.repliesTo(2), "the client of the second session did not ask")

	// The client repeats command 2 itself, twice over, and is answered once.
	second.put(2, 6)
	second.put(2, 6)
	awaitStats(t, h, func(s session.Stats) bool { return s.Duplicate == 4 })
	second.awaitTick(h.tick())
	second.awaitTick(h.tick())

	assert.Len(t, second.repliesTo(2), 1)
	assert.Empty(t, second.repliesTo(1))
	assert.Equal(t, uint64(1), h.srv.Stats().Replayed)

	h.mu.Lock()
	applied, _ := world.GetSingleton[Applied](h.shard)
	h.mu.Unlock()

	for _, value := range []int64{5, 6} {
		runs, _ := applied.Runs.Get(value)
		assert.Equal(t, uint32(1), runs, "command with value %d", value)
	}
}

// TestCommandRefusedByTheTransport: a command that is unknown, malformed or has no sequence
// number is answered at once and never reaches the shard, and the answer sticks to its sequence
// number.
func TestCommandRefusedByTheTransport(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	c := h.open("alice", h.fresh()).join()

	require.NoError(t, c.sess.Send(1, 999_999, nil))
	require.NoError(t, c.sess.Send(2, h.putID, []byte{0xff, 0xff, 0xff}))
	require.NoError(t, c.sess.Send(0, h.putID, nil))
	// The blob is an event: no client may send one.
	require.NoError(t, c.sess.Send(3, h.blobID, nil))
	awaitStats(t, h, func(s session.Stats) bool { return s.Unknown == 2 && s.Malformed == 2 })
	c.awaitTick(h.tick())

	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_UNKNOWN, c.repliesTo(1)[0].Code)
	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_MALFORMED, c.repliesTo(2)[0].Code)
	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_MALFORMED, c.repliesTo(0)[0].Code)
	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_UNKNOWN, c.repliesTo(3)[0].Code)
	assert.Zero(t, h.srv.Stats().Admitted)

	// The number is spent: a valid command under it does not run.
	c.put(1, 9)
	awaitStats(t, h, func(s session.Stats) bool { return s.Duplicate == 1 })
	c.awaitTick(h.tick())
	require.Len(t, c.repliesTo(1), 1)
	assert.Zero(t, h.srv.Stats().Admitted)

	// A new session that repeats it is told what the first was told.
	next := h.open("alice", c.again()).join()
	next.put(1, 9)
	awaitStats(t, h, func(s session.Stats) bool { return s.Replayed == 1 })
	next.awaitTick(h.tick())
	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_UNKNOWN, next.repliesTo(1)[0].Code)
}

// TestCommandRateLimit: an identity over its budget has its commands answered by the transport,
// and other identities are not affected.
func TestCommandRateLimit(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *session.Options) {
		o.CommandRate, o.CommandBurst = 0.001, 3
	})

	alice := h.open("alice", clientOptions{}).join()
	bob := h.open("bob", clientOptions{}).join()

	for seq := uint64(1); seq <= 5; seq++ {
		alice.put(seq, int64(seq))
	}

	bob.put(1, 100)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 4 && s.RateLimited == 2 })

	ran := h.tick()
	alice.awaitTick(ran)
	bob.awaitTick(ran)

	for seq := uint64(1); seq <= 3; seq++ {
		assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_OK, alice.repliesTo(seq)[0].Code, "seq %d", seq)
	}

	for seq := uint64(4); seq <= 5; seq++ {
		reply := alice.repliesTo(seq)[0]
		assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_THROTTLED, reply.Code, "seq %d", seq)
		assert.Contains(t, reply.Message, "rate limit")
	}

	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_OK, bob.repliesTo(1)[0].Code)

	// A throttled command did not run, and its number is spent: the same number again is a repeat,
	// which this session has had its answer to, and the command goes again under a new number once
	// the budget allows.
	alice.put(4, 4)
	awaitStats(t, h, func(s session.Stats) bool { return s.Duplicate == 1 })
	alice.awaitTick(h.tick())
	require.Len(t, alice.repliesTo(4), 1)

	h.mu.Lock()
	applied, _ := world.GetSingleton[Applied](h.shard)
	h.mu.Unlock()

	for value := int64(1); value <= 5; value++ {
		runs, _ := applied.Runs.Get(value)
		assert.Equal(t, value <= 3, runs == 1, "command with value %d ran %d times", value, runs)
	}
}

// TestSessionFloodEndsTheSession: a session with more commands waiting than a tick takes is
// ended, so a client cannot fill the shard's memory while it is paused.
func TestSessionFloodEndsTheSession(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *session.Options) { o.MaxPending = 4 })
	c := h.open("alice", clientOptions{}).join()

	for seq := uint64(1); seq <= 8; seq++ {
		_ = c.sess.Send(seq, h.putID, nil)
	}

	requireCode(t, connect.CodeResourceExhausted, c.ended())
	assert.Equal(t, uint64(1), h.srv.Stats().Flooded)
}

// TestSubscribeAndSendOverGRPC: the fallback for a client that cannot send on the stream it
// reads, a server stream and a unary send, is the same session, and a client that speaks gRPC and
// uses the generated code is served like any other.
func TestSubscribeAndSendOverGRPC(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.tick()

	httpClient := &http.Client{Transport: h2cTransport(t, 0)}
	client := worldv2connect.NewSessionServiceClient(httpClient, h.http.URL, connect.WithGRPC())

	// No session yet: there is nothing to send into.
	send := connect.NewRequest(&worldv2.SendRequest{Commands: []*worldv2.Command{{Seq: 1, TypeId: h.putID}}})
	send.Header().Set(session.DevPlayerIDHeader, "carol")

	_, err := client.Send(t.Context(), send)
	requireCode(t, connect.CodeFailedPrecondition, err)

	hash := h.catalog.SchemaHash()
	subscribe := connect.NewRequest(&worldv2.SubscribeRequest{
		Hello: &worldv2.ClientHello{ProtocolEpoch: h.catalog.Epoch(), SchemaHash: hash[:]},
	})
	subscribe.Header().Set(session.DevPlayerIDHeader, "carol")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stream, err := client.Subscribe(ctx, subscribe)
	require.NoError(t, err)

	messages := make(chan *worldv2.ServerMessage, 64)

	go func() {
		defer close(messages)

		for stream.Receive() {
			messages <- stream.Msg()
		}
	}()

	h.tick()

	hello := nextMessage(t, messages)
	require.Equal(t, worldv2.HelloStatus_HELLO_STATUS_OK, hello.GetHello().GetStatus())
	assert.Equal(t, uint64(77), hello.GetHello().GetStreamEpoch())
	require.NotNil(t, nextMessage(t, messages).GetBaseline())

	codec, err := wire.CodecFor[Put](h.catalog)
	require.NoError(t, err)

	send = connect.NewRequest(&worldv2.SendRequest{Commands: []*worldv2.Command{
		{Seq: 1, TypeId: h.putID, Payload: codec.Append(nil, &Put{Value: 3})},
		{Seq: 2, TypeId: h.putID, Payload: codec.Append(nil, &Put{Value: -3})},
	}})
	send.Header().Set(session.DevPlayerIDHeader, "carol")

	_, err = client.Send(t.Context(), send)
	require.NoError(t, err)

	h.tick()

	var replies []*worldv2.Reply
	for len(replies) < 2 {
		replies = append(replies, nextMessage(t, messages).GetTick().GetReplies()...)
	}

	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_OK, replies[0].GetCode())
	assert.Equal(t, worldv2.ReplyCode_REPLY_CODE_REJECTED, replies[1].GetCode())

	// An empty Send is refused by the validating interceptor.
	empty := connect.NewRequest(&worldv2.SendRequest{})
	empty.Header().Set(session.DevPlayerIDHeader, "carol")

	_, err = client.Send(t.Context(), empty)
	requireCode(t, connect.CodeInvalidArgument, err)
}

func nextMessage(t *testing.T, messages <-chan *worldv2.ServerMessage) *worldv2.ServerMessage {
	t.Helper()

	select {
	case msg, ok := <-messages:
		require.True(t, ok, "the stream ended early")

		return msg
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for a server message")

		return nil
	}
}

// TestSessionSignalsReachTheShard: a game that adds the module is told, as inputs of the tick
// that follows, when the host started and when an identity gained or lost its session. A
// replacement is neither.
func TestSessionSignalsReachTheShard(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", clientOptions{}).join()
	second := h.open("alice", clientOptions{}).join()

	requireCode(t, connect.CodeAborted, first.ended())

	bob := h.open("bob", clientOptions{}).join()
	bob.cancel()

	want := []string{"started", "+p:alice", "+p:bob", "-p:bob"}

	require.Eventually(t, func() bool {
		h.tick()

		h.mu.Lock()
		seen, _ := world.GetSingleton[Seen](h.shard)
		h.mu.Unlock()

		return slices.Equal(slices.Collect(values(seen.Log)), want)
	}, 10*time.Second, time.Millisecond)

	assert.True(t, second.open())
	assert.Equal(t, uint64(4), h.srv.Stats().Notices)
}

func values[T any](list world.List[T]) func(yield func(T) bool) {
	return func(yield func(T) bool) {
		for _, v := range list.All() {
			if !yield(v) {
				return
			}
		}
	}
}

// TestSessionAttachesWhilePaused: a shard that is not ticking still accepts sessions and gives
// them a baseline, and the commands they send wait for the next tick.
func TestSessionAttachesWhilePaused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	at := h.tick()

	c := h.open("alice", clientOptions{})

	require.Eventually(t, func() bool {
		h.poll()

		return c.ready()
	}, 10*time.Second, time.Millisecond)
	assert.Equal(t, at, c.tickNow(), "the baseline is the state of the last tick")

	c.put(1, 11)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
	assert.Empty(t, c.repliesTo(1))

	c.awaitTick(h.tick())
	require.Len(t, c.repliesTo(1), 1)
}

// TestShutdownDeliversEveryFrameThenEndsStreams: a server that shuts down writes what every
// session is owed, in order, before it ends the streams, and leaves no goroutine behind.
func TestShutdownDeliversEveryFrameThenEndsStreams(t *testing.T) {
	base := runtime.NumGoroutine()
	h := newHarness(t, nil)

	clients := []*client{
		h.open("alice", clientOptions{}).join(),
		h.open("bob", clientOptions{}).join(),
		h.open("carol", clientOptions{}).join(),
	}

	var last world.TickNum
	for range 20 {
		last = h.tick()
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	require.NoError(t, h.srv.Shutdown(ctx))

	for _, c := range clients {
		err := c.ended()
		requireCode(t, connect.CodeUnavailable, err)
		require.ErrorContains(t, err, "shutting down")

		c.with(func() {
			assert.Equal(t, last, c.mirror.Tick(), "stream %s", c.id)
			assert.Zero(t, c.mirror.Gaps())
		})
	}

	// A session opened now is refused.
	requireCode(t, connect.CodeUnavailable, h.openError("dave", clientOptions{}))

	for _, c := range clients {
		c.cancel()
	}

	h.http.CloseClientConnections()
	h.http.Close()
	h.closeClients()
	requireNoGoroutineLeak(t, base)
}

// TestTicksWhileStreamsOpenAndClose: sessions that open, send and close while ticks run never
// break a tick, a frame's order or another session.
func TestTicksWhileStreamsOpenAndClose(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	steady := h.open("steady", clientOptions{}).join()
	stop := h.ticks(time.Millisecond)

	var wg sync.WaitGroup

	for worker := range 6 {
		wg.Go(func() {
			player := string(rune('a' + worker))

			for round := range 15 {
				c, err := h.tryOpen(player, clientOptions{})
				if err != nil {
					continue
				}

				_ = c.sess.Send(uint64(round+1), h.putID, nil)

				if round%3 == 0 {
					time.Sleep(time.Millisecond)
				}

				c.cancel()
			}
		})
	}

	wg.Wait()
	stop()

	steady.awaitTick(h.tick())
	steady.with(func() { assert.Zero(t, steady.mirror.Gaps()) })
	assert.True(t, steady.open())

	require.Eventually(t, func() bool {
		h.tick()

		return h.srv.Sessions() == 1
	}, 10*time.Second, time.Millisecond)
}

// TestLargeBurstReachesReadingClient: many ticks' frames queued faster than a stream's writer
// sends them all reach a client that keeps reading, in order, and its stream stays open.
func TestLargeBurstReachesReadingClient(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	c := h.open("alice", clientOptions{}).join()

	const frames = 200

	var last world.TickNum

	want := make([]uint64, 0, frames)
	for n := uint64(1); n <= frames; n++ { // 1.6 MiB: less than the queue bound.
		h.blast(n, 8<<10)
		last = h.tick()

		want = append(want, n)
	}

	c.awaitTick(last)
	assert.Equal(t, want, c.blobNumbers())
	c.with(func() { assert.Zero(t, c.mirror.Gaps()) })
	assert.True(t, c.open())
}

// TestOrderPreservedUnderLoad: with many sessions and ticks running as fast as they can, every
// session receives every tick's frame, in order.
func TestOrderPreservedUnderLoad(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	clients := make([]*client, 8)
	for i := range clients {
		clients[i] = h.open(string(rune('a'+i)), clientOptions{}).join()
	}

	const frames = 400

	var last world.TickNum

	want := make([]uint64, 0, frames)
	for n := uint64(1); n <= frames; n++ {
		h.blast(n, 256)
		last = h.tick()

		want = append(want, n)
	}

	for _, c := range clients {
		c.awaitTick(last)
		assert.Equal(t, want, c.blobNumbers(), "stream %s", c.id)
		c.with(func() { assert.Zero(t, c.mirror.Gaps()) })
	}
}

// A stopped reader's unwritten frames are bounded. Once they pass Options.QueueBytes its session
// ends as lagged at once, well before Options.LagLimit, without blocking the tick. Another
// identity's stream keeps receiving. Not parallel: it asserts timing bounds.
func TestQueueOverflowEndsStoppedStreamAsLagged(t *testing.T) {
	h := newHarness(t, func(o *session.Options) {
		o.QueueBytes, o.LagLimit, o.TeardownGrace = 256<<10, time.Minute, 200*time.Millisecond
	})

	stalled := h.open("stalled", clientOptions{window: 64 << 10}).join()
	other := h.open("other", clientOptions{}).join()

	resume := stalled.stall()
	start := time.Now()

	var (
		took []time.Duration
		last world.TickNum
	)

	for n := uint64(1); h.srv.Stats().Lagged == 0 && n <= 400; n++ { // 12.5 MiB at most.
		h.blast(n, 32<<10)

		at := time.Now()
		last = h.tick()

		took = append(took, time.Since(at))

		// Paced by the reader that reads, so that only the stopped one falls behind.
		other.awaitTick(last)
	}

	require.Equal(t, uint64(1), h.srv.Stats().Lagged, "the stopped reader's session did not end")
	t.Logf("session ended as lagged after %d frames, %v after the first", len(took), time.Since(start))
	assert.Less(t, len(took), 100, "the session ended long after its queue bound")
	assert.Less(t, slices.Max(took), time.Second, "a tick was blocked by a stopped reader")

	exited := awaitExit(t, h, stalled.id, 5*time.Second)
	t.Logf("handler exited %v after the first frame", exited.Sub(start))

	// A reader that resumes drains what its transport buffered, then sees the stream's end.
	resume()
	requireStoppedReaderEnd(t, stalled.ended())

	other.awaitTick(last)
	assert.True(t, other.open())
	other.with(func() { assert.Zero(t, other.mirror.Gaps()) })
}

// One stopped reader must not slow the tick or another identity's frames. Once its oldest
// pending frame has waited Options.LagLimit, its session ends as lagged and frees its handler.
// Not parallel: it asserts timing bounds.
func TestStoppedReaderDoesNotStallTick(t *testing.T) {
	const lagLimit = time.Second

	h := newHarness(t, func(o *session.Options) {
		o.QueueBytes, o.LagLimit, o.TeardownGrace = 256<<20, lagLimit, 200*time.Millisecond
	})

	healthy := h.open("healthy", clientOptions{}).join()
	stopper := h.open("stopper", clientOptions{window: 64 << 10}).join()

	resume := stopper.stall()
	stoppedAt := time.Now()

	// Queue two stream windows of incompressible events to block the stopped writer in
	// HTTP/2 flow control, then leave ticks running with small frames. Continuing blasts
	// would also make the healthy writer fall behind doing gzip work under -race.

	blasting := make(chan struct{})

	var blasts sync.WaitGroup

	blasts.Go(func() {
		for number := uint64(1); number <= 16; number++ {
			select {
			case <-blasting:
				return
			case <-time.After(20 * time.Millisecond):
				h.blast(number, 8<<10)
			}
		}
	})

	stop := h.ticks(10 * time.Millisecond)

	exitedAt := awaitExit(t, h, stopper.id, 10*lagLimit)

	time.Sleep(300 * time.Millisecond) // Keep ticking after the stopped stream is gone.

	took := stop()

	close(blasting)
	blasts.Wait()

	t.Logf("stopped stream ended %v after its reader stopped", exitedAt.Sub(stoppedAt))
	assert.Greater(t, exitedAt.Sub(stoppedAt), lagLimit-100*time.Millisecond)
	assert.Less(t, exitedAt.Sub(stoppedAt), 5*lagLimit)
	require.Greater(t, len(took), 50)
	// The slowest tick is bounded loosely: under -race on a loaded host, the scheduler and GC
	// alone can delay one by a few hundred milliseconds.
	assert.Less(t, slices.Max(took), time.Second, "a tick was blocked by a stopped reader")
	assert.Equal(t, uint64(1), h.srv.Stats().Lagged)

	healthy.awaitTick(h.tick())
	assert.True(t, healthy.open())
	healthy.with(func() { assert.Zero(t, healthy.mirror.Gaps()) })

	resume()
	requireStoppedReaderEnd(t, stopper.ended())
}

// A stream whose client stopped reading pins its handler in a blocked write once flow control
// fills. Replacing it must release that handler within the teardown grace, and the tick's frames
// for it never block meanwhile. Not parallel: it asserts timing bounds.
func TestStoppedReaderTornDownAfterReplacement(t *testing.T) {
	const grace = 300 * time.Millisecond

	h := newHarness(t, func(o *session.Options) {
		o.QueueBytes, o.LagLimit, o.TeardownGrace = 256<<20, time.Minute, grace
	})

	stalled := h.open("alice", clientOptions{window: 64 << 10}).join()
	resume := stalled.stall()

	var took []time.Duration

	for n := uint64(1); n <= 40; n++ { // 1.25 MiB: more than the stream's window.
		h.blast(n, 32<<10)

		at := time.Now()

		h.tick()

		took = append(took, time.Since(at))
	}

	assert.Less(t, slices.Max(took), time.Second, "a frame for a stopped reader blocked the tick")

	_, exited := h.exitedAt(stalled.id)
	require.False(t, exited, "the stopped reader's handler is not blocked")

	replacement := h.open("alice", clientOptions{})
	replacedAt := time.Now()

	replacement.join()

	exitedAt := awaitExit(t, h, stalled.id, 10*time.Second)
	t.Logf("old handler exited %v after replacement", exitedAt.Sub(replacedAt))
	assert.Less(t, exitedAt.Sub(replacedAt), grace+2*time.Second) // Slack for -race on a loaded host.

	replacement.awaitTick(h.tick())
	assert.True(t, replacement.open())

	resume()
	require.Error(t, stalled.ended())
}

func awaitStats(t *testing.T, h *harness, ok func(session.Stats) bool) {
	t.Helper()

	require.Eventually(t, func() bool {
		h.poll()

		return ok(h.srv.Stats())
	}, 10*time.Second, time.Millisecond, "stats: %+v", h.srv.Stats())
}

func awaitExit(t *testing.T, h *harness, id string, within time.Duration) time.Time {
	t.Helper()

	var at time.Time

	require.Eventually(t, func() bool {
		var ok bool

		at, ok = h.exitedAt(id)

		return ok
	}, within, time.Millisecond, "the handler of stream %s did not return", id)

	return at
}
