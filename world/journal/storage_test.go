package journal_test

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
)

// TestStorageContract runs both storages through what the journal asks of one.
func TestStorageContract(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	file, err := journal.NewFileStorage(dir)
	require.NoError(t, err)

	for name, storage := range map[string]journal.Storage{"memory": journal.NewMemStorage(), "file": file} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := testContext(t)

			segments, err := storage.Segments(ctx)
			require.NoError(t, err)
			require.Empty(t, segments)

			snapshots, err := storage.Snapshots(ctx)
			require.NoError(t, err)
			require.Empty(t, snapshots)

			_, err = storage.ReadSegment(ctx, 1)
			require.ErrorIs(t, err, journal.ErrNotFound)

			require.ErrorIs(t, storage.SyncSegment(ctx, 1), journal.ErrNotFound)

			segments, err = storage.Segments(ctx)
			require.NoError(t, err)
			require.Empty(t, segments, "SyncSegment on a missing segment must not create an empty stub")

			_, err = storage.ReadSnapshot(ctx, 1)
			require.ErrorIs(t, err, journal.ErrNotFound)

			// Segments grow by appending, in whatever order they are written to, and list in order
			// of their ids.
			require.NoError(t, storage.AppendSegment(ctx, 3, []byte("ab")))
			require.NoError(t, storage.AppendSegment(ctx, 3, []byte("cd")))
			require.NoError(t, storage.SyncSegment(ctx, 3))
			require.NoError(t, storage.AppendSegment(ctx, 10, []byte("x")))
			require.NoError(t, storage.AppendSegment(ctx, 2, nil))
			require.NoError(t, storage.AppendSegment(ctx, 3, []byte("ef")))
			require.NoError(t, storage.SyncSegment(ctx, 2))
			require.NoError(t, storage.SyncSegment(ctx, 3))

			segments, err = storage.Segments(ctx)
			require.NoError(t, err)
			require.Equal(t, []uint64{2, 3, 10}, segments)

			data, err := storage.ReadSegment(ctx, 3)
			require.NoError(t, err)
			require.Equal(t, "abcdef", string(data))

			data, err = storage.ReadSegment(ctx, 2)
			require.NoError(t, err)
			require.Empty(t, data)

			// A snapshot is replaced whole.
			require.NoError(t, storage.WriteSnapshot(ctx, 7, []byte("first")))
			require.NoError(t, storage.WriteSnapshot(ctx, 7, []byte("second")))
			require.NoError(t, storage.WriteSnapshot(ctx, 100, []byte("late")))
			require.NoError(t, storage.WriteSnapshot(ctx, 20, nil))

			snapshots, err = storage.Snapshots(ctx)
			require.NoError(t, err)
			require.Equal(t, []uint64{7, 20, 100}, snapshots)

			data, err = storage.ReadSnapshot(ctx, 7)
			require.NoError(t, err)
			require.Equal(t, "second", string(data))

			// Removing is final, and removing what is not there is not an error.
			require.NoError(t, storage.RemoveSegment(ctx, 3))
			require.NoError(t, storage.RemoveSegment(ctx, 3))
			require.NoError(t, storage.RemoveSnapshot(ctx, 7))
			require.NoError(t, storage.RemoveSnapshot(ctx, 7))

			_, err = storage.ReadSegment(ctx, 3)
			require.ErrorIs(t, err, journal.ErrNotFound)

			_, err = storage.ReadSnapshot(ctx, 7)
			require.ErrorIs(t, err, journal.ErrNotFound)

			segments, err = storage.Segments(ctx)
			require.NoError(t, err)
			require.Equal(t, []uint64{2, 10}, segments)

			snapshots, err = storage.Snapshots(ctx)
			require.NoError(t, err)
			require.Equal(t, []uint64{20, 100}, snapshots)

			// A segment that was removed can be written again, from nothing.
			require.NoError(t, storage.AppendSegment(ctx, 3, []byte("new")))

			data, err = storage.ReadSegment(ctx, 3)
			require.NoError(t, err)
			require.Equal(t, "new", string(data))
			require.NoError(t, storage.Close())
		})
	}
}

