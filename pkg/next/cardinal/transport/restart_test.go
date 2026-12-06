package transport_test

import (
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

const codeMalformed = cardinalv2.ReplyCode_REPLY_CODE_MALFORMED

// -------------------------------------------------------------------------------------------------
// A shard that is started again
// -------------------------------------------------------------------------------------------------

// testHistory is the history of the journal the restart tests play.
const testHistory = 0x1234

// numbers is a journal's record of the sequence space numbers its hosts have reserved: what a
// host keeps in its journal directory, and what makes a number one process handed out never come
// from the next.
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

// journaled returns a harness whose server remembers as a host with a journal makes it: it names
// a history, its sequence space numbers are reserved in the journal's record of them, and its
// memory is one the test holds, as the host does, to store it and to bring it back.
func journaled(
	t *testing.T, epoch uint64, mem *transport.Memory, taken *numbers, tune func(*transport.Options),
) *harness {
	t.Helper()

	h := newHarness(t, func(o *transport.Options) {
		o.StreamEpoch, o.History, o.Memory, o.ReserveSpaces = epoch, testHistory, mem, taken.reserve

		if tune != nil {
			tune(o)
		}
	})
	h.logging, h.taken = true, taken

	return h
}

// snapshot returns the section the server's memory writes into a snapshot now, and how many ticks
// are logged before it.
func (h *harness) snapshot(mem *transport.Memory) ([]byte, int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return mem.AppendSnapshot(nil, nil), len(h.logged)
}

// restart plays the death of the process and the start of the next one on its journal: a server
// under another stream epoch, whose memory is what a recovery makes of the snapshot's section and
// of the logged ticks from the snapshot up to kept. The ticks after kept were lost with the
// process. The new harness's shard is run to the tick the recovery reached, as a recovered shard
// is.
func (h *harness) restart(section []byte, snapshot, kept int, tune func(*transport.Options)) *harness {
	h.t.Helper()

	mem := transport.NewMemory(0)
	require.NoError(h.t, mem.Restore(section))

	h.mu.Lock()
	logged := h.logged[snapshot:kept]
	h.mu.Unlock()

	for _, res := range logged {
		mem.Replay(res)
	}

	after := journaled(h.t, 78, mem, h.taken, tune)

	for range kept {
		after.tick()
	}

	return after
}

// TestRestartKeepsTheSequenceSpaceOfAClientThatAsksForIt: the shard is killed and started again
// on its journal. A client that said it keeps its sequence space comes back with the token it
// held, is told the same token under the new stream epoch, and sends its commands again: the ones
// that ran before the snapshot the recovery started from, and the one that ran after it, which
// only the log has. None runs again, and each is answered as it was.
func TestRestartKeepsTheSequenceSpaceOfAClientThatAsksForIt(t *testing.T) {
	t.Parallel()

	mem := transport.NewMemory(0)
	before := journaled(t, 77, mem, new(numbers), nil)

	first := before.open("alice", before.keeper()).join()
	first.put(1, 5)
	first.put(2, -1)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 2 })
	first.awaitTick(before.tick())
	requireReply(t, first, 1, codeOK)
	requireReply(t, first, 2, codeRejected)

	section, snapshot := before.snapshot(mem)

	first.put(3, 7)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 3 })
	first.awaitTick(before.tick())
	requireReply(t, first, 3, codeOK)

	after := before.restart(section, snapshot, len(before.logged), nil)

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
	awaitStats(t, after, func(s transport.Stats) bool { return s.Replayed == 3 && s.Admitted == 1 })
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

