package journal_test

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// snapshotLayout returns the layout number of a stored snapshot: the four bytes after its magic.
func snapshotLayout(t *testing.T, storage journal.Storage, tick cardinal.TickNum) uint32 {
	t.Helper()

	data, err := storage.ReadSnapshot(testContext(t), uint64(tick))
	require.NoError(t, err)
	require.Equal(t, "CJS1", string(data[:4]))

	return binary.LittleEndian.Uint32(data[4:8])
}

// TestSnapshotCarriesTheHostsSection: a host that has state of its own to keep with the shard's
// gives the journal Options.SnapshotExtra. The journal calls it for every snapshot it takes, on
// the goroutine that drives the shard, with the result of the tick when the snapshot is taken
// inside one: the host has not been given that result yet, and its section must be as of the
// snapshot's tick. A recovery hands the section of the snapshot it starts from back, before the
// first tick it runs again.
func TestSnapshotCarriesTheHostsSection(t *testing.T) {
	t.Parallel()

	const ticks = 2*labEvery + 5

	type call struct {
		tick   cardinal.TickNum
		inTick bool
	}

	storage := journal.NewMemStorage()
	live := newLab(t)

	var calls []call

	opts := live.options()
	opts.SnapshotExtra = func(dst []byte, res *cardinal.TickResult) []byte {
		c := call{tick: live.shard.TickNum()}

		if res != nil {
			// The shard has committed the tick: the result is its own.
			require.Equal(t, live.shard.TickNum(), res.Tick)
			require.Equal(t, live.shard.Digest(), res.Digest)

			c.inTick = true
		}

		calls = append(calls, c)

		// The destination holds the snapshot so far, which is not the hook's to change.
		require.NotEmpty(t, dst)

		return fmt.Appendf(dst, "host section at tick %d", c.tick)
	}

	j, driver, _ := live.start(t, storage, opts)

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(5, 6)), labMix{}, ticks, &ran)
	require.NoError(t, j.Sync(testContext(t)))

	// The snapshot of a new journal's start is taken between ticks, and the others inside theirs.
	require.Equal(t, []call{{tick: 0}, {tick: labEvery, inTick: true}, {tick: 2 * labEvery, inTick: true}}, calls)

	// The newest of them is in storage for certain: one that waited while storage was busy gave
	// way to the one after it.
	assert.Equal(t, uint32(3), snapshotLayout(t, storage, 2*labEvery))

	// A recovery from the log's newest snapshot.
	recovered := func(from journal.Storage) []string {
		second := newLab(t)

		var events []string

		again := second.options()
		again.SnapshotExtra = func(dst []byte, _ *cardinal.TickResult) []byte { return dst }
		again.OnRecoveredSnapshot = func(tick cardinal.TickNum, extra []byte) {
			events = append(events, fmt.Sprintf("snapshot %d: %q", tick, extra))
		}
		again.OnRecoveredTick = func(res cardinal.TickResult) {
			events = append(events, fmt.Sprintf("tick %d", res.Tick))
		}

		j2, _, recovery := second.start(t, from, again)
		require.Equal(t, cardinal.TickNum(ticks), recovery.Tick)
		require.Equal(t, ran.digests[ticks], second.shard.Digest())
		require.NoError(t, j2.Close(testContext(t)))

		return events
	}

	want := []string{fmt.Sprintf("snapshot %d: %q", 2*labEvery, fmt.Sprintf("host section at tick %d", 2*labEvery))}
	for tick := 2*labEvery + 1; tick <= ticks; tick++ {
		want = append(want, fmt.Sprintf("tick %d", tick))
	}

	assert.Equal(t, want, recovered(storage.Clone()))

	// A snapshot the host asks for between two ticks has no result to give.
	require.NoError(t, driver.Snapshot())
	require.NoError(t, j.Sync(testContext(t)))
	require.Equal(t, call{tick: ticks}, calls[len(calls)-1])

	assert.Equal(t,
		[]string{fmt.Sprintf("snapshot %d: %q", ticks, fmt.Sprintf("host section at tick %d", ticks))},
		recovered(storage.Clone()))

	require.NoError(t, j.Close(testContext(t)))
}

