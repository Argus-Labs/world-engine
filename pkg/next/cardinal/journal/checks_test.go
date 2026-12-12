package journal_test

import (
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// TestRecoveryCountsHowEachTickWasChecked: every tick a recovery runs is verified, reconstructed
// or unverified, and the three add up to Replayed. The last record of a log whose commit record
// was cut off is run again as a live tick: reconstructed when the recovering build wrote it, and
// unverified when another build did. The review found that rerun counted in Replayed and in
// nothing else, so a recovery under another module configuration reported Unverified 0.
func TestRecoveryCountsHowEachTickWasChecked(t *testing.T) {
	t.Parallel()

	const ticks = labEvery + 5

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)

	written := live.options()
	written.ModuleConfig = []byte("difficulty=1")

	j, driver, _ := live.start(t, storage, written)

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(17, 71)), labMix{poison: 100}, ticks, &ran)
	require.NoError(t, j.Sync(ctx))

	closed := storage.Crash()
	open := closed.Clone()
	require.Equal(t, cardinal.TickNum(ticks), cutLastCommit(t, open))
	require.NoError(t, j.Close(ctx))

	recoverWith := func(storage *journal.MemStorage, config string) journal.Recovery {
		l := newLab(t)

		opts := l.options()
		opts.ModuleConfig = []byte(config)

		again, recovery := startOn(t, l, storage.Clone(), opts)

		require.Equal(t, ran.digests[ticks], l.shard.Digest())
		require.Equal(t, recovery.Replayed, recovery.Ticks(), "the counts add up to the ticks replayed")
		require.NoError(t, again.Close(ctx))

		return recovery
	}

	for _, c := range []struct {
		name    string
		storage *journal.MemStorage
		config  string
		rerun   bool
		want    journal.Checks
	}{
		{"the writing build, its last commit record kept", closed, "difficulty=1", false, journal.Checks{Verified: 5}},
		{"the writing build, its last commit record lost", open, "difficulty=1", true,
			journal.Checks{Verified: 4, Reconstructed: 1}},
		{"another configuration, the last commit record kept", closed, "difficulty=2", false,
			journal.Checks{Unverified: 5}},
		{"another configuration, the last commit record lost", open, "difficulty=2", true,
			journal.Checks{Unverified: 5}},
	} {
		recovery := recoverWith(c.storage, c.config)

		assert.Equal(t, c.rerun, recovery.Rerun, c.name)
		assert.Equal(t, 5, recovery.Replayed, c.name)
		assert.Equal(t, c.want, recovery.Checks, c.name)
	}
}

// TestAuditCountsHowEachTickWasChecked: a replay reports, beside its error, how each tick of the
// range was checked. A log that ends before its last tick's commit record has an open tail, which
// the replay runs and cannot check; a log another build wrote is replayed unchecked; and neither
// is the same as a replay that checked every tick.
func TestAuditCountsHowEachTickWasChecked(t *testing.T) {
	t.Parallel()

	const ticks = 2*labEvery + 3

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(23, 32)), labMix{poison: 100, whistle: 30}, ticks, &ran)
	require.NoError(t, j.Sync(ctx))

	closed := storage.Crash()
	open := closed.Clone()
	require.Equal(t, cardinal.TickNum(ticks), cutLastCommit(t, open))
	require.NoError(t, j.Close(ctx))

	audit := func(storage *journal.MemStorage, config string, from cardinal.TickNum) journal.Audit {
		l := newLab(t)

		opts := l.options()
		opts.ModuleConfig = []byte(config)

		reader, err := journal.Open(storage.Clone(), opts)
		require.NoError(t, err)

		seen := 0

		report, err := reader.Audit(l.shard, from, ticks, func(cardinal.TickResult) { seen++ })
		require.NoError(t, err)
		require.Equal(t, ran.digests[ticks], l.shard.Digest())
		require.Equal(t, seen, report.Ticks(), "every tick handed to onTick is counted once")
		require.NoError(t, reader.Close(ctx))

		return report
	}

	assert.Equal(t, journal.Audit{Verified: ticks}, audit(closed, "", 1))
	assert.Equal(t, journal.Audit{Verified: ticks - labEvery}, audit(closed, "", labEvery+1),
		"a range counts its own ticks, not the ones from the snapshot before it")
	assert.Equal(t, journal.Audit{Verified: ticks - 1, Reconstructed: 1, OpenTail: ticks}, audit(open, "", 1))
	assert.Equal(t, journal.Audit{Unverified: ticks}, audit(closed, "other", 1))
	assert.Equal(t, journal.Audit{Unverified: ticks, OpenTail: ticks}, audit(open, "other", 1))
}

// startOn opens a journal on storage and recovers a lab's shard from it.
func startOn(t *testing.T, l *lab, storage journal.Storage, opts journal.Options) (*journal.Journal, journal.Recovery) {
	t.Helper()

	j, err := journal.Open(storage, opts)
	require.NoError(t, err)

	recovery, err := j.Recover(l.shard)
	require.NoError(t, err)

	return j, recovery
}