// TestRestartStartsOverForAClientThatDoesNotKeepItsSpace: a recovered sequence space is only for
// the client that said it holds on to its count. A client that did not say so fails its waiting
// commands and counts from 1 after a new stream epoch, as the protocol had it before the field,
// so it must never find itself in a space that holds its numbers: it is told another token, and
// what it sends runs.
func TestRestartStartsOverForAClientThatDoesNotKeepItsSpace(t *testing.T) {
	t.Parallel()

	mem := transport.NewMemory(0)
	before := journaled(t, 77, mem, new(numbers), nil)

	// One client that sends its token and does not say that it keeps its space, one from before
	// the token, and one that keeps its space.
	plain := before.open("alice", before.fresh()).join()
	old := before.open("bob", clientOptions{}).join()
	keeper := before.open("carol", before.keeper()).join()

	plain.put(1, 5)
	old.put(1, 6)
	keeper.put(1, 7)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 3 })

	tick := before.tick()
	for _, c := range []*client{plain, old, keeper} {
		c.awaitTick(tick)
		requireReply(t, c, 1, codeOK)
	}

	section, snapshot := before.snapshot(mem)
	after := before.restart(section, snapshot, snapshot, nil)

	plainAgain := after.open("alice", plain.again()).join()
	oldAgain := after.open("bob", clientOptions{lastStream: 77}).join()

	assert.NotEqual(t, plain.token(), plainAgain.token())
	assert.NotEqual(t, old.token(), oldAgain.token())

	// A client that keeps its space and has just started holds no token: it names no space, and
	// gets one of its own.
	started := after.open("carol", after.keeper()).join()
	assert.NotEqual(t, keeper.token(), started.token())

	// The space the journal brought back for carol went with that: the instance that held it is
	// told so when it comes back.
	keeperAgain := after.open("carol", keeper.again())

	requireCode(t, connect.CodeAborted, started.ended())
	keeperAgain.join()
	assert.NotEqual(t, keeper.token(), keeperAgain.token())
	assert.NotEqual(t, started.token(), keeperAgain.token())

	// Number 1 is a new command for each of them.
	plainAgain.put(1, 15)
	oldAgain.put(1, 16)
	keeperAgain.put(1, 17)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Admitted == 3 })

	tick = after.tick()
	for _, c := range []*client{plainAgain, oldAgain, keeperAgain} {
		c.awaitTick(tick)
		requireReply(t, c, 1, codeOK)
	}

	assert.Equal(t, []uint32{1, 1, 1}, after.runs(15, 16, 17))
	assert.Zero(t, after.srv.Stats().Duplicate)
}

// TestRestartWithATokenTheJournalDoesNotHave: after a restart a token names a sequence space only
// for the identity the journal has it for. A space whose every command ran in ticks the restart
// lost is in no journal: its client is told another token, and what it sends again runs, for the
// first time as far as the journal goes. A token of another identity's space, and one of another
// history, name nothing.
func TestRestartWithATokenTheJournalDoesNotHave(t *testing.T) {
	t.Parallel()

	mem := transport.NewMemory(0)
	before := journaled(t, 77, mem, new(numbers), nil)

	alice := before.open("alice", before.keeper()).join()
	alice.put(1, 5)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 1 })
	alice.awaitTick(before.tick())
	requireReply(t, alice, 1, codeOK)

	section, snapshot := before.snapshot(mem)

	// Carol's first command runs in a tick the journal does not get to keep.
	carol := before.open("carol", before.keeper()).join()
	carol.put(1, 8)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 2 })
	carol.awaitTick(before.tick())
	requireReply(t, carol, 1, codeOK)

	after := before.restart(section, snapshot, snapshot, nil)

	carolAgain := after.open("carol", carol.again()).join()
	assert.NotEqual(t, carol.token(), carolAgain.token(), "the space had no command in the journal")

	carolAgain.put(1, 8)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Admitted == 1 })
	carolAgain.awaitTick(after.tick())
	requireReply(t, carolAgain, 1, codeOK)
	assert.Equal(t, []uint32{1}, after.runs(8), "the run before it was lost with the process")

	// Bob says alice's token. It names alice's space, not one of his.
	bob := after.open("bob", alice.again()).join()
	assert.NotEqual(t, alice.token(), bob.token())

	bob.put(1, 6)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Admitted == 2 })
	bob.awaitTick(after.tick())
	requireReply(t, bob, 1, codeOK)

	// And alice's space is as it was.
	aliceAgain := after.open("alice", alice.again()).join()
	assert.Equal(t, alice.token(), aliceAgain.token())

	aliceAgain.put(1, 5)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Replayed == 1 })
	aliceAgain.awaitTick(after.tick())
	requireReply(t, aliceAgain, 1, codeOK)
	assert.Equal(t, []uint32{0, 1}, after.runs(5, 6))

	// The same memory under another history: a journal directory that was wiped and filled anew
	// could not hold the same spaces, and a host gives its server the memory of its own history
	// only. The token of the first history names nothing here.
	elsewhere := before.restart(section, snapshot, snapshot, func(o *transport.Options) { o.History = testHistory + 1 })

	stranger := elsewhere.open("alice", alice.again()).join()
	assert.NotEqual(t, alice.token(), stranger.token())
}

