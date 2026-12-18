package session_test

import (
	"errors"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

const (
	codeMalformed = worldv3.ReplyCode_REPLY_CODE_MALFORMED
	codeInternal  = worldv3.ReplyCode_REPLY_CODE_INTERNAL
)

// -------------------------------------------------------------------------------------------------
// A shard that is started again from a snapshot
// -------------------------------------------------------------------------------------------------

// testHistory is the history of the durable store the restart tests play.
const testHistory = 0x1234

// numbers is a durable store's record of the sequence space numbers its hosts have reserved: what
// makes a number one process handed out never come from the next.
type numbers struct {
	next atomic.Uint32
}

// reserve is the record as a server's Options.ReserveSpaces.
func (n *numbers) reserve(from uint32) (uint32, uint32, error) {
	const block = 8

	for {
		next := n.next.Load()
		first := max(next, from, 1)

		if n.next.CompareAndSwap(next, first+block) {
			return first, block, nil
		}
	}
}

// durable returns a harness whose server remembers across restarts: it names a history, its
// sequence space numbers are reserved in taken, and its memory is one the test holds to snapshot
// and restore.
func durable(
	t *testing.T, epoch uint64, mem *session.Memory, taken *numbers, tune func(*session.Options),
) *harness {
	t.Helper()

	return durableWithGame(t, harnessGame{}, epoch, mem, taken, tune)
}

func durableWithGame(
	t *testing.T, game harnessGame, epoch uint64, mem *session.Memory, taken *numbers,
	tune func(*session.Options),
) *harness {
	t.Helper()

	h := newHarnessOf(t, game, func(o *session.Options) {
		o.StreamEpoch, o.History, o.Memory, o.ReserveSpaces = epoch, testHistory, mem, taken.reserve

		if tune != nil {
			tune(o)
		}
	})
	h.taken = taken

	return h
}

// snapshot returns the section the server's memory writes into a snapshot now, and the shard's
// current tick.
func (h *harness) snapshot(mem *session.Memory) ([]byte, world.TickNum) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return mem.Encode(), h.shard.TickNum()
}

// restart plays the death of the process and the start of the next one from a snapshot: a server
// under another stream epoch whose memory is restored from section, run to snapshotTick.
func (h *harness) restart(
	section []byte, snapshotTick world.TickNum, tune func(*session.Options),
) *harness {
	h.t.Helper()

	return h.restartWith(harnessGame{}, section, snapshotTick, nil, tune)
}

func (h *harness) restartWith(
	game harnessGame, section []byte, snapshotTick world.TickNum,
	prep func(*session.Memory), tune func(*session.Options),
) *harness {
	h.t.Helper()

	mem := session.NewMemory(0)
	require.NoError(h.t, mem.Restore(section))

	if prep != nil {
		prep(mem)
	}

	after := durableWithGame(h.t, game, 78, mem, h.taken, tune)

	for range snapshotTick {
		after.tick()
	}

	return after
}

// TestRestartKeepsTheSequenceSpace: the shard is killed and started again from its snapshot. A
// client comes back with the token it held, is told the same token under the new stream epoch, and
// sends its commands again. None runs again, and each is answered as it was.
func TestRestartKeepsTheSequenceSpace(t *testing.T) {
	t.Parallel()

	mem := session.NewMemory(0)
	before := durable(t, 77, mem, new(numbers), nil)

	first := before.open("alice", before.fresh()).join()
	first.put(1, 5)
	first.put(2, -1)
	awaitStats(t, before, func(s session.Stats) bool { return s.Admitted == 2 })
	first.awaitTick(before.tick())
	requireReply(t, first, 1, codeOK)
	requireReply(t, first, 2, codeRejected)

	first.put(3, 7)
	awaitStats(t, before, func(s session.Stats) bool { return s.Admitted == 3 })
	first.awaitTick(before.tick())
	requireReply(t, first, 3, codeOK)

	section, snapTick := before.snapshot(mem)

	after := before.restart(section, snapTick, nil)

	second := after.open("alice", first.again()).join()

	second.with(func() {
		epoch, ok := second.mirror.StreamEpoch()
		assert.True(t, ok)
		assert.Equal(t, uint64(78), epoch)
	})
	assert.Equal(t, first.token(), second.token(), "the same sequence space under the new stream epoch")

	second.put(1, 5)
	second.put(2, -1)
	second.put(3, 7)
	second.put(4, 9)
	awaitStats(t, after, func(s session.Stats) bool { return s.Replayed == 3 && s.Admitted == 1 })
	second.awaitTick(after.tick())

	requireReply(t, second, 1, codeOK)
	requireReply(t, second, 2, codeRejected)
	requireReply(t, second, 3, codeOK)
	requireReply(t, second, 4, codeOK)
	assert.Equal(t, "negative", second.repliesTo(2)[0].Message, "the game's own words, as they were first sent")

	assert.Equal(t, []uint32{0, 0, 1}, after.runs(5, 7, 9), "only the new command ran in the new process")
	assert.Equal(t, uint64(3), after.srv.Stats().Duplicate)

	// The space goes on as any space does: the same instance, again, in the same process.
	third := after.open("alice", second.again())
	requireCode(t, connect.CodeAborted, second.ended())
	third.join()
	assert.Equal(t, first.token(), third.token())
}

