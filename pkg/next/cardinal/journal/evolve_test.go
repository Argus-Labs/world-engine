package journal_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	evolvenew "github.com/argus-labs/world-engine/pkg/next/cardinal/journal/internal/evolve/after"
	evolveold "github.com/argus-labs/world-engine/pkg/next/cardinal/journal/internal/evolve/before"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

const (
	evolveEvery = 8
	// The old build is killed after evolveOldTicks ticks, part way to its next snapshot, so that
	// the new build has both a snapshot to carry over and log to replay.
	evolveOldTicks = 2*evolveEvery + 5
	evolveNewTicks = evolveOldTicks + 10
	evolvePlayers  = 3
)

// build is one build of the evolving shard with its lock and catalog.
type build struct {
	shard   *cardinal.Shard
	lock    *wire.Lock
	catalog *wire.Catalog
}

func (b *build) options() journal.Options {
	return journal.Options{
		Catalog: b.catalog, Lock: string(b.lock.Format()), SnapshotEvery: evolveEvery, KeepSnapshots: -1,
	}
}

func (b *build) start(
	t *testing.T, storage journal.Storage, opts journal.Options,
) (*journal.Journal, *journal.Driver, journal.Recovery) {
	t.Helper()

	j, err := journal.Open(storage, opts)
	require.NoError(t, err)

	recovery, err := j.Recover(b.shard)
	require.NoError(t, err)

	driver, err := journal.NewDriver(j, b.shard)
	require.NoError(t, err)

	return j, driver, recovery
}

// oldBuild is the build that writes: its lock is a new one.
func oldBuild(t *testing.T) *build {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, evolveold.Module())
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	lock := wire.NewLock(schema)

	catalog, err := wire.Bind(shard.Schema(), lock)
	require.NoError(t, err)

	return &build{shard: shard, lock: lock, catalog: catalog}
}

// newBuild is the build that recovers: its lock is the old build's, updated the way `world gen`
// updates a checked-in lock when the types change.
func newBuild(t *testing.T, old *wire.Lock) *build {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, evolvenew.Module())
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	lock, findings := old.Update(schema)
	require.False(t, wire.Breaking(findings), "%v", findings)
	require.NotEqual(t, old.Hash(), lock.Hash(), "the schema changed")

	catalog, err := wire.Bind(shard.Schema(), lock)
	require.NoError(t, err)

	return &build{shard: shard, lock: lock, catalog: catalog}
}

// evolveAward is the award of a tick: who gets it, and how much.
func evolveAward(tick int) (cardinal.Identity, uint64, uint64) {
	return cardinal.PlayerIdentity(fmt.Sprintf("p%d", tick%evolvePlayers)), uint64(1 + tick%4), uint64(tick % 2)
}

// evolveRow is what the new build should hold for one player.
type evolveRow struct {
	points uint64
	streak uint32
	badge  bool
}

// evolveOracle works out every player's row after a number of ticks, from the awards alone: the
// old build's rules up to the tick the new build took over from a snapshot, and the new build's
// rules after it.
func evolveOracle(ticks, carriedOver int) map[cardinal.Identity]evolveRow {
	rows := make(map[cardinal.Identity]evolveRow)

	for tick := 1; tick <= ticks; tick++ {
		who, points, bonus := evolveAward(tick)
		row := rows[who]

		switch {
		case tick <= carriedOver:
			// Run by the old build, and carried over in its snapshot: points and nothing else.
			row.points += points
		case tick <= evolveOldTicks:
			// Logged by the old build, which knew no bonus, and replayed by the new one.
			row.points += points
			row.streak++
			row.badge = row.badge || row.points >= evolvenew.BadgeAt
		default:
			row.points += points + bonus
			row.streak++
			row.badge = row.badge || row.points >= evolvenew.BadgeAt
		}

		rows[who] = row
	}

	return rows
}

// evolveRows reads every player's row out of a shard of the new build.
func evolveRows(t *testing.T, shard *cardinal.Shard) map[cardinal.Identity]evolveRow {
	t.Helper()

	scores, ok := shard.View().TableByName("evolve.Score")
	require.True(t, ok)

	rows := make(map[cardinal.Identity]evolveRow)

	for _, e := range scores.Entities() {
		score, found := cardinal.Get[evolvenew.Score](shard, e)
		require.True(t, found)

		_, badge := cardinal.Get[evolvenew.Badge](shard, e)
		rows[shard.Owner(e)] = evolveRow{points: score.Points, streak: score.Streak, badge: badge}
	}

	return rows
}