// TestRestartKeepsTheLastWindowOfNumbers: what a restart brings back is what the shard remembered,
// the last numbers of the window with their replies, and a server whose window is narrower than
// the one the snapshot was written with keeps the newest of them.
func TestRestartKeepsTheLastWindowOfNumbers(t *testing.T) {
	t.Parallel()

	const (
		window = 16
		sent   = 40
	)

	mem := transport.NewMemory(0)
	before := journaled(t, 77, mem, new(numbers), func(o *transport.Options) { o.CommandRate = -1 })

	first := before.open("alice", before.keeper()).join()

	for seq := uint64(1); seq <= sent; seq++ {
		first.put(seq, int64(seq))
	}

	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == sent })
	first.awaitTick(before.tick())

	section, snapshot := before.snapshot(mem)

	// A recovery into a narrower window.
	narrow := transport.NewMemory(window)
	require.NoError(t, narrow.Restore(section))
	assert.Equal(t, 1, narrow.Identities())

	after := journaled(t, 78, narrow, before.taken, func(o *transport.Options) {
		o.DedupeWindow, o.CommandRate = window, -1
	})
	for range snapshot {
		after.tick()
	}

	second := after.open("alice", first.again()).join()
	assert.Equal(t, first.token(), second.token())

	// Number 25 is the oldest of the sixteen, and 24 one older.
	second.put(sent, 99)
	second.put(sent-window+1, 99)
	second.put(sent-window, 99)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Replayed == 2 && s.Stale == 1 })
	second.awaitTick(after.tick())

	requireReply(t, second, sent, codeOK)
	requireReply(t, second, sent-window+1, codeOK)
	requireReply(t, second, sent-window, codeExpired)
	assert.Equal(t, []uint32{0}, after.runs(99))
	assert.Zero(t, after.srv.Stats().Admitted)

	// A memory and a server must agree on the window.
	_, err := transport.New(transport.Options{
		Catalog: before.catalog, Builder: before.builder, Authenticator: transport.DevAuthenticator{},
		StreamEpoch: 79, TickRate: testTickRate, Memory: narrow,
	})
	require.ErrorContains(t, err, "the memory keeps 16 numbers")

	// And a server of a journal has its sequence space numbers reserved in it: counted from the
	// memory's highest, a number could be one that a client still holds the token of.
	_, err = transport.New(transport.Options{
		Catalog: before.catalog, Builder: before.builder, Authenticator: transport.DevAuthenticator{},
		StreamEpoch: 79, TickRate: testTickRate, History: testHistory,
	})
	require.ErrorContains(t, err, "ReserveSpaces")
}

// -------------------------------------------------------------------------------------------------
// The memory's section of a snapshot
// -------------------------------------------------------------------------------------------------

// sealed returns the number a command of a sequence space is logged under.
func sealed(space uint32, seq uint64) uint64 { return 1<<63 | uint64(space)<<32 | seq }