// TestRestartStartsOverForAClientThatHasJustStarted: after a restart, as before one, a client
// instance that has just started holds no token, whether its hello sends the field empty or leaves
// it out, and gets a sequence space of its own, in which its number 1 is a new command. The space
// the snapshot brought back for its identity goes with that: the instance that held it is told so
// when it comes back.
func TestRestartStartsOverForAClientThatHasJustStarted(t *testing.T) {
	t.Parallel()

	mem := session.NewMemory(0)
	before := durable(t, 77, mem, new(numbers), nil)

	bob := before.open("bob", before.fresh()).join()
	carol := before.open("carol", before.fresh()).join()

	bob.put(1, 6)
	carol.put(1, 7)
	awaitStats(t, before, func(s session.Stats) bool { return s.Admitted == 2 })

	tick := before.tick()
	for _, c := range []*client{bob, carol} {
		c.awaitTick(tick)
		requireReply(t, c, 1, codeOK)
	}

	section, snapTick := before.snapshot(mem)
	after := before.restart(section, snapTick, nil)

	// One new instance leaves the token field out, and one sends it with no bytes in it.
	bare := after.open("bob", clientOptions{lastStream: 77}).join()
	started := after.open("carol", after.fresh()).join()

	assert.NotEqual(t, bob.token(), bare.token())
	assert.NotEqual(t, carol.token(), started.token())

	// The space the snapshot brought back for carol went with that: the instance that held it is
	// told so when it comes back.
	carolAgain := after.open("carol", carol.again())

	requireCode(t, connect.CodeAborted, started.ended())
	carolAgain.join()
	assert.NotEqual(t, carol.token(), carolAgain.token())
	assert.NotEqual(t, started.token(), carolAgain.token())

	// Number 1 is a new command for each of them.
	bare.put(1, 16)
	carolAgain.put(1, 17)
	awaitStats(t, after, func(s session.Stats) bool { return s.Admitted == 2 })

	tick = after.tick()
	for _, c := range []*client{bare, carolAgain} {
		c.awaitTick(tick)
		requireReply(t, c, 1, codeOK)
	}

	assert.Equal(t, []uint32{1, 1}, after.runs(16, 17))
	assert.Zero(t, after.srv.Stats().Duplicate)
}

