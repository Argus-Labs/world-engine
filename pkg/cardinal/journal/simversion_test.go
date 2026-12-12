package journal_test

import (
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/journal"
)

// versionA and versionB stand for the simulation versions of two builds of the lab. A host derives
// its version from the game's executable.
var (
	versionA = sha256.Sum256([]byte("build A"))
	versionB = sha256.Sum256([]byte("build B"))
)

// refusedBumps is two ticks of one bump of zero each, which every build of the lab refuses. Build A
// says "nothing to add"; build B, its systems changed, says something else and computes the same
// state.
func refusedBumps(tb testing.TB, driver *journal.Driver, from uint64) {
	tb.Helper()

	for seq := from; seq < from+2; seq++ {
		res, err := driver.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
			{Sender: player("lee"), Seq: seq, Body: Bump{By: 0}},
		}})
		require.NoError(tb, err)
		require.Equal(tb, cardinal.CodeRejected, res.Replies[0].Code)
	}
}

// buildB is a lab whose refusal differs from build A's, with build B's options.
func buildB(t *testing.T, version [32]byte) (*lab, journal.Options) {
	t.Helper()

	b := newLabWith(t, labConfig{refusal: "a different answer"})

	opts := b.options()
	opts.SimVersion = version

	return b, opts
}

// TestRecoverRefusesHistoryOfAnotherSimulationVersion is the review's F1 probe on the journal: a
// build A syncs two ticks and is killed; a build B with the same schema, schedule and module
// configuration, whose systems answer the same commands otherwise, recovers that log.
//
// B reaches every digest A logged, so no check of the state can tell the builds apart. It used to
// recover its own answers to A's commands; the commit records hold A's answers to the lab's
// durable command, and B, as far as any check can tell A's build, diverges where it answers
// otherwise. Knowing its simulation version, B refuses the history before that, says what to do
// and writes nothing. The way through works: A recovers and stops cleanly, and B starts from A's
// last snapshot. A replay by B is not refused, and counts A's ticks as unverified.
func TestRecoverRefusesHistoryOfAnotherSimulationVersion(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()

	a := newLab(t)
	optsA := a.options()
	optsA.SimVersion = versionA

	ja, da, _ := a.start(t, storage, optsA)
	refusedBumps(t, da, 1)
	require.NoError(t, ja.Sync(ctx))

	killed := storage.Crash()

	require.NoError(t, ja.Close(ctx))

	// B without a version: no digest tells it from A, and its first answer does.
	unknown, opts := buildB(t, [32]byte{})

	j, err := journal.Open(killed.Clone(), opts)
	require.NoError(t, err)

	_, err = j.Recover(unknown.shard)

	var diverged *journal.DivergenceError

	require.ErrorAs(t, err, &diverged)
	assert.Equal(t, cardinal.TickNum(1), diverged.Tick)
	assert.Zero(t, diverged.Want, "every digest matches")
	assert.Contains(t, diverged.Reason, `the log has rejected "nothing to add"`)
	require.NoError(t, j.Close(ctx))

	// B with its version refuses, whether or not the last commit record made it to storage.
	open := killed.Clone()
	require.Equal(t, cardinal.TickNum(2), cutLastCommit(t, open))

	for _, left := range []*journal.MemStorage{killed, open} {
		before := contentsOf(t, left).summary()

		b, optsB := buildB(t, versionB)

		jb, err := journal.Open(left, optsB)
		require.NoError(t, err)

		_, err = jb.Recover(b.shard)
		require.ErrorIs(t, err, journal.ErrSimVersion)

		var refused *journal.SimVersionError

		require.ErrorAs(t, err, &refused)
		assert.Equal(t, journal.SimVersionError{Tick: 1, Logged: versionA, Running: versionB}, *refused)
		require.ErrorContains(t, err, "stop it cleanly")
		assert.Equal(t, before, contentsOf(t, left).summary(), "a refused recovery writes nothing")
	}

	// A replay by B runs A's ticks unchecked, and says so.
	b, optsB := buildB(t, versionB)

	reader, err := journal.Open(killed.Clone(), optsB)
	require.NoError(t, err)

	audit, err := reader.Audit(b.shard, 1, 2, nil)
	require.NoError(t, err)
	assert.Equal(t, journal.Audit{Unverified: 2}, audit)
	require.NoError(t, reader.Close(ctx))

	// The upgrade: A recovers what it wrote, every tick checked, and stops cleanly.
	again := newLab(t)
	_, dA, recovery := again.start(t, killed, optsA)
	assert.Equal(t, journal.Checks{Verified: 2}, recovery.Checks)
	require.NoError(t, dA.Close(ctx))

	// B starts from A's snapshot, with nothing to replay, and logs history of its own.
	upgraded, optsB := buildB(t, versionB)
	jB, dB, recovery := upgraded.start(t, killed, optsB)

	assert.Equal(t, cardinal.TickNum(2), recovery.Snapshot)
	assert.Equal(t, versionA, recovery.SnapshotVersion)
	assert.Zero(t, recovery.Replayed)
	refusedBumps(t, dB, 3)
	require.NoError(t, jB.Sync(ctx))

	// Killed in turn, B recovers its own history and checks every tick of it.
	mine := killed.Crash()

	require.NoError(t, jB.Close(ctx))

	recovered, optsB := buildB(t, versionB)
	jR, recovery := startOn(t, recovered, mine, optsB)

	assert.Equal(t, journal.Checks{Verified: 2}, recovery.Checks)
	assert.Equal(t, versionA, recovery.SnapshotVersion)
	assert.Equal(t, upgraded.shard.Digest(), recovered.shard.Digest())
	require.NoError(t, jR.Close(ctx))

	// A build that knows its version takes nothing from one that did not know its own.
	unversioned := journal.NewMemStorage()
	u := newLab(t)
	ju, du, _ := u.start(t, unversioned, u.options())
	refusedBumps(t, du, 1)
	require.NoError(t, ju.Sync(ctx))

	versioned := newLab(t)

	jv, err := journal.Open(unversioned.Crash(), optsA)
	require.NoError(t, err)

	_, err = jv.Recover(versioned.shard)

	var refused *journal.SimVersionError

	require.ErrorAs(t, err, &refused)
	assert.Equal(t, [32]byte{}, refused.Logged)
	require.NoError(t, ju.Close(ctx))
}