// TestMemorySectionRoundTrips: the section a memory writes into a snapshot restores the same
// memory, and the same memory is the same bytes whatever order it was filled in. Only the replies
// to the commands of sessions are in it.
func TestMemorySectionRoundTrips(t *testing.T) {
	t.Parallel()

	alice, bob := cardinal.PlayerIdentity("alice"), cardinal.PlayerIdentity("bob")

	ticks := []cardinal.TickResult{
		{Tick: 3, Replies: []cardinal.Reply{
			{Sender: alice, Seq: sealed(2, 1), Code: cardinal.CodeOK},
			{Sender: bob, Seq: sealed(3, 7), Code: cardinal.CodeRejected, Message: "not now"},
			// The host's own inputs and another shard's carry numbers of their own, and a signal none.
			{Sender: cardinal.HostIdentity, Seq: sealed(9, 1), Code: cardinal.CodeOK},
			{Sender: cardinal.ShardIdentity("other"), Seq: 12, Code: cardinal.CodeOK},
			{Sender: alice, Seq: 0, Code: cardinal.CodeOK},
			{Sender: alice, Seq: 4, Code: cardinal.CodeOK},
		}},
		{Tick: 4, Replies: []cardinal.Reply{
			{Sender: alice, Seq: sealed(2, 2), Code: cardinal.CodeInternal, Message: "internal error"},
		}},
		// Alice starts over in a newer space: what the older one held is gone.
		{Tick: 5, Replies: []cardinal.Reply{
			{Sender: alice, Seq: sealed(6, 1), Code: cardinal.CodeUnhandled},
			// A command of the space before, which a live server would have dropped.
			{Sender: alice, Seq: sealed(2, 3), Code: cardinal.CodeOK},
		}},
	}

	filled := transport.NewMemory(0)
	for _, res := range ticks {
		filled.Replay(res)
	}

	assert.Equal(t, 2, filled.Identities())

	section := filled.AppendSnapshot(nil, nil)

	// The same ticks with bob's replies before alice's.
	turned := transport.NewMemory(0)

	for _, res := range ticks {
		replies := append([]cardinal.Reply(nil), res.Replies...)
		slices.SortStableFunc(replies, func(a, b cardinal.Reply) int {
			return strings.Compare(string(b.Sender), string(a.Sender))
		})

		turned.Replay(cardinal.TickResult{Tick: res.Tick, Replies: replies})
	}

	assert.Equal(t, section, turned.AppendSnapshot(nil, nil), "the same memory is the same bytes")

	restored := transport.NewMemory(0)
	require.NoError(t, restored.Restore(section))
	assert.Equal(t, 2, restored.Identities())
	assert.Equal(t, section, restored.AppendSnapshot(nil, nil))

	// Appended after what the destination holds, as the journal's hook is called.
	prefixed := restored.AppendSnapshot([]byte("head"), nil)
	assert.Equal(t, append([]byte("head"), section...), prefixed)

	// A snapshot at a snapshot tick is handed the tick's result, which the memory has not seen.
	early := transport.NewMemory(0)
	early.Replay(ticks[0])
	early.Replay(ticks[1])
	assert.Equal(t, section, early.AppendSnapshot(nil, &ticks[2]), "the tick's replies are in the section")
	assert.Equal(t, section, early.AppendSnapshot(nil, nil), "and in the memory from then on")

	// An empty memory, and a snapshot from before the memory was stored.
	empty := transport.NewMemory(0)
	blank := empty.AppendSnapshot(nil, nil)
	require.NoError(t, restored.Restore(blank))
	assert.Zero(t, restored.Identities())

	require.NoError(t, restored.Restore(section))
	require.NoError(t, restored.Restore(nil))
	assert.Zero(t, restored.Identities(), "a snapshot with no section restores an empty memory")
}

