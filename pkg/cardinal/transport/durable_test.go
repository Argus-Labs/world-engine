package transport_test

import (
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// sees returns how often the client's mirror says the commands with the values ran.
func (c *client) sees(values ...int64) []uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()

	applied, _ := replica.GetSingleton[Applied](c.mirror)
	out := make([]uint32, 0, len(values))

	for _, value := range values {
		n, _ := applied.Runs.Get(value)
		out = append(out, n)
	}

	return out
}

// TestDurableReplyWaitsForItsTickAndIsInNoFrame: a command that is durable and one that is not,
// of one session, answered in one tick. The tick's frame goes out before the journal has the
// tick, with the state both commands made and the reply to the one that is not durable. The reply
// to the durable one is in that frame and in no later one: it goes out once the journal has the
// tick, in a reply batch, with the tick that gave it.
func TestDurableReplyWaitsForItsTickAndIsInNoFrame(t *testing.T) {
	t.Parallel()

	var released atomic.Int64

	h := newHarness(t, func(o *transport.Options) {
		o.OnReleased = func(waited time.Duration) {
			if waited >= 0 {
				released.Add(1)
			}
		}
	})

	c := h.open("alice", h.fresh()).join()
	base := h.tick()
	c.awaitTick(base)

	// The journal falls behind: the shard ticks on, and the test says what is durable.
	h.behind.Store(true)

	c.put(1, 5)
	c.buy(2, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 2 })

	ran := h.tick()
	c.awaitTick(ran)

	// The frame of the tick: what both commands did, and one reply.
	assert.Equal(t, []uint32{1, 1}, c.sees(5, 6), "the state of the tick is not held, the durable command's neither")
	requireReply(t, c, 1, codeOK)
	assert.Zero(t, c.repliesTo(1)[0].Tick, "a reply of a frame names no tick")
	requireReply(t, c, 2)

	messages, bytes := h.held()
	assert.Equal(t, 1, messages)
	assert.Positive(t, bytes)
	assert.Equal(t, uint64(1), h.srv.Stats().RepliesHeld)

	// Later frames do not bring it, and neither does a watermark below its tick.
	c.awaitTick(h.tick())
	h.durable(ran - 1)
	requireNoReply(t, c, 2, "a durable command was answered from a tick the journal does not have")
	assert.Zero(t, h.srv.Stats().RepliesReleased)
	assert.Zero(t, released.Load())

	// The journal gets to the tick.
	h.durable(ran)

	reply := awaitReply(t, c, 2)
	assert.Equal(t, codeOK, reply.Code)
	assert.Equal(t, ran, reply.Tick, "a reply in a batch says which tick gave it")

	messages, bytes = h.held()
	assert.Zero(t, messages)
	assert.Zero(t, bytes)
	assert.Equal(t, uint64(1), h.srv.Stats().RepliesReleased)
	assert.Equal(t, int64(1), released.Load(), "the host is told how long each batch waited")

	// It was sent once: no frame after the batch carries it, and a watermark told again lets
	// nothing more go.
	h.durable(ran)
	h.behind.Store(false)
	c.awaitTick(h.tick())
	c.awaitTick(h.tick())
	require.Len(t, c.repliesTo(2), 1)
	require.Len(t, c.repliesTo(1), 1)

	assert.Equal(t, []uint32{1, 1}, h.runs(5, 6))
}

// TestDurableReplyFollowsItsFrameWithNoJournal: a server whose host says that every tick is
// durable when it has run, as one with no journal does, answers a durable command right after
// the frame of its tick: in a batch, and never ahead of the frame (the harness checks that of
// every session of every test). A rejection by the game waits like an acceptance.
func TestDurableReplyFollowsItsFrameWithNoJournal(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	c := h.open("alice", h.fresh()).join()
	c.buy(1, 6)
	c.buy(2, -1)
	c.put(3, 5)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 3 })

	ran := h.tick()
	c.awaitTick(ran)

	accepted, rejected := awaitReply(t, c, 1), awaitReply(t, c, 2)
	assert.Equal(t, codeOK, accepted.Code)
	assert.Equal(t, ran, accepted.Tick)
	assert.Equal(t, codeRejected, rejected.Code)
	assert.Equal(t, "negative", rejected.Message)
	assert.Equal(t, ran, rejected.Tick)

	requireReply(t, c, 3, codeOK)
	assert.Zero(t, c.repliesTo(3)[0].Tick)

	stats := h.srv.Stats()
	assert.Equal(t, uint64(2), stats.RepliesHeld)
	assert.Equal(t, uint64(2), stats.RepliesReleased)
}