// TestHaltedTickLetsAnotherVersionThrough: a tick that aborted twice is not run by a recovery, only
// reported with its inputs, so it does not stop a build of another version from starting. That
// build is usually the one that fixes what made the tick abort.
func TestHaltedTickLetsAnotherVersionThrough(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()

	a := newLab(t)
	optsA := a.options()
	optsA.SimVersion = versionA

	ja, da, _ := a.start(t, storage, optsA)
	refusedBumps(t, da, 1)

	_, err := da.Tick(cardinal.TickInput{Inputs: []cardinal.Input{{Sender: cardinal.HostIdentity, Body: Meltdown{}}}})

	var halt *journal.HaltError

	require.ErrorAs(t, err, &halt)
	require.NoError(t, halt.Durable)

	left := storage.Crash()

	require.NoError(t, ja.Close(ctx))

	fixed := newLabWith(t, labConfig{defused: true})
	opts := fixed.options()
	opts.SimVersion = versionB

	j, recovery := startOn(t, fixed, left, opts)

	require.NotNil(t, recovery.Halt)
	assert.Equal(t, cardinal.TickNum(3), recovery.Halt.Tick)
	assert.Equal(t, cardinal.TickNum(2), recovery.Tick)
	assert.Equal(t, versionA, recovery.SnapshotVersion)
	require.NoError(t, j.Close(ctx))
}