// TestSnapshotWithoutAHostsSection: a journal whose host keeps nothing with its snapshots writes
// the layout without a host section, and each kind of journal reads what the other wrote: one
// with a section finds none in a snapshot without and is told so, and one without skips a section
// it has no use for.
func TestSnapshotWithoutAHostsSection(t *testing.T) {
	t.Parallel()

	const ticks = labEvery + 3

	record := func(extra func([]byte, *cardinal.TickResult) []byte) (*journal.MemStorage, uint64) {
		storage := journal.NewMemStorage()
		live := newLab(t)

		opts := live.options()
		opts.SnapshotExtra = extra

		j, driver, _ := live.start(t, storage, opts)

		var ran history

		drive(t, live, driver, rand.New(rand.NewPCG(8, 9)), labMix{}, ticks, &ran)
		require.NoError(t, j.Sync(testContext(t)))

		clone := storage.Clone()

		require.NoError(t, j.Close(testContext(t)))

		return clone, ran.digests[ticks]
	}

	plain, digest := record(nil)
	assert.Equal(t, uint32(2), snapshotLayout(t, plain, labEvery))

	// Read by a journal whose host has a section: the snapshot has none.
	second := newLab(t)

	var sections [][]byte

	opts := second.options()
	opts.SnapshotExtra = func(dst []byte, _ *cardinal.TickResult) []byte { return append(dst, "new"...) }
	opts.OnRecoveredSnapshot = func(tick cardinal.TickNum, extra []byte) {
		require.Equal(t, cardinal.TickNum(labEvery), tick)

		sections = append(sections, extra)
	}

	j, driver, _ := second.start(t, plain, opts)
	require.Equal(t, digest, second.shard.Digest())
	require.Len(t, sections, 1)
	assert.Empty(t, sections[0])

	// From here on its snapshots have one.
	require.NoError(t, driver.Snapshot())
	require.NoError(t, j.Sync(testContext(t)))
	assert.Equal(t, uint32(3), snapshotLayout(t, plain, ticks))
	require.NoError(t, j.Close(testContext(t)))

	// And the other way round: a section is skipped by a journal with no host to give it to.
	with, digest := record(func(dst []byte, _ *cardinal.TickResult) []byte {
		return append(dst, "kept by the host"...)
	})
	assert.Equal(t, uint32(3), snapshotLayout(t, with, labEvery))

	third := newLab(t)

	j3, _, recovery := third.start(t, with, third.options())
	require.Equal(t, cardinal.TickNum(labEvery), recovery.Snapshot)
	require.Equal(t, digest, third.shard.Digest())
	require.NoError(t, j3.Close(testContext(t)))
}

// TestWriterSaysWhenTheWatermarkMoved: Options.OnDurable is called by the journal's writer each
// time a batch of the log is safe, and by then the watermark has moved: a host that waits for the
// call, and then asks, is told the tick. The call does not wait for a snapshot that the same
// batch carries, which is written after the log is synced and can take far longer.
func TestWriterSaysWhenTheWatermarkMoved(t *testing.T) {
	t.Parallel()

	storage := newGate()
	live := newLab(t)

	var calls atomic.Int64

	moved := make(chan struct{}, 1)

	opts := live.options()
	opts.OnDurable = func() {
		calls.Add(1)

		select {
		case moved <- struct{}{}:
		default:
		}
	}

	j, driver, _ := live.start(t, storage, opts)
	require.NoError(t, j.Sync(testContext(t)))

	// until waits for the writer to say so, and returns the watermark then. The watermark is the
	// tick loop's to read, which here is the test.
	until := func(tick cardinal.TickNum) {
		t.Helper()

		deadline := time.After(30 * time.Second)

		for driver.Durable() < tick {
			select {
			case <-moved:
			case <-deadline:
				require.FailNow(t, "the writer never said the watermark moved",
					"it is at %d, not %d", driver.Durable(), tick)
			}
		}
	}

	var ran history

	r := rand.New(rand.NewPCG(3, 4))

	// A tick's commit record goes to storage with the next tick's record, and the tick is durable
	// once its commit record is: the last tick's is handed over, as a host whose shard stops
	// ticking does.
	drive(t, live, driver, r, labMix{}, 3, &ran)
	driver.Flush()
	until(3)

	// While the disk does not sync, nothing is durable and nobody is told that it is.
	storage.hold(gateSync)

	before := calls.Load()

	drive(t, live, driver, r, labMix{}, 2, &ran)
	require.Equal(t, gateSync, <-storage.entered)
	require.Never(t, func() bool { return calls.Load() != before }, 50*time.Millisecond, 5*time.Millisecond)
	require.Equal(t, cardinal.TickNum(3), driver.Durable())

	storage.release(gateSync)
	driver.Flush()
	until(5)

	// A snapshot tick, with a snapshot that storage is slow to take: the tick is durable, and the
	// host is told, while the snapshot is still being written.
	storage.hold(gateSnapshot)

	drive(t, live, driver, r, labMix{}, labEvery-5, &ran)
	require.Equal(t, gateSnapshot, <-storage.entered)
	until(labEvery)

	storage.release(gateSnapshot)
	require.NoError(t, j.Close(testContext(t)))
}