// TestRestartWithATokenTheSnapshotDoesNotHave: after a restart a token names a sequence space only
// for the identity the snapshot has it for. A space whose every command ran after the snapshot is
// not in the snapshot: its client is told another token, and what it sends again runs, for the
// first time as far as the restored state goes. A token of another identity's space, and one of
// another history, name nothing.
func TestRestartWithATokenTheSnapshotDoesNotHave(t *testing.T) {
	t.Parallel()

	mem := session.NewMemory(0)
	before := durable(t, 77, mem, new(numbers), nil)

	alice := before.open("alice", before.fresh()).join()
	alice.put(1, 5)
	awaitStats(t, before, func(s session.Stats) bool { return s.Admitted == 1 })
	alice.awaitTick(before.tick())
	requireReply(t, alice, 1, codeOK)

	section, snapTick := before.snapshot(mem)

	// Carol's first command runs after the snapshot, in a tick the restart loses.
	carol := before.open("carol", before.fresh()).join()
	carol.put(1, 8)
	awaitStats(t, before, func(s session.Stats) bool { return s.Admitted == 2 })
	carol.awaitTick(before.tick())
	requireReply(t, carol, 1, codeOK)

	after := before.restart(section, snapTick, nil)

	carolAgain := after.open("carol", carol.again()).join()
	assert.NotEqual(t, carol.token(), carolAgain.token(), "the space had no command in the snapshot")

	carolAgain.put(1, 8)
	awaitStats(t, after, func(s session.Stats) bool { return s.Admitted == 1 })
	carolAgain.awaitTick(after.tick())
	requireReply(t, carolAgain, 1, codeOK)
	assert.Equal(t, []uint32{1}, after.runs(8), "the run before it was lost with the process")

	// Bob says alice's token. It names alice's space, not one of his.
	bob := after.open("bob", alice.again()).join()
	assert.NotEqual(t, alice.token(), bob.token())

	bob.put(1, 6)
	awaitStats(t, after, func(s session.Stats) bool { return s.Admitted == 2 })
	bob.awaitTick(after.tick())
	requireReply(t, bob, 1, codeOK)

	// And alice's space is as it was.
	aliceAgain := after.open("alice", alice.again()).join()
	assert.Equal(t, alice.token(), aliceAgain.token())

	aliceAgain.put(1, 5)
	awaitStats(t, after, func(s session.Stats) bool { return s.Replayed == 1 })
	aliceAgain.awaitTick(after.tick())
	requireReply(t, aliceAgain, 1, codeOK)
	assert.Equal(t, []uint32{0, 1}, after.runs(5, 6))

	// The same memory under another history: a store that was wiped and initialized anew cannot
	// hold the same spaces, and the token of the first history names nothing here.
	elsewhere := before.restart(section, snapTick, func(o *session.Options) { o.History = testHistory + 1 })

	stranger := elsewhere.open("alice", alice.again()).join()
	assert.NotEqual(t, alice.token(), stranger.token())
}

// TestRestartKeepsTheLastWindowOfNumbers: what a restart brings back is what the shard remembered,
// the last numbers of the window with their replies, and a server whose window is narrower than
// the one the snapshot was written with keeps the newest of them.
func TestRestartKeepsTheLastWindowOfNumbers(t *testing.T) {
	t.Parallel()

	// The narrowest window a server takes, and a snapshot written with twice as wide a one.
	const (
		window = session.MinDedupeWindow
		wide   = 2 * window
		sent   = window + 40
	)

	mem := session.NewMemory(wide)
	before := durable(t, 77, mem, new(numbers), func(o *session.Options) {
		o.DedupeWindow, o.CommandRate = wide, -1
	})

	first := before.open("alice", before.fresh()).join()

	for seq := uint64(1); seq <= sent; seq++ {
		first.put(seq, int64(seq))
	}

	awaitStats(t, before, func(s session.Stats) bool { return s.Admitted == sent })
	first.awaitTick(before.tick())

	section, snapTick := before.snapshot(mem)

	// A restore into a narrower window.
	narrow := session.NewMemory(window)
	require.NoError(t, narrow.Restore(section))
	assert.Equal(t, 1, narrow.Identities())

	after := durable(t, 78, narrow, before.taken, func(o *session.Options) {
		o.DedupeWindow, o.CommandRate = window, -1
	})
	for range snapTick {
		after.tick()
	}

	second := after.open("alice", first.again()).join()
	assert.Equal(t, first.token(), second.token())

	// Number 41 is the oldest of the 128, and 40 one older.
	second.put(sent, 99)
	second.put(sent-window+1, 99)
	second.put(sent-window, 99)
	awaitStats(t, after, func(s session.Stats) bool { return s.Replayed == 2 && s.Stale == 1 })
	second.awaitTick(after.tick())

	requireReply(t, second, sent, codeOK)
	requireReply(t, second, sent-window+1, codeOK)
	requireReply(t, second, sent-window, codeExpired)
	assert.Equal(t, []uint32{0}, after.runs(99))
	assert.Zero(t, after.srv.Stats().Admitted)

	// A memory and a server must agree on the window.
	_, err := session.New(session.Options{
		Catalog: before.catalog, Builder: before.builder, Authenticator: session.DevAuthenticator{},
		StreamEpoch: 79, TickRate: testTickRate, Memory: session.NewMemory(wide),
	})
	require.ErrorContains(t, err, "the memory keeps 256 numbers")

	// And a server with a durable history has its sequence space numbers reserved by the host.
	_, err = session.New(session.Options{
		Catalog: before.catalog, Builder: before.builder, Authenticator: session.DevAuthenticator{},
		StreamEpoch: 79, TickRate: testTickRate, History: testHistory,
	})
	require.ErrorContains(t, err, "ReserveSpaces")
}