// TestRestartFromASnapshotWhoseMemoryDoesNotDecode: the recovery starts from a snapshot whose
// section it cannot read, and the log after the snapshot holds a command of a sequence space that
// began before it. That tick brings nothing back: brought back, the space would be offered to its
// client as kept with its beginning forgotten, and the command the client ran before the snapshot
// would run again when it is sent again. The client is told another space, which is the truth:
// the shard does not know what it ran. The server that takes the memory over records its own
// ticks as any server does.
func TestRestartFromASnapshotWhoseMemoryDoesNotDecode(t *testing.T) {
	t.Parallel()

	mem := transport.NewMemory(0)
	taken := new(numbers)
	before := journaled(t, 77, mem, taken, nil)

	first := before.open("alice", before.keeper()).join()
	first.put(1, 5)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 1 })
	first.awaitTick(before.tick())
	requireReply(t, first, 1, codeOK)

	section, snapshot := before.snapshot(mem)

	first.put(2, 7)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 2 })
	first.awaitTick(before.tick())
	requireReply(t, first, 2, codeOK)

	before.mu.Lock()
	logged := slices.Clone(before.logged)
	before.mu.Unlock()

	// The recovery: the section is cut short, and the ticks after the snapshot are run again. The
	// last of them is run as a live tick is, and takes a snapshot.
	recovered := transport.NewMemory(0)
	require.ErrorIs(t, recovered.Restore(section[:len(section)-1]), transport.ErrMemory)

	for _, res := range logged[snapshot:] {
		recovered.Replay(res)
	}

	taken2 := recovered.AppendSnapshot(nil, &logged[len(logged)-1])
	require.Zero(t, recovered.Identities(), "a space was brought back without its beginning")

	empty := transport.NewMemory(0)
	require.NoError(t, empty.Restore(taken2))
	require.Zero(t, empty.Identities(), "the snapshot the recovery took holds such a space")

	after := journaled(t, 78, recovered, taken, nil)
	for range logged {
		after.tick()
	}

	second := after.open("alice", first.again()).join()
	assert.NotEqual(t, first.token(), second.token(), "the client was told that its space is kept")

	// The server remembers from here on: a snapshot tick stores the tick's own replies, and what
	// the client runs in its new space is there for the process after this one.
	second.put(1, 9)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Admitted == 1 })
	second.awaitTick(after.tick())
	requireReply(t, second, 1, codeOK)

	after.mu.Lock()
	live := recovered.AppendSnapshot(nil, &cardinal.TickResult{Tick: 99, Replies: []cardinal.Reply{
		{Sender: cardinal.PlayerIdentity("bob"), Seq: sealed(500, 1), Code: cardinal.CodeOK},
	}})
	after.mu.Unlock()

	stored := transport.NewMemory(0)
	require.NoError(t, stored.Restore(live))
	assert.Equal(t, 2, stored.Identities(), "alice in her new space, and the reply of the snapshot's own tick")

	next := after.restart(live, len(after.logged), len(after.logged), nil)

	third := next.open("alice", second.again()).join()
	assert.Equal(t, second.token(), third.token())

	third.put(1, 9)
	awaitStats(t, next, func(s transport.Stats) bool { return s.Replayed == 1 })
	third.awaitTick(next.tick())
	requireReply(t, third, 1, codeOK)
	assert.Equal(t, []uint32{0}, next.runs(9))
}

