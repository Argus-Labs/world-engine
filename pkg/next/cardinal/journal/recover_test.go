package journal_test

import (
	"context"
	"encoding/binary"
	"hash/crc32"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// countingLog is a log handler that counts the records it is handed.
type countingLog struct {
	records atomic.Int64
}

func (h *countingLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *countingLog) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *countingLog) WithGroup(string) slog.Handler            { return h }

func (h *countingLog) Handle(context.Context, slog.Record) error {
	h.records.Add(1)

	return nil
}

// TestLogIsMutedWhileRecoveringAndReplaying: the ticks a recovery or a replay runs have run
// before, and what their systems log was logged then. The shard's Log handles write nothing
// meanwhile, and write again afterwards.
func TestLogIsMutedWhileRecoveringAndReplaying(t *testing.T) {
	t.Parallel()

	const ticks = labEvery + 6

	ctx := testContext(t)
	storage := journal.NewMemStorage()

	liveLog := &countingLog{}
	live := newLabWith(t, labConfig{log: liveLog})
	j, driver, _ := live.start(t, storage, live.options())

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(61, 16)), labMix{}, ticks, &ran)
	require.Equal(t, int64(ticks), liveLog.records.Load(), "the lab logs once a tick")
	require.NoError(t, j.Sync(ctx))

	// A recovery replays six ticks, the last of them as a live tick since the crash cut its commit
	// record off, and logs none of them.
	left := storage.Clone()
	require.Equal(t, cardinal.TickNum(ticks), cutLastCommit(t, left))

	recoveredLog := &countingLog{}
	recovered := newLabWith(t, labConfig{log: recoveredLog})
	j2, driver2, recovery := recovered.start(t, left, recovered.options())

	require.Equal(t, 6, recovery.Replayed)
	require.True(t, recovery.Rerun)
	require.Zero(t, recoveredLog.records.Load())
	require.False(t, recovered.shard.Replaying(), "the shard is left as it was found")

	_, err := driver2.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	require.Equal(t, int64(1), recoveredLog.records.Load(), "a tick after the recovery logs")
	require.NoError(t, j2.Close(ctx))

	// So does a replay, and a replay that fails.
	replayLog := &countingLog{}
	replica := newLabWith(t, labConfig{log: replayLog})

	require.NoError(t, j.Replay(replica.shard, 1, ticks, nil))
	require.Zero(t, replayLog.records.Load())
	require.False(t, replica.shard.Replaying())

	perturbed := newLabWith(t, labConfig{log: replayLog, perturbAt: 3})

	var diverged *journal.DivergenceError

	require.ErrorAs(t, j.Replay(perturbed.shard, 1, ticks, nil), &diverged)
	require.Zero(t, replayLog.records.Load())
	require.False(t, perturbed.shard.Replaying())

	// A shard that was muted when it was handed over stays muted.
	muted := newLabWith(t, labConfig{log: replayLog})
	muted.shard.SetReplaying(true)

	require.NoError(t, j.Replay(muted.shard, 1, ticks, nil))
	require.True(t, muted.shard.Replaying())
	require.NoError(t, j.Close(ctx))
}

// TestRecoveredTicksAreReported: Options.OnRecoveredTick gets the result of every tick a recovery
// runs again, and they are the results the live run had: digest, changes, events and replies.
func TestRecoveredTicksAreReported(t *testing.T) {
	t.Parallel()

	const ticks = 2*labEvery + 9

	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(71, 17)), labMix{poison: 150, whistle: 60}, ticks, &ran)
	require.NoError(t, j.Sync(testContext(t)))

	second := newLab(t)
	hash := hasher{catalog: second.catalog}

	var reported []cardinal.TickNum

	opts := second.options()
	opts.OnRecoveredTick = func(res cardinal.TickResult) {
		reported = append(reported, res.Tick)

		require.Equal(t, ran.outcomes[res.Tick], hash.outcomeOf(t, res), "tick %d", res.Tick)
	}

	j2, _, recovery := second.start(t, storage.Clone(), opts)

	want := make([]cardinal.TickNum, 0, 9)
	for tick := cardinal.TickNum(2*labEvery + 1); tick <= ticks; tick++ {
		want = append(want, tick)
	}

	assert.Equal(t, want, reported)
	assert.Equal(t, len(want), recovery.Replayed)
	require.NoError(t, j2.Close(testContext(t)))
	require.NoError(t, j.Close(testContext(t)))
}