// TestRepeatOfADurableCommandWaitsForItsTick: a client sends a durable command, loses its stream
// before the journal has the command's tick, and sends the command again on a new one. The shard
// remembers the answer, and does not give it: the repeat is answered when the first reply would
// have been, once the tick is durable, and the command does not run again.
func TestRepeatOfADurableCommandWaitsForItsTick(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", h.fresh()).join()
	first.awaitTick(h.tick())

	h.behind.Store(true)

	first.buy(1, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

	ran := h.tick()
	first.awaitTick(ran)

	// The same instance, on a new stream, whose baseline is of the tick that ran the command.
	second := h.open("alice", first.again())
	requireCode(t, connect.CodeAborted, first.ended())
	second.join()
	require.Equal(t, ran, second.tickNow())
	assert.Equal(t, []uint32{1}, second.sees(6), "the new session sees what the command did")

	second.buy(1, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Duplicate == 1 && s.Replayed == 1 })
	second.awaitTick(h.tick())

	requireNoReply(t, second, 1, "a repeated durable command was answered before its tick was durable")
	requireReply(t, first, 1)

	h.durable(ran)

	reply := awaitReply(t, second, 1)
	assert.Equal(t, codeOK, reply.Code)
	assert.Equal(t, ran, reply.Tick)
	requireReply(t, first, 1)

	// Asked again on the session that has it: nothing runs and nothing is sent.
	second.buy(1, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Duplicate == 2 })
	second.awaitTick(h.tick())
	require.Len(t, second.repliesTo(1), 1)

	assert.Equal(t, []uint32{1}, h.runs(6))

	stats := h.srv.Stats()
	assert.Equal(t, uint64(2), stats.RepliesHeld, "the first session's, which was dropped, and the repeat's")
	assert.Equal(t, uint64(1), stats.RepliesReleased)

	messages, bytes := h.held()
	assert.Zero(t, messages)
	assert.Zero(t, bytes)
}

// TestRepeatOfADurableCommandIsHeldForItsOwnTick: a reply that is sent again waits for the tick
// that gave it, and not for the ticks that ran since, however many replies of those are waiting
// in front of the journal.
func TestRepeatOfADurableCommandIsHeldForItsOwnTick(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", h.fresh()).join()
	other := h.open("bob", h.fresh()).join()
	first.awaitTick(h.tick())

	h.behind.Store(true)

	first.buy(1, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

	early := h.tick()

	first.cancel()
	awaitStats(t, h, func(s transport.Stats) bool { return s.Closed == 1 })

	// A later tick has a held reply of its own, for another session.
	other.buy(1, 7)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 2 })

	late := h.tick()

	second := h.open("alice", first.again()).join()
	second.buy(1, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Replayed == 1 })

	// The journal has the first of the two ticks.
	h.durable(early)

	reply := awaitReply(t, second, 1)
	assert.Equal(t, early, reply.Tick)
	requireNoReply(t, other, 1, "a durable command was answered from a tick the journal does not have")

	h.durable(late)
	assert.Equal(t, late, awaitReply(t, other, 1).Tick)
	assert.Equal(t, []uint32{1, 1}, h.runs(6, 7))
}

