package journal_test

import (
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

func player(name string) cardinal.Identity {
	return cardinal.PlayerIdentity(name)
}

func tally(t *testing.T, shard *cardinal.Shard) Tally {
	t.Helper()

	got, ok := cardinal.GetSingleton[Tally](shard)
	require.True(t, ok)

	return got
}

func warmth(t *testing.T, shard *cardinal.Shard) uint64 {
	t.Helper()

	got, ok := cardinal.GetSingleton[Warmth](shard)
	require.True(t, ok)

	return got.Age
}

// logKinds returns what the log holds about one tick, in order.
func logKinds(t *testing.T, storage journal.Storage, tick uint64) []string {
	t.Helper()

	entries, err := journal.ReadLog(testContext(t), storage)
	require.NoError(t, err)

	var kinds []string

	for _, e := range entries {
		if e.Tick == tick && e.Kind != "header" {
			kinds = append(kinds, e.Kind)
		}
	}

	return kinds
}

// TestAbortedTickIsJournaledAndRetriedWithoutItsCommands: a tick that panics is rolled back, the
// log gets an abort marker, and the tick runs again with its commands answered as internal errors
// and its signals kept.
func TestAbortedTickIsJournaledAndRetriedWithoutItsCommands(t *testing.T) {
	t.Parallel()

	storage := journal.NewMemStorage()
	l := newLab(t)

	var aborts []cardinal.TickNum

	opts := l.options()
	opts.OnAbort = func(tick cardinal.TickNum, err error) {
		aborts = append(aborts, tick)

		var abort *cardinal.AbortError

		require.ErrorAs(t, err, &abort)
		assert.Equal(t, "lab.Counting", abort.System)
	}

	j, driver, _ := l.start(t, storage, opts)

	var ran history

	drive(t, l, driver, rand.New(rand.NewPCG(1, 1)), labMix{}, 5, &ran)

	before := tally(t, l.shard)
	require.Equal(t, uint64(5), warmth(t, l.shard), "the cache has lived since the first tick")

	inputs := []cardinal.Input{
		{Sender: player("a"), Seq: 1, Body: Bump{By: 3}},
		{Sender: cardinal.HostIdentity, Seq: 2, Body: Nudge{By: 2}},
		{Sender: player("b"), Seq: 3, Body: Poison{}},
		{Sender: player("c"), Seq: 4, Body: Bump{By: 0}},
		{Sender: player("a"), Seq: 5, Body: &Spawn{N: 2}},
		{Sender: player("a"), Seq: 6, Body: Nudge{By: 9}},
	}

	res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
	require.NoError(t, err)
	require.Equal(t, cardinal.TickNum(6), res.Tick)
	require.Equal(t, []cardinal.TickNum{6}, aborts)

	// One reply per input, in input order: the commands were refused here, the rest by the shard.
	require.Len(t, res.Replies, len(inputs))

	wantCodes := []cardinal.ReplyCode{
		cardinal.CodeInternal, cardinal.CodeOK, cardinal.CodeInternal, cardinal.CodeInternal,
		cardinal.CodeInternal, cardinal.CodeForbidden,
	}

	for i, reply := range res.Replies {
		assert.Equal(t, wantCodes[i], reply.Code, "reply %d", i)
		assert.Equal(t, inputs[i].Seq, reply.Seq, "reply %d", i)
		assert.Equal(t, inputs[i].Sender, reply.Sender, "reply %d", i)
	}

	require.ErrorIs(t, res.Replies[0].Err, cardinal.ErrTickAborted)
	assert.Equal(t, "internal error", res.Replies[0].Message)

	// The signal was applied and no command was.
	after := tally(t, l.shard)
	assert.Equal(t, before.Sum+2000, after.Sum)
	assert.Equal(t, before.Ticks+1, after.Ticks)
	assert.Empty(t, res.Changes.Spawned)
	// The abort invalidated the shard's resources, and the retry rebuilt the cache.
	assert.Equal(t, uint64(1), warmth(t, l.shard))

	require.NoError(t, j.Sync(testContext(t)))
	// The retry committed, and its commit record says with what digest.
	assert.Equal(t, []string{"record", "abort", "commit"}, logKinds(t, storage, 6))

	h := hasher{catalog: l.catalog}
	want := h.outcomeOf(t, res)

	ran.digests = append(ran.digests, res.Digest)
	ran.outcomes = append(ran.outcomes, want)
	ran.inputs = append(ran.inputs, inputs)

	drive(t, l, driver, rand.New(rand.NewPCG(2, 2)), labMix{}, 20, &ran)
	require.NoError(t, j.Sync(testContext(t)))

	// A replay gives the same tick, replies included, and so does a replay by a build in which
	// the panic no longer happens: the log says the first attempt aborted, and it is not made.
	for _, cfg := range []labConfig{{}, {defused: true}} {
		replica := newLabWith(t, cfg)
		hash := hasher{catalog: replica.catalog}
		seen := 0

		err := j.Replay(replica.shard, 1, 26, func(res cardinal.TickResult) {
			seen++

			assert.Equal(t, ran.outcomes[res.Tick], hash.outcomeOf(t, res), "tick %d", res.Tick)
		})
		require.NoError(t, err)
		require.Equal(t, 26, seen)
		require.Equal(t, l.shard.Digest(), replica.shard.Digest())
	}

	// So does a recovery.
	recovered := newLabWith(t, labConfig{defused: true})
	j2, _, recovery := recovered.start(t, storage.Crash(), recovered.options())

	assert.Equal(t, cardinal.TickNum(26), recovery.Tick)
	assert.Equal(t, l.shard.Digest(), recovered.shard.Digest())
	require.NoError(t, j2.Close(testContext(t)))
	require.NoError(t, j.Close(testContext(t)))
}

// TestSecondAbortHaltsWithThePoisonInputsInStorage: a tick that panics again without its commands
// halts the shard. The inputs that could not be run and the last committed state are in storage
// before Tick returns, where a new process finds them.
func TestSecondAbortHaltsWithThePoisonInputsInStorage(t *testing.T) {
	t.Parallel()

	storage := journal.NewMemStorage()
	l := newLab(t)

	opts := l.options()
	opts.Sync = journal.SyncNone

	_, driver, _ := l.start(t, storage, opts)

	var ran history

	drive(t, l, driver, rand.New(rand.NewPCG(1, 1)), labMix{poison: 100}, 21, &ran)

	state := l.shard.Digest()
	poison := []cardinal.Input{
		{Sender: player("a"), Seq: 41, Body: Bump{By: 5, Note: "last"}},
		{Sender: cardinal.HostIdentity, Seq: 42, Body: &Meltdown{}},
	}

	_, err := driver.Tick(cardinal.TickInput{Inputs: poison})
	require.ErrorIs(t, err, cardinal.ErrShardHalted)
	require.ErrorIs(t, err, cardinal.ErrTickAborted)

	var halt *journal.HaltError

	require.ErrorAs(t, err, &halt)
	assert.Equal(t, cardinal.TickNum(22), halt.Tick)
	require.NoError(t, halt.Durable)

	// The shard is as it was, and stays halted.
	assert.Equal(t, cardinal.TickNum(21), l.shard.TickNum())
	assert.Equal(t, state, l.shard.Digest())

	_, err = driver.Tick(cardinal.TickInput{})
	require.ErrorIs(t, err, cardinal.ErrShardHalted)
	require.ErrorIs(t, driver.Snapshot(), cardinal.ErrShardHalted)

	// Only what was synced survives the machine. The halt synced, whatever the sync policy.
	left := storage.Crash()
	assert.Equal(t, []string{"record", "abort", "abort", "halt"}, logKinds(t, left, 22))

	snapshots, err := left.Snapshots(testContext(t))
	require.NoError(t, err)
	assert.Contains(t, snapshots, uint64(21), "the last committed state is a snapshot")

	// A new process, a new shard and a new journal on what is left.
	next := newLab(t)
	j2, driver2, recovery := next.start(t, left, next.options())

	assert.Equal(t, cardinal.TickNum(21), recovery.Snapshot)
	assert.Equal(t, cardinal.TickNum(21), recovery.Tick)
	assert.Zero(t, recovery.Replayed)
	assert.Equal(t, state, next.shard.Digest())

	require.NotNil(t, recovery.Halt)
	assert.Equal(t, cardinal.TickNum(22), recovery.Halt.Tick)
	assert.Equal(t, []cardinal.Input{
		{Sender: player("a"), Seq: 41, Body: Bump{By: 5, Note: "last"}},
		{Sender: cardinal.HostIdentity, Seq: 42, Body: Meltdown{}},
	}, recovery.Halt.Inputs)

	// The shard is ready to go on, and tick 22 can be run with other inputs.
	res, err := driver2.Tick(cardinal.TickInput{Inputs: poison[:1]})
	require.NoError(t, err)
	assert.Equal(t, cardinal.TickNum(22), res.Tick)
	assert.Equal(t, cardinal.CodeOK, res.Replies[0].Code)
	require.NoError(t, driver2.Close(testContext(t)))
	require.NoError(t, j2.Err())

	// A replay across the halt gives the state the second process reached.
	replica := newLab(t)

	j3, err := journal.Open(left, replica.options())
	require.NoError(t, err)
	require.NoError(t, j3.Replay(replica.shard, 1, 22, nil))
	assert.Equal(t, next.shard.Digest(), replica.shard.Digest())
}