// TestMemoryRejectsADamagedSection: a section that does not decode restores an empty memory and
// says so, whatever was in the memory before: every identity is then told that its sequence space
// is gone, and nothing is taken for a repeat that is none. The ticks the recovery goes on to run
// again do not fill it: they hold the end of a space and not its beginning, and a space brought
// back from them would be offered to its client as kept, with the commands from before the
// snapshot forgotten.
func TestMemoryRejectsADamagedSection(t *testing.T) {
	t.Parallel()

	alice, bob := cardinal.PlayerIdentity("alice"), cardinal.PlayerIdentity("bob")

	filled := transport.NewMemory(0)
	filled.Replay(cardinal.TickResult{Tick: 9, Replies: []cardinal.Reply{
		{Sender: alice, Seq: sealed(2, 1), Code: cardinal.CodeOK},
		{Sender: alice, Seq: sealed(2, 2), Code: cardinal.CodeRejected, Message: "no"},
		{Sender: bob, Seq: sealed(3, 300), Code: cardinal.CodeOK},
	}})

	section := filled.AppendSnapshot(nil, nil)

	damaged := func(name string, bad []byte) {
		m := transport.NewMemory(0)
		require.NoError(t, m.Restore(section), name)
		require.Equal(t, 2, m.Identities(), name)

		err := m.Restore(bad)
		require.ErrorIs(t, err, transport.ErrMemory, name)
		assert.Zero(t, m.Identities(), name)

		m.Replay(cardinal.TickResult{Tick: 10, Replies: []cardinal.Reply{
			{Sender: alice, Seq: sealed(2, 3), Code: cardinal.CodeOK},
		}})
		assert.Zero(t, m.Identities(), "%s: a tick after a snapshot whose section was not read", name)

		// The next snapshot that is read makes the memory whole again.
		require.NoError(t, m.Restore(section), name)

		m.Replay(cardinal.TickResult{Tick: 10, Replies: []cardinal.Reply{
			{Sender: alice, Seq: sealed(4, 1), Code: cardinal.CodeOK},
		}})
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
	host := transport.NewMemory(0).AppendSnapshot(nil, nil)
	host[1] = 1
	host = append(host, byte(len(cardinal.HostIdentity)))
	host = append(host, cardinal.HostIdentity...)
	host = append(host, 1, 0, 0)
	damaged("the host's identity", host)

	none := transport.NewMemory(0).AppendSnapshot(nil, nil)
	none[1] = 1
	none = append(none, byte(len(alice)))
	none = append(none, alice...)
	none = append(none, 0, 0, 0)
	damaged("sequence space 0", none)

	// An answer to a number above the identity's highest.
	above := transport.NewMemory(0).AppendSnapshot(nil, nil)
	above[1] = 1
	above = append(above, byte(len(alice)))
	above = append(above, alice...)
	above = append(above, 2, 1, 1, 5, 9, 1, 0)
	damaged("an answer above the highest number", above)
}

// -------------------------------------------------------------------------------------------------
// Sequence numbers and sequence spaces
// -------------------------------------------------------------------------------------------------

// TestSequenceNumbersEndAtTheLimit: the number of a command of a client that sends the token
// field is logged with its sequence space above it, so it has 32 bits. The last number is taken,
// and one above it is answered as a number that is none: MALFORMED, with nothing run and nothing
// remembered.
func TestSequenceNumbersEndAtTheLimit(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	c := h.open("alice", h.fresh()).join()

	c.put(transport.MaxSeq+1, 5)
	c.put(1<<63, 5)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Malformed == 2 })
	c.awaitTick(h.tick())

	requireReply(t, c, transport.MaxSeq+1, codeMalformed)
	requireReply(t, c, 1<<63, codeMalformed)
	assert.Equal(t, []uint32{0}, h.runs(5))

	c.put(transport.MaxSeq, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })
	c.awaitTick(h.tick())

	requireReply(t, c, transport.MaxSeq, codeOK)
	assert.Equal(t, []uint32{1}, h.runs(6))

	// The number above the limit was not taken for one below it: it is told the same again.
	c.put(transport.MaxSeq+1, 7)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Malformed == 3 })
	c.awaitTick(h.tick())
	requireReply(t, c, transport.MaxSeq+1, codeMalformed, codeMalformed)
	assert.Zero(t, h.srv.Stats().Duplicate)
}

// clockNumber is a sequence number of the size a client that counts by its clock sends: the
// nanoseconds of a moment in 2026. The CLI's client of a shard is one.
const clockNumber = 1_796_551_987_129_124_408

// TestClientFromBeforeTheTokenCountsWithNumbersOfAnySize: a client that does not send the token
// field was taken any number but 0 before there were sequence spaces, and still is. Its numbers
// are deduplicated across its sessions as they always were: a number runs once.
func TestClientFromBeforeTheTokenCountsWithNumbersOfAnySize(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	old := h.open("alice", clientOptions{}).join()
	old.put(clockNumber, 5)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })
	old.awaitTick(h.tick())

	requireReply(t, old, clockNumber, codeOK)
	assert.Equal(t, []uint32{1}, h.runs(5))

	// Its next session is the same sequence space: the number it used is remembered there, and
	// the one after it runs.
	again := h.open("alice", clientOptions{})

	requireCode(t, connect.CodeAborted, old.ended())
	again.join()

	assert.Equal(t, old.token(), again.token())

	again.put(clockNumber, 5)
	again.put(clockNumber+1, 6)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Replayed == 1 && s.Admitted == 2 })
	again.awaitTick(h.tick())

	requireReply(t, again, clockNumber, codeOK)
	requireReply(t, again, clockNumber+1, codeOK)
	assert.Equal(t, []uint32{1, 1}, h.runs(5, 6))

	// The one bit such a client may not set is the one that marks a number the shard made: with
	// it the log would read the number as one of a sequence space.
	again.put(1<<63, 7)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Malformed == 1 })
	again.put(1<<63-1, 8)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 3 })
	again.awaitTick(h.tick())

	requireReply(t, again, 1<<63, codeMalformed)
	requireReply(t, again, 1<<63-1, codeOK)
	assert.Equal(t, []uint32{0, 1}, h.runs(7, 8))

	stats := h.srv.Stats()
	assert.Zero(t, stats.Restarted)
	assert.Zero(t, stats.Orphaned)
}