// TestHeldReplyOfASessionThatEnded: a session ends while the reply to its durable command waits
// for the journal. The reply is dropped when its tick is durable, not sent to anyone, and the
// client that comes back and sends the command again is answered from memory, at once: the tick
// is durable by then.
func TestHeldReplyOfASessionThatEnded(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", h.fresh()).join()
	first.awaitTick(h.tick())

	h.behind.Store(true)

	first.buy(1, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

	ran := h.tick()
	first.awaitTick(ran)

	first.cancel()
	awaitStats(t, h, func(s transport.Stats) bool { return s.Closed == 1 })

	messages, _ := h.held()
	assert.Equal(t, 1, messages)

	h.durable(ran)

	messages, bytes := h.held()
	assert.Zero(t, messages)
	assert.Zero(t, bytes)
	assert.Zero(t, h.srv.Stats().RepliesReleased, "the reply of a session that ended is sent to nobody")
	requireReply(t, first, 1)

	second := h.open("alice", first.again()).join()
	second.buy(1, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Replayed == 1 })

	// No tick is needed for it: the reply batch leaves when the repeat is seen.
	reply := awaitReply(t, second, 1)
	assert.Equal(t, codeOK, reply.Code)
	assert.Equal(t, ran, reply.Tick)
	assert.Equal(t, []uint32{1}, h.runs(6))
}

// TestSessionOpenedWhileRepliesOfItsIdentityAreHeld: a session opens while the reply to a durable
// command of its identity's session before it waits for the journal. The held reply was for the
// session that is gone and is dropped with it. The new session is sent a reply only when it asks
// for it, by sending the command again, and only in the sequence space the command was counted
// in: another instance of the identity, which counts in a space of its own, is sent nothing of
// it.
func TestSessionOpenedWhileRepliesOfItsIdentityAreHeld(t *testing.T) {
	t.Parallel()

	t.Run("the same instance", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t, nil)

		first := h.open("alice", h.fresh()).join()
		first.awaitTick(h.tick())

		h.behind.Store(true)

		first.buy(1, 6)
		awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

		ran := h.tick()

		second := h.open("alice", first.again())
		requireCode(t, connect.CodeAborted, first.ended())
		second.join()

		// The journal gets there before the client has asked again: the reply held for the first
		// session is dropped, and the second is sent nothing it did not ask for.
		h.durable(ran)
		second.awaitTick(h.tick())
		requireNoReply(t, second, 1, "a session was sent a reply that was held for another")
		requireReply(t, first, 1)

		second.buy(1, 6)
		assert.Equal(t, ran, awaitReply(t, second, 1).Tick)
		assert.Equal(t, []uint32{1}, h.runs(6))
	})

	t.Run("the same instance, with the command still waiting for its tick", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t, nil)

		first := h.open("alice", h.fresh()).join()
		first.awaitTick(h.tick())

		h.behind.Store(true)

		// The command is admitted, and the session is replaced before the tick that runs it.
		first.buy(1, 6)
		awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

		second := h.open("alice", first.again())
		requireCode(t, connect.CodeAborted, first.ended())
		second.join()

		ran := h.tick()
		second.awaitTick(ran)
		requireNoReply(t, second, 1, "a durable command was answered from a tick the journal does not have")

		// The reply follows the identity to the session it has when the tick runs, as a reply in a
		// frame does.
		h.durable(ran)
		assert.Equal(t, ran, awaitReply(t, second, 1).Tick)
		requireReply(t, first, 1)
		assert.Equal(t, []uint32{1}, h.runs(6))
	})

	t.Run("another instance", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t, nil)

		first := h.open("alice", h.fresh()).join()
		first.awaitTick(h.tick())

		h.behind.Store(true)

		first.buy(1, 6)
		awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

		ran := h.tick()

		// A client that has just started takes the identity over, and counts from 1 in a sequence
		// space of its own: the reply to the first instance's command 1 is not one to its own.
		other := h.open("alice", h.fresh())

		requireCode(t, connect.CodeAborted, first.ended())
		other.join()
		assert.NotEqual(t, first.token(), other.token())

		h.durable(ran)
		other.awaitTick(h.tick())
		requireNoReply(t, other, 1, "an instance was sent the reply to another instance's command")
		assert.Zero(t, h.srv.Stats().RepliesReleased)

		// Its own command 1 runs, and is answered as its own.
		other.buy(1, 7)
		awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 2 })

		again := h.tick()
		h.durable(again)
		assert.Equal(t, again, awaitReply(t, other, 1).Tick)
		assert.Equal(t, []uint32{1, 1}, h.runs(6, 7))
	})
}