// -------------------------------------------------------------------------------------------------
// The memory's section of a snapshot
// -------------------------------------------------------------------------------------------------

// TestMemorySectionRoundTrips: the section a memory writes into a snapshot restores the same
// memory, and the same memory encodes identically regardless of identity insertion order.
func TestMemorySectionRoundTrips(t *testing.T) {
	t.Parallel()

	alice, bob := world.PlayerIdentity("alice"), world.PlayerIdentity("bob")

	memA := session.NewMemory(0)
	memA.Poison(alice, 2, 1)
	memA.Poison(bob, 3, 7)
	memA.Poison(alice, 6, 1) // newer space replaces space 2

	assert.Equal(t, 2, memA.Identities())

	section := memA.Encode()

	// Same state built in opposite identity order produces identical bytes.
	memB := session.NewMemory(0)
	memB.Poison(bob, 3, 7)
	memB.Poison(alice, 6, 1)
	assert.Equal(t, section, memB.Encode(), "the same memory is the same bytes")

	restored := session.NewMemory(0)
	require.NoError(t, restored.Restore(section))
	assert.Equal(t, 2, restored.Identities())
	assert.Equal(t, section, restored.Encode())

	// AppendEncode appends after dst's existing bytes.
	prefixed := restored.AppendEncode([]byte("head"))
	assert.Equal(t, append([]byte("head"), section...), prefixed)

	// An empty memory, and a snapshot with no session memory section.
	empty := session.NewMemory(0)
	blank := empty.Encode()
	require.NoError(t, restored.Restore(blank))
	assert.Zero(t, restored.Identities())

	require.NoError(t, restored.Restore(section))
	require.NoError(t, restored.Restore(nil))
	assert.Zero(t, restored.Identities(), "a snapshot with no section restores an empty memory")
}

// TestRestartFromASnapshotWhoseMemoryDoesNotDecode: when Restore fails on a damaged section, the
// memory stays empty so every returning client is told a new sequence space instead of risking a
// repeat, and the server that takes the memory over records its own ticks normally.
func TestRestartFromASnapshotWhoseMemoryDoesNotDecode(t *testing.T) {
	t.Parallel()

	mem := session.NewMemory(0)
	taken := new(numbers)
	before := durable(t, 77, mem, taken, nil)

	first := before.open("alice", before.fresh()).join()
	first.put(1, 5)
	awaitStats(t, before, func(s session.Stats) bool { return s.Admitted == 1 })
	first.awaitTick(before.tick())
	requireReply(t, first, 1, codeOK)

	section, snapTick := before.snapshot(mem)

	recovered := session.NewMemory(0)
	require.ErrorIs(t, recovered.Restore(section[:len(section)-1]), session.ErrMemory)
	require.Zero(t, recovered.Identities())

	after := durable(t, 78, recovered, taken, nil)
	for range snapTick {
		after.tick()
	}

	second := after.open("alice", first.again()).join()
	assert.NotEqual(t, first.token(), second.token(), "a damaged memory must not keep the client's space")

	// The server remembers normally from here on.
	second.put(1, 9)
	awaitStats(t, after, func(s session.Stats) bool { return s.Admitted == 1 })
	second.awaitTick(after.tick())
	requireReply(t, second, 1, codeOK)

	nextSection, nextTick := after.snapshot(recovered)
	next := after.restart(nextSection, nextTick, nil)

	third := next.open("alice", second.again()).join()
	assert.Equal(t, second.token(), third.token())

	third.put(1, 9)
	awaitStats(t, next, func(s session.Stats) bool { return s.Replayed == 1 })
	third.awaitTick(next.tick())
	requireReply(t, third, 1, codeOK)
	assert.Equal(t, []uint32{0}, next.runs(9))
}