// TestRecoverUnderOtherOptions: storage written under another tick rate or genesis time is
// refused. Storage written under another module configuration is replayed without the checks it
// cannot have, and counted, or refused by a strict journal.
func TestRecoverUnderOtherOptions(t *testing.T) {
	t.Parallel()

	const ticks = labEvery + 5

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)

	written := live.options()
	written.Shard.TickRate = 30
	written.Shard.Genesis = time.Unix(1_700_000_000, 0)
	written.ModuleConfig = []byte("difficulty=1")

	j, driver, _ := live.start(t, storage, written)

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(81, 18)), labMix{}, ticks, &ran)
	require.NoError(t, j.Sync(ctx))

	left := storage.Clone()

	require.NoError(t, j.Close(ctx))

	recoverWith := func(change func(*journal.Options)) (journal.Recovery, error) {
		l := newLab(t)

		opts := l.options()
		opts.Shard, opts.ModuleConfig = written.Shard, written.ModuleConfig
		change(&opts)

		again, err := journal.Open(left.Clone(), opts)
		require.NoError(t, err)

		recovery, err := again.Recover(l.shard)
		if err == nil {
			require.Equal(t, ran.digests[ticks], l.shard.Digest())
			require.NoError(t, again.Close(ctx))
		}

		return recovery, err
	}

	// The same options: everything is checked.
	recovery, err := recoverWith(func(*journal.Options) {})
	require.NoError(t, err)
	assert.Equal(t, 5, recovery.Replayed)
	assert.Zero(t, recovery.Unverified)

	_, err = recoverWith(func(o *journal.Options) { o.Shard.TickRate = 20 })
	require.ErrorIs(t, err, journal.ErrConfigMismatch)

	_, err = recoverWith(func(o *journal.Options) { o.Shard.Genesis = o.Shard.Genesis.Add(time.Second) })
	require.ErrorIs(t, err, journal.ErrConfigMismatch)

	_, err = recoverWith(func(o *journal.Options) { o.Shard.Genesis = time.Time{} })
	require.ErrorIs(t, err, journal.ErrConfigMismatch)

	// Another module configuration is another build as far as the journal can tell. Here the
	// systems are in fact the same, so the replay arrives at the same state, unchecked. The last
	// tick's commit record is in the log, so no tick is run as a live tick.
	recovery, err = recoverWith(func(o *journal.Options) { o.ModuleConfig = []byte("difficulty=2") })
	require.NoError(t, err)
	assert.Equal(t, 5, recovery.Replayed)
	assert.Equal(t, 5, recovery.Unverified)
	assert.False(t, recovery.Rerun)

	_, err = recoverWith(func(o *journal.Options) {
		o.ModuleConfig = []byte("difficulty=2")
		o.Strict = true
	})
	require.ErrorIs(t, err, journal.ErrBuildMismatch)

	// The config hash is the schedule and the configuration, and nothing else.
	assert.Equal(t, journal.ConfigHash(live.shard, []byte("a")), journal.ConfigHash(newLab(t).shard, []byte("a")))
	assert.NotEqual(t, journal.ConfigHash(live.shard, []byte("a")), journal.ConfigHash(live.shard, []byte("b")))
	assert.NotEqual(t, journal.ConfigHash(live.shard, nil), journal.ConfigHash(newCombatWorld(t, tierS()).shard, nil))
}