// TestRefusalOfADurableCommandDoesNotWait: the hold is for what a tick answered. A durable
// command the transport refuses without running it, because its payload does not decode or its
// sender is over the rate limit, is answered with the next frame, whatever the journal has: no
// tick ran it, no journal will ever hold the refusal, and its client does not send it again.
func TestRefusalOfADurableCommandDoesNotWait(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *transport.Options) { o.CommandRate, o.CommandBurst = 0.001, 2 })

	c := h.open("alice", h.fresh()).join()
	c.awaitTick(h.tick())

	h.behind.Store(true)

	require.NoError(t, c.sess.Send(1, h.buyID, []byte{0xff, 0xff, 0xff}))
	c.buy(2, 6)
	c.buy(3, 7)
	awaitStats(t, h, func(s transport.Stats) bool {
		return s.Malformed == 1 && s.Admitted == 1 && s.RateLimited == 1
	})

	ran := h.tick()
	c.awaitTick(ran)

	requireReply(t, c, 1, cardinalv2.ReplyCode_REPLY_CODE_MALFORMED)
	requireReply(t, c, 3, cardinalv2.ReplyCode_REPLY_CODE_THROTTLED)
	assert.Zero(t, c.repliesTo(1)[0].Tick, "a refusal comes in a frame")
	assert.Zero(t, c.repliesTo(3)[0].Tick)

	// The one that ran waits.
	requireNoReply(t, c, 2, "a durable command was answered from a tick the journal does not have")
	h.durable(ran)
	assert.Equal(t, ran, awaitReply(t, c, 2).Tick)
	assert.Equal(t, []uint32{1, 0}, h.runs(6, 7))
}

// TestDurableCommandOfAClientWithNoTokenField: a client whose hello has no token field, like the
// command line's, is given a sequence space and has its durable commands held like anyone's.
func TestDurableCommandOfAClientWithNoTokenField(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	c := h.open("alice", clientOptions{}).join()
	c.awaitTick(h.tick())

	h.behind.Store(true)

	const seq = 1
	c.buy(seq, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

	ran := h.tick()
	c.awaitTick(ran)
	requireNoReply(t, c, seq, "a durable command was answered from a tick the journal does not have")

	h.durable(ran)
	assert.Equal(t, ran, awaitReply(t, c, seq).Tick)
}

// TestLostAckLeavesAHoleInTheSequenceSpace: the process dies with ticks its journal does not
// have, after a client was answered from one of them for a command that is not durable. The
// client has its answer and does not send that command again, so the numbers the next process
// sees from it skip one: the shard's memory of the space ends below the lost number, and the
// client goes on above it. The command after the hole runs, the durable command of the lost tick,
// which was never answered, is sent again and runs once, and the lost command ran in no tick the
// shard still has: what the client lost is the acknowledgement, and nothing else.
func TestLostAckLeavesAHoleInTheSequenceSpace(t *testing.T) {
	t.Parallel()

	mem := transport.NewMemory(0)
	before := journaled(t, 77, mem, new(numbers), nil)

	first := before.open("alice", before.fresh()).join()
	first.put(1, 5)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 1 })
	first.awaitTick(before.tick())
	requireReply(t, first, 1, codeOK)

	// The journal has everything up to here, and nothing after.
	section, snapshot := before.snapshot(mem)
	kept := len(before.logged)

	before.behind.Store(true)

	first.put(2, 6)
	first.buy(3, 7)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 3 })
	first.awaitTick(before.tick())
	requireReply(t, first, 2, codeOK)
	requireNoReply(t, first, 3, "a durable command was answered from a tick the journal does not have")

	after := before.restart(section, snapshot, kept, nil)

	// The space is in the journal, with command 1: the client is told the token it held, and its
	// baseline is of a tick below the one its state was of.
	second := after.open("alice", first.again()).join()
	assert.Equal(t, first.token(), second.token())
	assert.Less(t, second.tickNow(), first.tickNow(), "the restart took a tick back that the client had seen")

	// It sends again what it has no reply to, and then its next command. It does not send 2.
	second.buy(3, 7)
	second.put(4, 8)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Admitted == 2 })
	assert.Zero(t, after.srv.Stats().Duplicate, "the shard remembers neither number: both are new to its history")

	ran := after.tick()
	second.awaitTick(ran)
	requireReply(t, second, 4, codeOK)
	assert.Equal(t, ran, awaitReply(t, second, 3).Tick)

	// In the history the shard has now, each of the two ran once, and the command whose reply was
	// lost with its tick did not run: the client was told that it had.
	assert.Equal(t, []uint32{0, 1, 1}, after.runs(6, 7, 8))

	// The numbers below the hole are still known: command 1 is a repeat, and does not run.
	second.put(1, 5)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Replayed == 1 })
	second.awaitTick(after.tick())
	requireReply(t, second, 1, codeOK)
	assert.Equal(t, []uint32{0}, after.runs(5), "it ran in the process before, and not again")
}