// TestMemoryRejectsADamagedSection: a section that does not decode restores an empty memory and
// returns ErrMemory, whatever was in the memory before.
func TestMemoryRejectsADamagedSection(t *testing.T) {
	t.Parallel()

	alice, bob := world.PlayerIdentity("alice"), world.PlayerIdentity("bob")

	filled := session.NewMemory(0)
	filled.Poison(alice, 2, 1)
	filled.Poison(alice, 2, 2)
	filled.Poison(bob, 3, 300)

	section := filled.Encode()

	damaged := func(name string, bad []byte) {
		m := session.NewMemory(0)
		require.NoError(t, m.Restore(section), name)
		require.Equal(t, 2, m.Identities(), name)

		err := m.Restore(bad)
		require.ErrorIs(t, err, session.ErrMemory, name)
		assert.Zero(t, m.Identities(), name)

		// A subsequent valid snapshot restores the memory cleanly.
		require.NoError(t, m.Restore(section), name)
		assert.Equal(t, 2, m.Identities(), name)
	}

	// Cut short anywhere.
	for n := 1; n < len(section); n++ {
		damaged("cut", section[:n])
	}

	damaged("bytes after the last identity", append(append([]byte(nil), section...), 0))

	other := append([]byte(nil), section...)
	other[0]++
	damaged("another layout", other)

	// An identity the memory never holds anything of, and a space that is none.
	host := session.NewMemory(0).Encode()
	host[1] = 1
	host = append(host, byte(len(world.HostIdentity)))
	host = append(host, world.HostIdentity...)
	host = append(host, 1, 0, 0)
	damaged("the host's identity", host)

	none := session.NewMemory(0).Encode()
	none[1] = 1
	none = append(none, byte(len(alice)))
	none = append(none, alice...)
	none = append(none, 0, 0, 0)
	damaged("sequence space 0", none)

	// An answer to a number above the identity's highest.
	above := session.NewMemory(0).Encode()
	above[1] = 1
	above = append(above, byte(len(alice)))
	above = append(above, alice...)
	above = append(above, 2, 1, 1, 5, 9, 1, 0)
	damaged("an answer above the highest number", above)
}

// -------------------------------------------------------------------------------------------------
// Crash-loop safety: InFlight & Memory.Poison (RFC §2.6)
// -------------------------------------------------------------------------------------------------