// stored is everything a storage holds: the bytes of each snapshot and of each segment.
type stored struct {
	snapshots map[uint64][]byte
	segments  map[uint64][]byte
}

// summary names every snapshot and segment with the checksum of its bytes.
func (s stored) summary() map[string]uint32 {
	out := map[string]uint32{}

	for tick, data := range s.snapshots {
		out["snapshot "+strconv.FormatUint(tick, 10)] = crc32.ChecksumIEEE(data)
	}

	for id, data := range s.segments {
		out["segment "+strconv.FormatUint(id, 10)] = crc32.ChecksumIEEE(data)
	}

	return out
}

func contentsOf(t *testing.T, storage *journal.MemStorage) stored {
	t.Helper()

	ctx := testContext(t)
	out := stored{snapshots: map[uint64][]byte{}, segments: map[uint64][]byte{}}

	ticks, err := storage.Snapshots(ctx)
	require.NoError(t, err)

	for _, tick := range ticks {
		out.snapshots[tick], err = storage.ReadSnapshot(ctx, tick)
		require.NoError(t, err)
	}

	ids, err := storage.Segments(ctx)
	require.NoError(t, err)

	for _, id := range ids {
		out.segments[id], err = storage.ReadSegment(ctx, id)
		require.NoError(t, err)
	}

	return out
}

// rewriteSnapshots stores what change makes of every snapshot in its place; nil removes it.
func rewriteSnapshots(t *testing.T, storage *journal.MemStorage, change func([]byte) []byte) {
	t.Helper()

	ctx := testContext(t)

	for tick, data := range contentsOf(t, storage).snapshots {
		if data = change(data); data == nil {
			require.NoError(t, storage.RemoveSnapshot(ctx, tick))
		} else {
			require.NoError(t, storage.WriteSnapshot(ctx, tick, data))
		}
	}
}

// rewriteSegments stores what change makes of every segment in its place; nil removes it.
func rewriteSegments(t *testing.T, storage *journal.MemStorage, change func([]byte) []byte) {
	t.Helper()

	ctx := testContext(t)

	for id, data := range contentsOf(t, storage).segments {
		require.NoError(t, storage.RemoveSegment(ctx, id))

		if data = change(data); data != nil {
			require.NoError(t, storage.AppendSegment(ctx, id, data))
			require.NoError(t, storage.SyncSegment(ctx, id))
		}
	}
}