// TestRecoverAcrossASchemaChange: a build writes snapshots and log and is killed; the next build
// has a field more in a component, a field more in a command and a table more, and recovers.
//
// The old lock travels inside every snapshot, so the new build needs nothing but its own lock:
// the snapshot is loaded through wire.DecodeStateFrom, with the new field zero and the new table
// empty, and the log after it is replayed by the new build's systems. The old build's digests
// cannot be checked against, since the two builds' states are of different types, so those ticks
// are replayed unverified, and counted.
func TestRecoverAcrossASchemaChange(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()

	// The old build runs, and is killed.
	old := oldBuild(t)
	j, driver, _ := old.start(t, storage, old.options())
	oldDigests := []uint64{old.shard.Digest()}

	for tick := 1; tick <= evolveOldTicks; tick++ {
		who, points, _ := evolveAward(tick)

		res, err := driver.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
			{Sender: who, Seq: uint64(tick), Body: evolveold.Award{Points: points}},
		}})
		require.NoError(t, err)

		oldDigests = append(oldDigests, res.Digest)
	}

	require.NoError(t, j.Sync(ctx))

	killed := storage.Clone()

	require.NoError(t, driver.Close(ctx))

	// The new build recovers what the old one left.
	recovered := newBuild(t, old.lock)
	second := killed.Clone()
	j2, driver2, recovery := recovered.start(t, second, recovered.options())

	assert.Equal(t, cardinal.TickNum(2*evolveEvery), recovery.Snapshot)
	assert.True(t, recovery.Migrated)
	assert.Equal(t, cardinal.TickNum(evolveOldTicks), recovery.Tick)
	assert.Equal(t, evolveOldTicks-2*evolveEvery, recovery.Replayed)
	// Every replayed tick. The last tick's commit record is in the log, so none is run again as a
	// live tick.
	assert.Equal(t, evolveOldTicks-2*evolveEvery, recovery.Unverified)
	assert.False(t, recovery.Rerun)

	// The rows are what the awards make them: the old build's points, kept; a streak that counts
	// only the awards the new build replayed; a badge for whoever crossed the line in those.
	want := evolveOracle(evolveOldTicks, 2*evolveEvery)
	require.Equal(t, want, evolveRows(t, recovered.shard))
	require.Len(t, want, evolvePlayers)

	clock, ok := cardinal.GetSingleton[evolvenew.Clock](recovered.shard)
	require.True(t, ok)
	require.Equal(t, uint64(evolveOldTicks), clock.Ticks)

	// The new build's state is not the old build's, so no digest of the old log could have been
	// matched: the check was left out, not passed by luck. A strict journal refuses instead.
	require.NotEqual(t, oldDigests[evolveOldTicks], recovered.shard.Digest())

	strict := newBuild(t, old.lock)
	strictOpts := strict.options()
	strictOpts.Strict = true

	js, err := journal.Open(killed.Clone(), strictOpts)
	require.NoError(t, err)

	_, err = js.Recover(strict.shard)
	require.ErrorIs(t, err, journal.ErrBuildMismatch)

	// What a strict journal does take is an old build that was stopped cleanly: its last snapshot
	// is carried over and there is no log to replay. That is the way to upgrade without leaving
	// any tick unchecked.
	upgraded := newBuild(t, old.lock)
	ju, _, recovery := upgraded.start(t, storage.Clone(), strictOpts)

	assert.Equal(t, cardinal.TickNum(evolveOldTicks), recovery.Snapshot)
	assert.True(t, recovery.Migrated)
	assert.Zero(t, recovery.Replayed)
	assert.Equal(t, evolveOracle(evolveOldTicks, evolveOldTicks), evolveRows(t, upgraded.shard))
	require.NoError(t, ju.Close(ctx))

	// The new build runs on, with the field its command gained, past a snapshot of its own.
	for tick := evolveOldTicks + 1; tick <= evolveNewTicks; tick++ {
		who, points, bonus := evolveAward(tick)

		_, err := driver2.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
			{Sender: who, Seq: uint64(tick), Body: evolvenew.Award{Points: points, Bonus: bonus}},
		}})
		require.NoError(t, err)
	}

	require.Equal(t, evolveOracle(evolveNewTicks, 2*evolveEvery), evolveRows(t, recovered.shard))
	require.NoError(t, j2.Sync(ctx))

	left := second.Clone()

	require.NoError(t, j2.Close(ctx))

	// Killed again and recovered by the same build: its own snapshot, its own log, all checked.
	again := newBuild(t, old.lock)
	j3, _, recovery := again.start(t, left.Clone(), again.options())

	assert.Equal(t, cardinal.TickNum(3*evolveEvery), recovery.Snapshot)
	assert.False(t, recovery.Migrated)
	assert.Zero(t, recovery.Unverified)
	assert.Equal(t, cardinal.TickNum(evolveNewTicks), recovery.Tick)
	assert.Equal(t, recovered.shard.Digest(), again.shard.Digest())
	require.NoError(t, j3.Close(ctx))

	// Without the new build's snapshot, the recovery goes back to the old build's and replays
	// across the change: the old build's records unverified, the new build's checked.
	older := left.Clone()
	require.NoError(t, older.RemoveSnapshot(ctx, 3*evolveEvery))

	across := newBuild(t, old.lock)
	j4, _, recovery := across.start(t, older, across.options())

	assert.Equal(t, cardinal.TickNum(2*evolveEvery), recovery.Snapshot)
	assert.True(t, recovery.Migrated)
	assert.Equal(t, evolveNewTicks-2*evolveEvery, recovery.Replayed)
	assert.Equal(t, evolveOldTicks-2*evolveEvery, recovery.Unverified)
	assert.Equal(t, recovered.shard.Digest(), across.shard.Digest())
	require.NoError(t, j4.Close(ctx))

	// The old build does not load what the new one wrote: the new build's lock revision is not in
	// the old lock's history, since the new lock descends from the old one.
	stale := oldBuild(t)

	j5, err := journal.Open(left.Clone(), stale.options())
	require.NoError(t, err)

	_, err = j5.Recover(stale.shard)
	require.ErrorIs(t, err, journal.ErrLockRevision)
	require.ErrorContains(t, err, "lock revision "+recovered.lock.Revision().String())
}