// TestInFlightAndPoisonPillPreventsCrashLoop verifies the full crash-loop safety flow:
//   - Server.InFlight() exposes the admitted player commands (excluding host signals) while a tick
//     is running, and clears once Committed finishes.
//   - When World.Tick panics, recording InFlight() and calling Memory.Poison on restart makes
//     reconnecting clients receive REPLY_CODE_INTERNAL immediately on retry without the fatal
//     command ever re-entering the tick loop (both after a non-zero snapshot and from tick 0).
func TestInFlightAndPoisonPillPreventsCrashLoop(t *testing.T) {
	t.Parallel()

	const poisonVal = 9999

	for _, tc := range []struct {
		name        string
		preSnapshot bool
		poisonSeq   uint64
		followUpSeq uint64
	}{
		{name: "after_snapshot", preSnapshot: true, poisonSeq: 2, followUpSeq: 3},
		{name: "from_genesis_tick_0", preSnapshot: false, poisonSeq: 1, followUpSeq: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mem := session.NewMemory(0)
			before := durableWithGame(t, harnessGame{panicOnValue: poisonVal}, 77, mem, new(numbers), nil)

			first := before.open("alice", before.fresh()).join()

			var (
				section  []byte
				snapTick world.TickNum
			)

			if tc.preSnapshot {
				first.put(1, 5)
				awaitStats(t, before, func(s session.Stats) bool { return s.Admitted == 1 })
				first.awaitTick(before.tick())
				requireReply(t, first, 1, codeOK)
				assert.Empty(t, before.srv.InFlight(), "InFlight must be empty after Committed")

				section, snapTick = before.snapshot(mem)
			}

			// Alice sends the poison command that panics Update.
			wantAdmitted := before.srv.Stats().Admitted + 1

			first.put(tc.poisonSeq, poisonVal)
			awaitStats(t, before, func(s session.Stats) bool { return s.Admitted == wantAdmitted })

			// Drive the tick manually as world/server does so we can inspect InFlight on panic.
			before.srv.Poll()
			inputs := before.srv.Inputs(nil)
			inflight := before.srv.InFlight()
			require.Len(t, inflight, 1, "only player commands (not host session signals) appear in InFlight")
			assert.Equal(t, world.PlayerIdentity("alice"), inflight[0].Identity)
			assert.Equal(t, tc.poisonSeq, inflight[0].Seq)
			assert.NotZero(t, inflight[0].Space)

			_, err := before.shard.Tick(inputs...)
			require.ErrorIs(t, err, world.ErrTickPanicked)

			// Restart from the last snapshot and poison every in-flight player command.
			after := before.restartWith(
				harnessGame{panicOnValue: poisonVal},
				section,
				snapTick,
				func(m *session.Memory) {
					for _, cmd := range inflight {
						m.Poison(cmd.Identity, cmd.Space, cmd.Seq)
					}
				},
				nil,
			)

			// Alice reconnects with her existing token, keeps her sequence space, and retries the
			// poisoned command: she immediately gets REPLY_CODE_INTERNAL without crashing the shard.
			second := after.open("alice", first.again()).join()
			assert.Equal(t, first.token(), second.token())

			second.put(tc.poisonSeq, poisonVal)
			second.put(tc.followUpSeq, 12)
			awaitStats(t, after, func(s session.Stats) bool { return s.Replayed == 1 && s.Admitted == 1 })

			// Tick runs cleanly without panicking; poisoned command never entered Update.
			second.awaitTick(after.tick())
			requireReply(t, second, tc.poisonSeq, codeInternal)
			requireReply(t, second, tc.followUpSeq, codeOK)
			assert.Equal(t, []uint32{0, 1}, after.runs(poisonVal, 12))
			assert.Empty(t, after.srv.InFlight())
		})
	}
}

// -------------------------------------------------------------------------------------------------
// Sequence numbers and sequence spaces
// -------------------------------------------------------------------------------------------------

// TestSequenceNumbersEndAtTheLimit: the number of a command carries its sequence space above it,
// so it has 32 bits. The last number is taken, and one above it is answered as a number that is
// none: MALFORMED, with nothing run and nothing remembered.
func TestSequenceNumbersEndAtTheLimit(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	c := h.open("alice", h.fresh()).join()

	c.put(session.MaxSeq+1, 5)
	c.put(1<<63, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Malformed == 2 })
	c.awaitTick(h.tick())

	requireReply(t, c, session.MaxSeq+1, codeMalformed)
	requireReply(t, c, 1<<63, codeMalformed)
	assert.Equal(t, []uint32{0}, h.runs(5))

	c.put(session.MaxSeq, 6)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
	c.awaitTick(h.tick())

	requireReply(t, c, session.MaxSeq, codeOK)
	assert.Equal(t, []uint32{1}, h.runs(6))

	// The number above the limit was not taken for one below it: it is told the same again.
	c.put(session.MaxSeq+1, 7)
	awaitStats(t, h, func(s session.Stats) bool { return s.Malformed == 3 })
	c.awaitTick(h.tick())
	requireReply(t, c, session.MaxSeq+1, codeMalformed, codeMalformed)
	assert.Zero(t, h.srv.Stats().Duplicate)
}