// TestLostAckInASequenceSpaceTheJournalNeverSaw: the same, for a client whose sequence space was
// started after the last tick the journal has. The next process has never heard of the space:
// the client is told another token, which says that its unanswered commands are lost and that it
// counts from 1. None of them ran in a tick the shard still has, the durable one among them, so
// nothing the client is told is wrong but the acknowledgement of the command that was not
// durable. Whatever it sends next is new to the space it is given, and runs.
func TestLostAckInASequenceSpaceTheJournalNeverSaw(t *testing.T) {
	t.Parallel()

	mem := transport.NewMemory(0)
	before := journaled(t, 77, mem, new(numbers), nil)
	before.tick()

	section, snapshot := before.snapshot(mem)
	kept := len(before.logged)

	before.behind.Store(true)

	first := before.open("alice", before.fresh()).join()
	first.put(1, 5)
	first.buy(2, 6)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 2 })
	first.awaitTick(before.tick())
	requireReply(t, first, 1, codeOK)
	requireNoReply(t, first, 2, "a durable command was answered from a tick the journal does not have")

	after := before.restart(section, snapshot, kept, nil)

	second := after.open("alice", first.again()).join()
	assert.NotEqual(t, first.token(), second.token(), "the journal has no command of the space: it is gone")

	// The client gives up command 2 and counts from 1. A client that went on counting instead
	// would be served as well: number 3 is as new to the space as number 1.
	second.put(1, 8)
	second.buy(2, 9)
	second.put(3, 10)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Admitted == 3 })
	assert.Zero(t, after.srv.Stats().Duplicate)

	ran := after.tick()
	second.awaitTick(ran)
	requireReply(t, second, 1, codeOK)
	requireReply(t, second, 3, codeOK)
	assert.Equal(t, ran, awaitReply(t, second, 2).Tick)

	assert.Equal(t, []uint32{0, 0, 1, 1, 1}, after.runs(5, 6, 8, 9, 10))
}

// TestDurableMarkIsReadFromTheSchema: which commands are durable is the manifest's to say. A
// server that is given no schema holds no reply, and serves the same catalog.
func TestDurableMarkIsReadFromTheSchema(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *transport.Options) { o.Schema = nil })

	c := h.open("alice", h.fresh()).join()
	c.awaitTick(h.tick())

	h.behind.Store(true)

	c.buy(1, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })
	c.awaitTick(h.tick())

	requireReply(t, c, 1, codeOK)
	assert.Zero(t, c.repliesTo(1)[0].Tick)
	assert.Zero(t, h.srv.Stats().RepliesHeld)

	var durable []string

	for _, entry := range h.shard.Schema() {
		if entry.Durable {
			durable = append(durable, entry.Name)
		}
	}

	assert.Equal(t, []string{"probe.Buy"}, durable)
}
