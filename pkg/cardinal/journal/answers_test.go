package journal_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
)

// TestRecoveryAnswersWhatTheLogRecords is the review's reply-only control (answers-memory.log). A
// build A answers a durable command, syncs that tick and the one after it, and is killed. A build
// B has A's schema and schedule and answers the command otherwise, with the same state: it reaches
// every digest A logged. A host rebuilds its sessions' sequence memory from the ticks a recovery
// runs (transport.Memory.Replay), and answers a client that sends the command again from there.
//
// B used to recover its own answer, and its memory told the client what A never said. The commit
// record now holds the reply A gave, and:
//
//   - B under another module configuration, another build to the journal, recovers A's answer:
//     the memory it rebuilds is, byte for byte, the one A's own recovery rebuilds, and the ticks
//     count as unverified;
//   - B under A's configuration, which neither the schema hash nor the config hash tells from A,
//     diverges at the tick, where only the answer differs;
//   - a replay does the same.
func TestRecoveryAnswersWhatTheLogRecords(t *testing.T) {
	t.Parallel()

	// The number a session hands a command to the shard under: the client's number with its
	// sequence space above it, as transport.Memory reads it back.
	const seq = 1<<63 | 1<<32 | 1

	ctx := testContext(t)
	storage := journal.NewMemStorage()

	a := newLab(t)
	written := a.options()
	written.ModuleConfig = []byte("a")

	ja, driver, _ := a.start(t, storage, written)

	res, err := driver.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: player("lee"), Seq: seq, Body: Bump{}},
	}})
	require.NoError(t, err)
	require.Equal(t, "nothing to add", res.Replies[0].Message)

	_, err = driver.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	require.NoError(t, ja.Sync(ctx))

	killed := storage.Crash()

	require.NoError(t, ja.Close(ctx))

	// recoverAs recovers a copy of the killed log with a build and a configuration, and returns
	// what a host would have: the answer tick 1 gives the command, and the sequence memory.
	recoverAs := func(l *lab, config string) (journal.Recovery, string, []byte, error) {
		opts := l.options()
		opts.ModuleConfig = []byte(config)

		memory := transport.NewMemory(0)
		answer := ""

		opts.OnRecoveredTick = func(res cardinal.TickResult) {
			memory.Replay(res)

			if res.Tick == 1 {
				answer = res.Replies[0].Message
			}
		}

		j, err := journal.Open(killed.Clone(), opts)
		require.NoError(t, err)

		recovery, err := j.Recover(l.shard)
		require.NoError(t, j.Close(ctx))

		return recovery, answer, memory.AppendSnapshot(nil, nil), err
	}

	_, answer, remembered, err := recoverAs(newLab(t), "a")
	require.NoError(t, err)
	require.Equal(t, "nothing to add", answer)

	otherwise := labConfig{refusal: "a different answer"}

	// Another configuration: another build's history, run unchecked, with A's answers.
	recovery, answer, memory, err := recoverAs(newLabWith(t, otherwise), "b")
	require.NoError(t, err)
	assert.Equal(t, journal.Checks{Unverified: 2}, recovery.Checks)
	assert.Equal(t, "nothing to add", answer, "the answer the log records, which the client was given")
	assert.Equal(t, remembered, memory, "the sequence memory A's own recovery rebuilds")

	// A's configuration: only the answer tells B from A, and the answer diverges.
	_, _, _, err = recoverAs(newLabWith(t, otherwise), "a")

	var diverged *journal.DivergenceError

	require.ErrorAs(t, err, &diverged)
	assert.Equal(t, cardinal.TickNum(1), diverged.Tick)
	assert.Zero(t, diverged.Want, "the state did not diverge")
	assert.Zero(t, diverged.Got, "the state did not diverge")
	assert.Contains(t, diverged.Reason, `"nothing to add"`)
	assert.Contains(t, diverged.Reason, `"a different answer"`)

	// A replay goes the same two ways.
	replayAs := func(config string) (journal.Audit, string, error) {
		opts := newLab(t).options()
		opts.ModuleConfig = []byte(config)

		reader, err := journal.Open(killed.Clone(), opts)
		require.NoError(t, err)

		replayed := ""
		audit, err := reader.Audit(newLabWith(t, otherwise).shard, 1, 2, func(res cardinal.TickResult) {
			if res.Tick == 1 {
				replayed = res.Replies[0].Message
			}
		})
		require.NoError(t, reader.Close(ctx))

		return audit, replayed, err
	}

	audit, answer, err := replayAs("b")
	require.NoError(t, err)
	assert.Equal(t, journal.Checks{Unverified: 2}, audit.Checks)
	assert.Zero(t, audit.OpenTail)
	assert.Equal(t, "nothing to add", answer)

	_, _, err = replayAs("a")
	require.ErrorAs(t, err, &diverged)
	assert.Equal(t, cardinal.TickNum(1), diverged.Tick)
}