// TestSessionsOfAClientFromBeforeTheTokenShareWhatWaits: a client from before the token opens a
// session for every command, as the CLI does, and the shard is paused: the first command is taken
// and waits for a tick when the second session opens. Both sessions are one sequence space, so
// the second takes nothing from the first: both commands run in the next tick.
func TestSessionsOfAClientFromBeforeTheTokenShareWhatWaits(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", clientOptions{}).join()
	first.put(clockNumber, 7)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

	second := h.open("alice", clientOptions{})

	requireCode(t, connect.CodeAborted, first.ended())
	second.join()

	second.put(clockNumber+1, 8)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 2 })
	second.awaitTick(h.tick())

	assert.Equal(t, []uint32{1, 1}, h.runs(7, 8), "the command that waited ran, and so did the one after it")

	// The reply follows the identity: the session that is open gets both.
	requireReply(t, second, clockNumber, codeOK)
	requireReply(t, second, clockNumber+1, codeOK)

	stats := h.srv.Stats()
	assert.Zero(t, stats.Restarted)
	assert.Zero(t, stats.Orphaned)
}

// TestClientFromBeforeTheTokenTakesOverFromOneThatWasToldItsSpace: an identity counts in a
// sequence space that a client which sends the token field was told, and a client from before the
// token opens a session under it. Its numbers, of any size, do not fit beside that space's, and
// are not that instance's to be deduplicated against: it is another instance, and gets a space of
// its own, in which its numbers run. The instance before it is told so when it comes back.
func TestClientFromBeforeTheTokenTakesOverFromOneThatWasToldItsSpace(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	told := h.open("alice", h.fresh()).join()
	told.put(1, 5)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })
	told.awaitTick(h.tick())
	requireReply(t, told, 1, codeOK)

	old := h.open("alice", clientOptions{})

	requireCode(t, connect.CodeAborted, told.ended())
	old.join()

	assert.NotEqual(t, told.token(), old.token())

	// The number 1 is the new instance's own, and so is a number no sequence space has room for.
	old.put(1, 6)
	old.put(clockNumber, 7)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 3 })
	old.awaitTick(h.tick())

	requireReply(t, old, 1, codeOK)
	requireReply(t, old, clockNumber, codeOK)
	assert.Equal(t, []uint32{1, 1, 1}, h.runs(5, 6, 7))
	assert.Equal(t, uint64(1), h.srv.Stats().Restarted)

	// The first instance comes back with its token: its space is gone.
	back := h.open("alice", told.again())

	requireCode(t, connect.CodeAborted, old.ended())
	back.join()

	assert.NotEqual(t, told.token(), back.token())
	assert.NotEqual(t, old.token(), back.token())
}