// TestFileStorageDirectory: what the file storage leaves in its directory, and what it makes of
// a directory it did not leave tidy.
func TestFileStorageDirectory(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	dir := filepath.Join(t.TempDir(), "journal", "shard-1")

	storage, err := journal.NewFileStorage(dir)
	require.NoError(t, err, "the directory is created")

	require.NoError(t, storage.AppendSegment(ctx, 1, []byte("log")))
	require.NoError(t, storage.SyncSegment(ctx, 1))
	require.NoError(t, storage.WriteSnapshot(ctx, 600, []byte("state")))
	require.NoError(t, storage.Close())

	segment := filepath.Join(dir, "00000000000000000001.seg")
	snapshot := filepath.Join(dir, "00000000000000000600.snap")
	// The lock file is the third thing in the directory. It is empty, and stays when the storage
	// is closed: the lock is on it, not in it.
	lock := filepath.Join(dir, "LOCK")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 3)

	for path, want := range map[string]string{segment: "log", snapshot: "state", lock: ""} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, want, string(data))

		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), path)
	}

	// A crash in the middle of a snapshot write leaves a temporary file, which the next open
	// removes. Files that are not the storage's are left alone and not listed.
	leftover := filepath.Join(dir, "00000000000000001200.snap.tmp")
	require.NoError(t, os.WriteFile(leftover, []byte("half a snap"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.seg"), []byte("not a segment"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README"), []byte("hello"), 0o600))

	storage, err = journal.NewFileStorage(dir)
	require.NoError(t, err)

	_, err = os.Stat(leftover)
	require.ErrorIs(t, err, os.ErrNotExist)

	segments, err := storage.Segments(ctx)
	require.NoError(t, err)
	require.Equal(t, []uint64{1}, segments)

	snapshots, err := storage.Snapshots(ctx)
	require.NoError(t, err)
	require.Equal(t, []uint64{600}, snapshots)

	// A segment another process wrote can be synced, and removed while it is the open one.
	require.NoError(t, storage.SyncSegment(ctx, 1))
	require.NoError(t, storage.RemoveSegment(ctx, 1))

	_, err = os.Stat(segment)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, storage.Close())
	require.NoError(t, storage.Close(), "closing twice is harmless")

	// A path that cannot be a directory is refused.
	_, err = journal.NewFileStorage(filepath.Join(dir, "README", "below"))
	require.Error(t, err)
}