// TestCommitRecordHoldsTheRepliesToDurableCommands: a tick's commit record holds the reply the tick
// gave to every input whose body is the durable command, whatever the reply says, and no other
// reply. A tick that aborted and ran again without its commands answered each of them internal,
// and its commit record says so.
func TestCommitRecordHoldsTheRepliesToDurableCommands(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	l := newLab(t)

	opts := l.options()
	opts.SnapshotEvery = 1_000

	j, driver, _ := l.start(t, storage, opts)

	ticks := [][]cardinal.Input{
		{
			{Sender: player("a"), Seq: 1, Body: Bump{By: 2}},
			{Sender: player("a"), Seq: 2, Body: treeOf(2)},
			{Sender: player("b"), Seq: 1, Body: &Bump{}},
			{Sender: cardinal.HostIdentity, Body: Nudge{By: 1}},
			{Sender: player("b"), Seq: 2, Body: (*Bump)(nil)},
		},
		{{Sender: player("a"), Seq: 3, Body: treeOf(1)}},
		{
			{Sender: player("a"), Seq: 4, Body: Poison{}},
			{Sender: player("b"), Seq: 3, Body: Bump{By: 5}},
		},
	}

	for _, inputs := range ticks {
		_, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
		require.NoError(t, err)
	}

	require.NoError(t, j.Sync(ctx))

	entries, err := journal.ReadLog(ctx, storage)
	require.NoError(t, err)

	commits := map[uint64][]string{}

	for _, e := range entries {
		if e.Kind == "commit" {
			commits[e.Tick] = e.Replies
		}
	}

	assert.Equal(t, map[uint64][]string{
		1: {"0 ok ", "2 rejected nothing to add", "4 unknown input body is a nil pointer"},
		2: nil,
		3: {"1 internal internal error"},
	}, commits)
	require.NoError(t, j.Close(ctx))
}

// TestCommitRecordLongerThanTheLogHoldsStopsTheJournal: replies to durable commands that would
// make a commit record longer than an entry of the log can be fail the journal, before any of the
// record is written: a reader would take the entry for the torn end of its segment, and lose what
// follows it. The journal takes nothing after that, and its driver takes no last snapshot. The
// replies share one message, so the test holds a megabyte and not a gigabyte.
func TestCommitRecordLongerThanTheLogHoldsStopsTheJournal(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	l := newLab(t)

	opts := l.options()
	opts.SnapshotEvery = 1_000

	j, driver, _ := l.start(t, storage, opts)

	_, err := driver.Tick(cardinal.TickInput{
		Inputs: []cardinal.Input{{Sender: player("a"), Seq: 1, Body: Bump{By: 1}}},
	})
	require.NoError(t, err)

	snapshots, err := storage.Snapshots(ctx)
	require.NoError(t, err)

	message := strings.Repeat("x", 1<<20)
	inputs := make([]cardinal.Input, 1<<10)
	replies := make([]cardinal.Reply, len(inputs))

	for i := range inputs {
		inputs[i] = cardinal.Input{Sender: player("a"), Seq: uint64(i) + 2, Body: Bump{}}
		replies[i] = cardinal.Reply{Code: cardinal.CodeRejected, Message: message}
	}

	err = j.CommitTick(2, 0, inputs, replies)
	require.ErrorIs(t, err, journal.ErrFailed)
	require.ErrorContains(t, err, "the commit record of tick 2 would take")
	require.ErrorIs(t, j.Err(), journal.ErrFailed)

	_, err = driver.Tick(cardinal.TickInput{})
	require.ErrorIs(t, err, journal.ErrFailed, "the journal takes nothing after the tick")
	require.ErrorIs(t, driver.Close(ctx), journal.ErrFailed)

	after, err := storage.Snapshots(ctx)
	require.NoError(t, err)
	assert.Equal(t, snapshots, after, "no last snapshot")

	entries, err := journal.ReadLog(ctx, storage)
	require.NoError(t, err)

	var commits []uint64

	for _, e := range entries {
		if e.Kind == "commit" {
			commits = append(commits, e.Tick)
		}
	}

	assert.Equal(t, []uint64{1}, commits)
}

// TestCommitLenIsWhatIsWritten: the length the journal checks a commit record against before it
// writes it is the length it writes.
func TestCommitLenIsWhatIsWritten(t *testing.T) {
	t.Parallel()

	replies := []cardinal.Reply{
		{Code: cardinal.CodeOK},
		{Code: cardinal.CodeRejected, Message: strings.Repeat("m", 127)},
		{Code: cardinal.CodeRejected, Message: strings.Repeat("m", 128)},
		{Code: cardinal.CodeInternal, Message: strings.Repeat("m", 20_000)},
	}
	many := make([]cardinal.Reply, 300)

	for _, c := range []struct {
		tick    uint64
		durable []int
		replies []cardinal.Reply
	}{
		{tick: 0},
		{tick: 127, durable: []int{0}, replies: replies},
		{tick: 128, durable: []int{0, 1, 2, 3}, replies: replies},
		{tick: 1 << 63, durable: []int{2, 3}, replies: replies},
		{tick: 1<<64 - 1, durable: []int{127, 128, 299}, replies: many},
	} {
		checked, written := journal.CommitLen(c.tick, c.durable, c.replies)
		assert.Equal(t, written, checked, "tick %d, durable %v", c.tick, c.durable)
	}
}

// TestCommitRecordAllocatesNothing: logging a tick's replies to durable commands with its commit
// record allocates nothing on the tick loop, once the journal's buffers have grown.
func TestCommitRecordAllocatesNothing(t *testing.T) {
	inputs := []cardinal.Input{
		{Sender: player("a"), Seq: 1, Body: Bump{By: 3, Note: "note"}},
		{Sender: player("b"), Seq: 2, Body: &Spawn{N: 2}},
		{Sender: player("c"), Seq: 3, Body: &Bump{}},
		{Sender: cardinal.HostIdentity, Body: Nudge{By: 1}},
	}
	replies := []cardinal.Reply{
		{Code: cardinal.CodeOK},
		{Code: cardinal.CodeOK},
		{Code: cardinal.CodeRejected, Message: "nothing to add"},
		{Code: cardinal.CodeOK},
	}

	require.Zero(t, logAllocs(t, inputs, replies))
}