// TestRecoverRefusesStorageItCannotRead: a storage whose snapshots all fail to load is not a
// storage that held nothing, whatever the log says, and neither is a log whose segments do not
// start with a header. Recover refuses both, writes nothing, and never starts the shard again at
// tick 0. A segment shorter than a header is what a crash leaves of a segment it cut short while
// creating it, and a storage with nothing else is started.
func TestRecoverRefusesStorageItCannotRead(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)
	_, driver, _ := live.start(t, storage, live.options())

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(91, 19)), labMix{}, 2*labEvery+5, &ran)
	require.NoError(t, driver.Close(ctx))

	headerLen, _ := journal.SegmentHeaderLen()

	// Each damage keeps the length of what it damages.
	badChecksum := func(data []byte) []byte {
		data[len(data)-1] ^= 0xff
		return data
	}
	// The digest follows the magic, the version and the tick: see envelope.go. The checksum is
	// made again, so the snapshot loads, to a state that is not the one it says it holds.
	badDigest := func(data []byte) []byte {
		body := data[:len(data)-journal.SnapshotChecksumLen]
		binary.LittleEndian.PutUint64(body[16:], ^binary.LittleEndian.Uint64(body[16:]))

		return journal.Seal(body)
	}
	badHeader := func(data []byte) []byte {
		data[headerLen/2] ^= 0xff
		return data
	}
	gone := func([]byte) []byte { return nil }
	stub := func(data []byte) []byte { return data[:headerLen-1] }

	noneLoads := []error{journal.ErrNoSnapshot, journal.ErrCorrupt}
	noneMatches := []error{journal.ErrNoSnapshot, journal.ErrDigest}

	for _, tc := range []struct {
		name string
		// newestOnly removes every snapshot but the newest before the damage.
		newestOnly bool
		snapshots  func([]byte) []byte
		segments   func([]byte) []byte
		want       []error
	}{
		{"corrupt snapshots, unreadable segment headers", false, badChecksum, badHeader, noneLoads},
		{"corrupt snapshots, no log", false, badChecksum, gone, noneLoads},
		{"corrupt snapshots, segments cut short", false, badChecksum, stub, noneLoads},
		{"snapshots of another state, unreadable segment headers", false, badDigest, badHeader, noneMatches},
		{"one snapshot of another state, unreadable segment headers", true, badDigest, badHeader, noneMatches},
		{"no snapshot, unreadable segment headers", false, gone, badHeader, []error{journal.ErrCorrupt}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			damaged := storage.Clone()

			if tc.newestOnly {
				ticks, err := damaged.Snapshots(ctx)
				require.NoError(t, err)

				for _, tick := range ticks[:len(ticks)-1] {
					require.NoError(t, damaged.RemoveSnapshot(ctx, tick))
				}
			}

			rewriteSnapshots(t, damaged, tc.snapshots)
			rewriteSegments(t, damaged, tc.segments)

			before := contentsOf(t, damaged)
			l := newLab(t)

			j, err := journal.Open(damaged, l.options())
			require.NoError(t, err)

			recovery, err := j.Recover(l.shard)

			assert.False(t, recovery.Fresh, "started again at tick %d", recovery.Tick)
			assert.Len(t, recovery.SkippedSnapshots, len(before.snapshots), "every stored snapshot was tried")
			assert.Equal(t, before.summary(), contentsOf(t, damaged).summary(), "a refused recovery writes nothing")

			for _, want := range tc.want {
				require.ErrorIs(t, err, want)
			}

			require.NoError(t, j.Close(ctx))
		})
	}

	// A snapshot that loads to another state is passed over for an older one, which replaces the
	// whole state: the log after it brings the shard to where the live run stopped.
	t.Run("newest snapshot of another state", func(t *testing.T) {
		t.Parallel()

		damaged := storage.Clone()

		ticks, err := damaged.Snapshots(ctx)
		require.NoError(t, err)

		newest := ticks[len(ticks)-1]
		data, err := damaged.ReadSnapshot(ctx, newest)
		require.NoError(t, err)
		require.NoError(t, damaged.WriteSnapshot(ctx, newest, badDigest(data)))

		l := newLab(t)
		j, _, recovery := l.start(t, damaged, l.options())

		require.Len(t, recovery.SkippedSnapshots, 1)
		require.ErrorIs(t, recovery.SkippedSnapshots[0].Err, journal.ErrDigest)
		assert.Equal(t, cardinal.TickNum(ticks[len(ticks)-2]), recovery.Snapshot)
		assert.Equal(t, ran.last(), recovery.Tick)
		assert.Equal(t, live.shard.Digest(), l.shard.Digest())
		require.NoError(t, j.Close(ctx))
	})

	// The case kept: a fresh start whose first segment a crash cut short is started again.
	t.Run("no snapshot, segments cut short", func(t *testing.T) {
		t.Parallel()

		damaged := storage.Clone()
		rewriteSnapshots(t, damaged, gone)
		rewriteSegments(t, damaged, stub)

		stubs := contentsOf(t, damaged).segments
		l := newLab(t)
		j, _, recovery := l.start(t, damaged, l.options())

		assert.True(t, recovery.Fresh)
		assert.Equal(t, cardinal.TickNum(0), recovery.Tick)

		after := contentsOf(t, damaged)
		for id := range stubs {
			assert.NotContains(t, after.segments, id, "a stub is removed")
		}

		assert.Contains(t, after.snapshots, uint64(0))
		require.NoError(t, j.Close(ctx))
	})
}