// TestHelloWithoutTheTokenFieldStartsASpace: a hello that leaves the token field out is that of a
// client instance that holds no token, as one that sends the field with no bytes in it is. Under
// an identity that counts in a space another instance was told, it gets a space of its own, in
// which its number 1 is its own command and its numbers end at MaxSeq like any. The instance
// before it is told so when it comes back.
func TestHelloWithoutTheTokenFieldStartsASpace(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	told := h.open("alice", h.fresh()).join()
	told.put(1, 5)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 1 })
	told.awaitTick(h.tick())
	requireReply(t, told, 1, codeOK)

	bare := h.open("alice", clientOptions{})

	requireCode(t, connect.CodeAborted, told.ended())
	bare.join()

	assert.NotEqual(t, told.token(), bare.token())

	// The number 1 is the new instance's own, and a number above the limit is none.
	bare.put(1, 6)
	bare.put(session.MaxSeq+1, 7)
	awaitStats(t, h, func(s session.Stats) bool { return s.Admitted == 2 && s.Malformed == 1 })
	bare.awaitTick(h.tick())

	requireReply(t, bare, 1, codeOK)
	requireReply(t, bare, session.MaxSeq+1, codeMalformed)
	assert.Equal(t, []uint32{1, 1, 0}, h.runs(5, 6, 7))
	assert.Equal(t, uint64(1), h.srv.Stats().Restarted)

	// The first instance comes back with its token: its space is gone.
	back := h.open("alice", told.again())

	requireCode(t, connect.CodeAborted, bare.ended())
	back.join()

	assert.NotEqual(t, told.token(), back.token())
	assert.NotEqual(t, bare.token(), back.token())
}

// TestSequenceSpacesAreReservedInBlocks: a server with durable history takes the numbers of its
// sequence spaces from its host, a block at a time, and asks for the next block only when one is
// used up. It never hands out a number its memory already holds, whatever the host returns, and a
// session that needs a number the host cannot reserve is refused, not served in a space that may
// be another's.
func TestSequenceSpacesAreReservedInBlocks(t *testing.T) {
	t.Parallel()

	alice := world.PlayerIdentity("alice")

	// The restored memory holds alice's space, number 6.
	mem := session.NewMemory(0)
	mem.Poison(alice, 6, 1)

	var (
		calls atomic.Int64
		fail  atomic.Bool
		next  atomic.Uint32
		asked atomic.Uint32
	)

	// A host whose record of the numbers it reserved is behind its snapshot: it would start at 5.
	// It is told the lowest number that is free, and starts there.
	next.Store(5)

	reserve := func(from uint32) (uint32, uint32, error) {
		calls.Add(1)
		asked.Store(from)

		if fail.Load() {
			return 0, 0, errors.New("the disk is full")
		}

		first := max(next.Load(), from)
		next.Store(first + 2)

		return first, 2, nil
	}

	h := durable(t, 78, mem, new(numbers), func(o *session.Options) { o.ReserveSpaces = reserve })
	h.tick()

	require.Equal(t, int64(1), calls.Load(), "a block is reserved before the server serves")
	require.Equal(t, uint32(7), asked.Load(), "one above the highest space the snapshot brought back")

	tokens := map[string]string{}

	open := func(player string) {
		c := h.open(player, h.fresh()).join()
		tokens[string(c.token())] = player
	}

	open("bob")
	open("carol")
	assert.Equal(t, int64(1), calls.Load(), "the block of 7 and 8 has two")

	open("dave")
	assert.Equal(t, int64(2), calls.Load())
	assert.Equal(t, uint32(7), asked.Load(), "the lowest number is the same for as long as the server lives")
	require.Len(t, tokens, 3, "every space has a token of its own")

	// Alice's space is still hers.
	back := h.open("alice", h.fresh()).join()
	assert.NotContains(t, tokens, string(back.token()))

	// The block is used up and the host cannot reserve another.
	open("erin")
	open("gina")
	assert.Equal(t, int64(3), calls.Load())
	fail.Store(true)

	err := h.openError("frank", h.fresh())
	requireCode(t, connect.CodeUnavailable, err)
	require.ErrorContains(t, err, "the disk is full")

	// A session that needs no new space is served all the same.
	again := h.open("alice", back.again())
	requireCode(t, connect.CodeAborted, back.ended())
	again.join()
	assert.Equal(t, back.token(), again.token())

	// And when the host can again, so is the one that does.
	fail.Store(false)
	open("frank")
	require.Len(t, tokens, 6)

	// A host that returns numbers the memory holds, whatever it was told, is not believed: the
	// server would rather not start than number two spaces alike.
	_, err = session.New(session.Options{
		Catalog: h.catalog, Builder: h.builder, Authenticator: session.DevAuthenticator{},
		StreamEpoch: 79, TickRate: testTickRate, History: testHistory, Memory: mem,
		ReserveSpaces: func(uint32) (uint32, uint32, error) { return 5, 2, nil },
	})
	require.ErrorContains(t, err, "no number that is free")
}