// TestFileBackendStopAndStart runs the lab on the file storage through a clean stop, a start, a
// stop without closing and another start.
func TestFileBackendStopAndStart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	r := rand.New(rand.NewPCG(31, 13))

	var ran history

	var storages []*journal.FileStorage

	open := func() (*lab, *journal.Journal, *journal.Driver, journal.Recovery) {
		storage, err := journal.NewFileStorage(dir)
		require.NoError(t, err)

		storages = append(storages, storage)

		l := newLab(t)
		j, driver, recovery := l.start(t, storage, l.options())

		return l, j, driver, recovery
	}

	first, _, driver, recovery := open()
	require.True(t, recovery.Fresh)

	drive(t, first, driver, r, labMix{poison: 80, whistle: 30}, 3*labEvery+5, &ran)
	require.NoError(t, driver.Close(testContext(t)))

	// After a clean stop there is nothing to replay.
	second, j2, driver, recovery := open()

	assert.False(t, recovery.Fresh)
	assert.Equal(t, world.TickNum(3*labEvery+5), recovery.Snapshot)
	assert.Zero(t, recovery.Replayed)
	require.Equal(t, first.shard.Digest(), second.shard.Digest())

	// The lab's cache was rebuilt by the stop's snapshot, in both runs, so the history goes on
	// from the second shard.
	drive(t, second, driver, r, labMix{poison: 80, whistle: 30}, labEvery+3, &ran)
	require.NoError(t, j2.Sync(testContext(t)))

	// Without a stop, the next start replays the log since the last snapshot. The directory is
	// the second run's until that run is gone. A process that dies leaves its files as they are
	// and its lock to the kernel; closing the storage under the journal leaves them the same way.
	_, err := journal.NewFileStorage(dir)
	require.ErrorIs(t, err, journal.ErrLocked)
	require.NoError(t, storages[1].Close())

	third, j3, _, recovery := open()

	assert.Equal(t, world.TickNum(4*labEvery), recovery.Snapshot)
	assert.Equal(t, ran.last(), recovery.Tick)
	assert.Positive(t, recovery.Replayed)
	require.Equal(t, second.shard.Digest(), third.shard.Digest())

	// Every tick of both runs replays from the files.
	replica := newLab(t)
	hash := hasher{catalog: replica.catalog}

	err = j3.Replay(replica.shard, 1, ran.last(), func(res world.TickResult) {
		require.Equal(t, ran.outcomes[res.Tick], hash.outcomeOf(t, res), "tick %d", res.Tick)
	})
	require.NoError(t, err)
	require.NoError(t, j3.Close(testContext(t)))
	// The second run's journal had nothing left to write, and stops without touching the files.
	require.NoError(t, j2.Close(testContext(t)))
}

// TestSegmentHeaderLength: the length recovery uses to tell a segment whose creation was cut short
// is the length of a header.
func TestSegmentHeaderLength(t *testing.T) {
	t.Parallel()

	assumed, actual := journal.SegmentHeaderLen()
	require.Equal(t, actual, assumed)
}

// TestRecoverRemovesSegmentsCutShortAtCreation: a segment shorter than its header never held a
// record, and the next start removes it. A segment that is long enough and does not start with a
// header is damage: the start refuses it and leaves the storage as it was.
func TestRecoverRemovesSegmentsCutShortAtCreation(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	first := newLab(t)
	j, driver, _ := first.start(t, storage, first.options())

	var ran history

	drive(t, first, driver, rand.New(rand.NewPCG(41, 14)), labMix{}, labEvery+4, &ran)
	require.NoError(t, j.Sync(ctx))

	left := storage.Clone()

	require.NoError(t, j.Close(ctx))

	before, err := left.Segments(ctx)
	require.NoError(t, err)

	last := before[len(before)-1]
	assumed, _ := journal.SegmentHeaderLen()

	require.NoError(t, left.AppendSegment(ctx, last+1, make([]byte, assumed-1)))
	require.NoError(t, left.AppendSegment(ctx, last+2, nil))

	// A segment as long as a header, and not one, is refused.
	damaged := left.Clone()
	require.NoError(t, damaged.AppendSegment(ctx, last+3, make([]byte, assumed+40)))

	refused := newLab(t)
	j3, err := journal.Open(damaged, refused.options())
	require.NoError(t, err)

	_, err = j3.Recover(refused.shard)
	require.ErrorIs(t, err, journal.ErrCorrupt)
	require.NoError(t, j3.Close(ctx))

	kept, err := damaged.Segments(ctx)
	require.NoError(t, err)
	require.Equal(t, append(slices.Clone(before), last+1, last+2, last+3), kept)

	second := newLab(t)
	j2, _, recovery := second.start(t, left, second.options())

	assert.Equal(t, ran.last(), recovery.Tick)
	assert.Equal(t, first.shard.Digest(), second.shard.Digest())
	assert.Equal(t, assumed-1, recovery.TornBytes)

	after, err := left.Segments(ctx)
	require.NoError(t, err)
	// The two stubs are gone, and the new run's segment is above where they were.
	require.Equal(t, append(before, last+3), after)
	require.NoError(t, j2.Close(ctx))
}