// TestRestartForgetsTheSpaceOfAClientFromBeforeTheToken: a client from before the token cannot
// ask for its sequence space back, so the journal keeps nothing of it: its commands are logged
// under the numbers it sent, its space is in no snapshot, and the ticks a recovery runs again
// bring nothing of it back. After the restart it is in another space, as it was after every
// restart before the journal kept any, and a client beside it that keeps its space is in its own.
func TestRestartForgetsTheSpaceOfAClientFromBeforeTheToken(t *testing.T) {
	t.Parallel()

	alice, bob := cardinal.PlayerIdentity("alice"), cardinal.PlayerIdentity("bob")

	mem := transport.NewMemory(0)
	before := journaled(t, 77, mem, new(numbers), nil)

	early, start := before.snapshot(mem)

	old := before.open("alice", clientOptions{}).join()
	keeper := before.open("bob", before.keeper()).join()

	old.put(clockNumber, 5)
	keeper.put(1, 6)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 2 })

	tick := before.tick()
	old.awaitTick(tick)
	keeper.awaitTick(tick)
	requireReply(t, old, clockNumber, codeOK)
	requireReply(t, keeper, 1, codeOK)

	// The log has the one's number as it came, and the other's under its sequence space.
	before.mu.Lock()
	replies := slices.Clone(before.logged[len(before.logged)-1].Replies)
	before.mu.Unlock()

	under := make(map[cardinal.Identity]uint64, len(replies))
	for _, reply := range replies {
		under[reply.Sender] = reply.Seq
	}

	assert.Equal(t, uint64(clockNumber), under[alice])
	assert.Equal(t, uint64(1), under[bob]>>63, "a number with its sequence space is marked")
	assert.Equal(t, uint64(1), under[bob]&transport.MaxSeq)

	late, end := before.snapshot(mem)

	stored := transport.NewMemory(0)
	require.NoError(t, stored.Restore(late))
	assert.Equal(t, 1, stored.Identities(), "the space of the client that keeps it, and no other")

	// Once from a snapshot taken before the commands ran, whose tick is run again, and once from
	// one taken after it.
	for _, from := range []struct {
		section  []byte
		snapshot int
	}{{early, start}, {late, end}} {
		after := before.restart(from.section, from.snapshot, end, nil)

		oldAgain := after.open("alice", clientOptions{lastStream: 77}).join()
		keeperAgain := after.open("bob", keeper.again()).join()

		assert.NotEqual(t, old.token(), oldAgain.token())
		assert.Equal(t, keeper.token(), keeperAgain.token())

		// What the one sends again runs, and what the other sends again is answered from memory.
		oldAgain.put(clockNumber, 5)
		keeperAgain.put(1, 6)
		awaitStats(t, after, func(s transport.Stats) bool { return s.Admitted == 1 && s.Replayed == 1 })

		ran := after.tick()
		oldAgain.awaitTick(ran)
		keeperAgain.awaitTick(ran)

		requireReply(t, oldAgain, clockNumber, codeOK)
		requireReply(t, keeperAgain, 1, codeOK)
		assert.Equal(t, []uint32{1, 0}, after.runs(5, 6))
	}
}

// TestSequenceSpacesAreReservedInBlocks: a server with a journal takes the numbers of its
// sequence spaces from its host, a block at a time, and asks for the next block only when one is
// used up. It never hands out a number its memory already holds, whatever the host returns, and a
// session that needs a number the host cannot reserve is refused, not served in a space that may
// be another's.
func TestSequenceSpacesAreReservedInBlocks(t *testing.T) {
	t.Parallel()

	alice := cardinal.PlayerIdentity("alice")

	// The journal brought back alice's space, number 6.
	mem := transport.NewMemory(0)
	mem.Replay(cardinal.TickResult{Tick: 1, Replies: []cardinal.Reply{
		{Sender: alice, Seq: sealed(6, 1), Code: cardinal.CodeOK},
	}})

	var (
		calls atomic.Int64
		fail  atomic.Bool
		next  atomic.Uint32
		asked atomic.Uint32
	)

	// A host whose record of the numbers it reserved is behind its journal: it would start at 5.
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

	h := journaled(t, 78, mem, new(numbers), func(o *transport.Options) { o.ReserveSpaces = reserve })
	h.tick()

	require.Equal(t, int64(1), calls.Load(), "a block is reserved before the server serves")
	require.Equal(t, uint32(7), asked.Load(), "one above the highest space the journal brought back")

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
	keeper := h.keeper()
	back := h.open("alice", keeper).join()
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
	_, err = transport.New(transport.Options{
		Catalog: h.catalog, Builder: h.builder, Authenticator: transport.DevAuthenticator{},
		StreamEpoch: 79, TickRate: testTickRate, History: testHistory, Memory: mem,
		ReserveSpaces: func(uint32) (uint32, uint32, error) { return 5, 2, nil },
	})
	require.ErrorContains(t, err, "no number that is free")
}
