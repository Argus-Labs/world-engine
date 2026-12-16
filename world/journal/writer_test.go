package journal_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
	"github.com/argus-labs/world-engine/world/wire"
)

// The operations of a storage that a gate can hold up or break.
const (
	gateAppend   = "append"
	gateSync     = "sync"
	gateSnapshot = "snapshot"
)

// gate is a storage whose writes a test can hold up, fail or make panic.
type gate struct {
	*journal.MemStorage

	mu     sync.Mutex
	held   map[string]chan struct{}
	failed map[string]error
	panics map[string]bool
	// entered gets an operation's name every time one starts to wait.
	entered chan string
}

func newGate() *gate {
	return &gate{
		MemStorage: journal.NewMemStorage(),
		held:       make(map[string]chan struct{}), failed: make(map[string]error), panics: make(map[string]bool),
		entered: make(chan string, 64),
	}
}

// hold makes every op wait from now on, until release.
func (g *gate) hold(op string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.held[op] = make(chan struct{})
}

func (g *gate) release(op string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	close(g.held[op])
	delete(g.held, op)
}

func (g *gate) fail(op string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.failed[op] = err
}

func (g *gate) panicOn(op string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.panics[op] = true
}

func (g *gate) before(op string) error {
	g.mu.Lock()
	wait, err, panics := g.held[op], g.failed[op], g.panics[op]
	g.mu.Unlock()

	if wait != nil {
		select {
		case g.entered <- op:
		default:
		}

		<-wait
	}

	if panics {
		panic("gate: " + op)
	}

	return err
}

func (g *gate) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	if err := g.before(gateAppend); err != nil {
		return err
	}

	return g.MemStorage.AppendSegment(ctx, id, data)
}

func (g *gate) SyncSegment(ctx context.Context, id uint64) error {
	if err := g.before(gateSync); err != nil {
		return err
	}

	return g.MemStorage.SyncSegment(ctx, id)
}

func (g *gate) WriteSnapshot(ctx context.Context, tick uint64, data []byte) error {
	if err := g.before(gateSnapshot); err != nil {
		return err
	}

	return g.MemStorage.WriteSnapshot(ctx, tick, data)
}

// errorLog collects what a journal reports through Options.OnError.
type errorLog struct {
	mu   sync.Mutex
	errs []error
}

func (l *errorLog) add(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.errs = append(l.errs, err)
}

func (l *errorLog) all() []error {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]error(nil), l.errs...)
}

// TestTicksDoNotWaitForStorage: with the storage stuck in a write, ticks go on, and the watermark
// does not move past what reached storage. When the storage comes back, everything is written.
func TestTicksDoNotWaitForStorage(t *testing.T) {
	t.Parallel()

	storage := newGate()
	l := newLab(t)
	j, driver, _ := l.start(t, storage, l.options())

	storage.hold(gateAppend)

	var ran history

	r := rand.New(rand.NewPCG(1, 1))

	// The writer takes what the first ticks logged and is held in the write. The ticks after that
	// run behind its back, and what they log can only wait.
	drive(t, l, driver, r, labMix{poison: 100}, 20, &ran)
	require.Equal(t, gateAppend, <-storage.entered)
	drive(t, l, driver, r, labMix{poison: 100}, 20, &ran)
	require.Equal(t, world.TickNum(0), driver.Durable(), "nothing has reached storage")
	require.Positive(t, j.Stats().PendingBytes)

	// A sync that cannot finish gives up when its context does.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	require.ErrorIs(t, j.Sync(ctx), context.DeadlineExceeded)

	storage.release(gateAppend)
	require.NoError(t, j.Sync(testContext(t)))
	require.Equal(t, world.TickNum(40), driver.Durable())
	require.Zero(t, j.Stats().PendingBytes)
	require.Zero(t, j.Stats().Blocked)

	// What a crash of the machine leaves now is the whole run.
	second := newLab(t)
	j2, _, recovery := second.start(t, storage.Crash(), second.options())

	assert.Equal(t, world.TickNum(40), recovery.Tick)
	assert.Equal(t, ran.digests[40], second.shard.Digest())
	require.NoError(t, j2.Close(testContext(t)))
	require.NoError(t, j.Close(testContext(t)))
}

// TestTicksWaitWhenTheWriterIsFarBehind is the back-pressure policy: once more log is waiting than
// Options.PendingBytes allows, the next tick waits for the writer. Nothing is dropped.
func TestTicksWaitWhenTheWriterIsFarBehind(t *testing.T) {
	t.Parallel()

	const ticks = 400

	storage := newGate()
	l := newLab(t)

	opts := l.options()
	opts.PendingBytes = 2048

	j, driver, _ := l.start(t, storage, opts)

	storage.hold(gateAppend)

	var done atomic.Bool

	finished := make(chan error, 1)

	go func() {
		r := rand.New(rand.NewPCG(2, 2))

		for range ticks {
			inputs := labInputs(r, labMix{}, l.shard.TickNum()+1)

			if _, err := driver.Tick(inputs...); err != nil {
				finished <- err

				return
			}
		}

		done.Store(true)

		finished <- nil
	}()

	require.Eventually(t, func() bool { return j.Stats().Blocked > 0 }, time.Minute, time.Millisecond)

	// The tick loop is stopped, with no more waiting than the limit and one record.
	time.Sleep(20 * time.Millisecond)
	require.False(t, done.Load())

	stats := j.Stats()
	require.Less(t, int(stats.Records), ticks)
	require.Less(t, stats.PendingBytes, 2*opts.PendingBytes)

	storage.release(gateAppend)
	require.NoError(t, <-finished)
	require.True(t, done.Load())
	require.NoError(t, j.Sync(testContext(t)))
	require.Equal(t, uint64(ticks), j.Stats().Records)

	second := newLab(t)
	j2, _, recovery := second.start(t, storage.Crash(), opts)

	assert.Equal(t, world.TickNum(ticks), recovery.Tick)
	assert.Equal(t, l.shard.Digest(), second.shard.Digest())
	require.NoError(t, j2.Close(testContext(t)))
	require.NoError(t, j.Close(testContext(t)))
}

// TestStorageFailureStopsTheJournal: a log write or sync that fails, or a storage that panics,
// stops the journal for good. The tick loop learns of it at its next tick, the watermark never
// covered what was lost, and the storage is left with a run that recovers.
func TestStorageFailureStopsTheJournal(t *testing.T) {
	t.Parallel()

	errBoom := errors.New("boom")

	for name, breakIt := range map[string]func(*gate){
		"append fails":  func(g *gate) { g.fail(gateAppend, errBoom) },
		"sync fails":    func(g *gate) { g.fail(gateSync, errBoom) },
		"append panics": func(g *gate) { g.panicOn(gateAppend) },
		"sync panics":   func(g *gate) { g.panicOn(gateSync) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var reported errorLog

			errCh := make(chan error, 1)
			storage := newGate()
			l := newLab(t)

			opts := l.options()
			opts.OnError = func(err error) {
				reported.add(err)

				select {
				case errCh <- err:
				default:
				}
			}

			j, driver, _ := l.start(t, storage, opts)
			r := rand.New(rand.NewPCG(3, 3))

			var ran history

			drive(t, l, driver, r, labMix{}, 5, &ran)
			require.NoError(t, j.Sync(testContext(t)))
			require.Equal(t, world.TickNum(5), driver.Durable())

			breakIt(storage)

			// Trigger the writer on the broken storage and wait for its failure report.
			_, err := driver.Tick(labInputs(r, labMix{}, l.shard.TickNum()+1)...)
			if err == nil {
				select {
				case <-errCh:
				case <-testContext(t).Done():
					t.Fatal("timed out waiting for writer failure")
				}

				_, err = driver.Tick(labInputs(r, labMix{}, l.shard.TickNum()+1)...)
			}

			require.ErrorIs(t, err, journal.ErrFailed)
			require.ErrorIs(t, j.Err(), journal.ErrFailed)
			require.Equal(t, world.TickNum(5), driver.Durable(), "the watermark does not cover what was lost")

			_, err = driver.Tick()
			require.ErrorIs(t, err, journal.ErrFailed)
			require.ErrorIs(t, j.Sync(testContext(t)), journal.ErrFailed)
			require.ErrorIs(t, driver.Snapshot(), journal.ErrFailed)
			require.ErrorIs(t, driver.Close(testContext(t)), journal.ErrFailed)

			require.NotEmpty(t, reported.all())
			require.ErrorIs(t, reported.all()[0], journal.ErrFailed)

			second := newLab(t)
			j2, _, recovery := second.start(t, storage.Crash(), l.options())

			// What a crash of the machine keeps is what was synced before the storage broke.
			assert.Equal(t, world.TickNum(5), recovery.Tick)
			assert.Equal(t, ran.digests[5], second.shard.Digest())
			require.NoError(t, j2.Close(testContext(t)))
		})
	}
}

// TestSnapshotFailureIsNotFatal: a snapshot that cannot be written is reported and counted, and
// the journal goes on. The log holds everything the snapshot would have.
func TestSnapshotFailureIsNotFatal(t *testing.T) {
	t.Parallel()

	errBoom := errors.New("boom")

	var reported errorLog

	storage := newGate()
	l := newLab(t)

	opts := l.options()
	opts.OnError = reported.add

	j, driver, _ := l.start(t, storage, opts)

	storage.fail(gateSnapshot, errBoom)

	var ran history

	drive(t, l, driver, rand.New(rand.NewPCG(4, 4)), labMix{poison: 100}, 3*labEvery+3, &ran)
	require.NoError(t, j.Sync(testContext(t)), "a snapshot that failed is not an error of the log")
	require.NoError(t, j.Err())

	stats := j.Stats()
	assert.Positive(t, stats.SnapshotErrors)
	assert.Equal(t, uint64(1), stats.Snapshots, "only the first snapshot was written")

	errs := reported.all()
	require.NotEmpty(t, errs)
	require.ErrorIs(t, errs[0], errBoom)

	snapshots, err := storage.Snapshots(testContext(t))
	require.NoError(t, err)
	require.Equal(t, []uint64{0}, snapshots)

	second := newLab(t)
	j2, _, recovery := second.start(t, storage.Crash(), l.options())

	assert.Equal(t, world.TickNum(0), recovery.Snapshot)
	assert.Equal(t, world.TickNum(3*labEvery+3), recovery.Tick)
	assert.Equal(t, l.shard.Digest(), second.shard.Digest())
	require.NoError(t, j2.Close(testContext(t)))

	// A storage that cannot take the first snapshot cannot be started on at all.
	fresh := newGate()
	fresh.fail(gateSnapshot, errBoom)

	third := newLab(t)

	j3, err := journal.Open(fresh, third.options())
	require.NoError(t, err)

	_, err = j3.Recover(third.shard)
	require.ErrorIs(t, err, errBoom)
	require.NoError(t, j3.Close(testContext(t)))
	require.NoError(t, j.Close(testContext(t)))
}

// TestWaitingSnapshotGivesWayToANewerOne: when storage takes longer over a snapshot than the
// snapshot interval, the snapshot that waits is replaced by the next one. One is being written and
// at most one waits, however slow the storage.
func TestWaitingSnapshotGivesWayToANewerOne(t *testing.T) {
	t.Parallel()

	t.Run("snapshot boundaries", func(t *testing.T) {
		t.Parallel()

		waitingSnapshot(t, labEvery, journal.DefaultSegmentBytes, 1)
	})
	t.Run("size boundaries", func(t *testing.T) {
		t.Parallel()

		// Every cut is both a snapshot boundary and a size boundary.
		waitingSnapshot(t, 1, 1, 2)
	})
}

func waitingSnapshot(t *testing.T, interval uint32, limit, newSegments int) {
	t.Helper()

	storage := newGate()
	l := newLab(t)
	opts := l.options()
	opts.SegmentBytes = limit
	opts.SnapshotEvery = uint64(interval)
	j, driver, _ := l.start(t, storage, opts)
	r := rand.New(rand.NewPCG(5, 5))

	var ran history

	storage.hold(gateSnapshot)

	// The writer starts on the snapshot of the first snapshot tick and is held there. The next
	// two snapshot ticks pass meanwhile.
	drive(t, l, driver, r, labMix{}, int(interval), &ran)
	require.Equal(t, gateSnapshot, <-storage.entered)
	before, err := storage.Segments(testContext(t))
	require.NoError(t, err)
	drive(t, l, driver, r, labMix{}, 2*int(interval), &ran)

	require.Equal(t, uint64(1), j.Stats().SnapshotsSuperseded)

	storage.release(gateSnapshot)
	require.NoError(t, j.Sync(testContext(t)))

	snapshots, err := storage.Snapshots(testContext(t))
	require.NoError(t, err)
	require.Equal(t, []uint64{0, opts.SnapshotEvery, 3 * opts.SnapshotEvery}, snapshots)
	require.Equal(t, world.TickNum(3*interval), j.Stats().LastSnapshot)

	// Keep the rotation for the snapshot being written. A superseded one
	// needs no segment of its own, but a size-based cut still stands.
	after, err := storage.Segments(testContext(t))
	require.NoError(t, err)
	assert.Len(t, after, len(before)+newSegments)

	// The ticks of the snapshot that gave way are in the log all the same.
	replica := newLab(t)
	require.NoError(t, j.Replay(replica.shard, world.TickNum(interval+1), world.TickNum(3*interval), nil))
	require.Equal(t, l.shard.Digest(), replica.shard.Digest())
	require.NoError(t, j.Close(testContext(t)))
}

// TestLogIsSyncedBeforeASnapshot: under every sync policy, the log through a snapshot's tick is
// synced before the snapshot is written, so a stored snapshot never runs ahead of the log. Shown
// by crashing the machine right after each snapshot write, taking that snapshot away, and
// recovering from what came before it: the log has to reach the snapshot's tick on its own.
func TestLogIsSyncedBeforeASnapshot(t *testing.T) {
	t.Parallel()

	const ticks = 5*labEvery + 5

	tp := newTape()
	l := newLab(t)

	opts := l.options()
	opts.Sync = journal.SyncNone

	j, driver, _ := l.start(t, tp, opts)
	r := rand.New(rand.NewPCG(6, 6))

	var ran history

	// The test waits for each snapshot to be written before it goes on, without asking for a sync:
	// otherwise a writer that has fallen behind lets the next snapshot replace the one waiting,
	// and there is little left to check.
	written := uint64(1)
	settle := func() {
		written++

		require.Eventually(t, func() bool { return j.Stats().Snapshots == written }, time.Minute, 20*time.Microsecond)
	}

	for tick := 1; tick <= ticks; tick++ {
		drive(t, l, driver, r, labMix{poison: 100, whistle: 30}, 1, &ran)

		if tick%labEvery == 0 {
			settle()

			continue
		}

		if r.IntN(9) == 0 {
			require.NoError(t, driver.Snapshot())
			settle()
		}
	}

	require.NoError(t, j.Close(testContext(t)))

	events := tp.snapshot()
	checked := 0

	for n, e := range events {
		if e.kind != tapeSnapshot || e.id == 0 {
			continue
		}

		left := rebuild(t, events, n+1, 0).Crash()
		require.NoError(t, left.RemoveSnapshot(testContext(t), e.id))

		second := newLab(t)
		j2, _, recovery := second.start(t, left, opts)

		require.Less(t, uint64(recovery.Snapshot), e.id)
		require.GreaterOrEqual(t, uint64(recovery.Tick), e.id, "the log ends before snapshot %d", e.id)
		require.Equal(t, ran.digests[recovery.Tick], second.shard.Digest())
		require.NoError(t, j2.Close(testContext(t)))

		checked++
	}

	require.Greater(t, checked, 5)
}

// TestJournalLifecycle: the calls that need a recovered journal say so before it is, and a closed
// journal refuses everything.
func TestJournalLifecycle(t *testing.T) {
	t.Parallel()

	l := newLab(t)
	ctx := testContext(t)

	_, err := journal.Open(nil, l.options())
	require.ErrorIs(t, err, journal.ErrOptions)

	_, err = journal.Open(journal.NewMemStorage(), journal.Options{})
	require.ErrorIs(t, err, journal.ErrOptions)

	other := l.options()
	other.Lock = "not a lock"

	_, err = journal.Open(journal.NewMemStorage(), other)
	require.ErrorIs(t, err, journal.ErrOptions)

	j, err := journal.Open(journal.NewMemStorage(), l.options())
	require.NoError(t, err)

	require.ErrorIs(t, j.Append(journal.TickRecord{Tick: 1}), journal.ErrNotRecovered)
	require.ErrorIs(t, j.Snapshot(0, nil), journal.ErrNotRecovered)
	require.ErrorIs(t, j.Sync(ctx), journal.ErrNotRecovered)

	_, err = journal.NewDriver(j, l.shard)
	require.ErrorIs(t, err, journal.ErrNotRecovered)

	_, err = j.Recover(l.shard)
	require.NoError(t, err)

	_, err = j.Recover(l.shard)
	require.ErrorIs(t, err, journal.ErrRecovered)

	_, err = journal.NewDriver(j, newLab(t).shard)
	require.ErrorIs(t, err, journal.ErrOptions)

	require.ErrorIs(t, j.Replay(l.shard, 1, 1, nil), journal.ErrOptions, "a replay needs a shard of its own")
	require.ErrorIs(t, j.Replay(newLab(t).shard, 5, 4, nil), journal.ErrOptions)

	driver, err := journal.NewDriver(j, l.shard)
	require.NoError(t, err)

	_, err = driver.Tick()
	require.NoError(t, err)
	require.NoError(t, driver.Close(ctx))

	_, err = driver.Tick()
	require.ErrorIs(t, err, journal.ErrClosed)
	require.ErrorIs(t, driver.Snapshot(), journal.ErrClosed)
	require.ErrorIs(t, j.Sync(ctx), journal.ErrClosed)
	require.ErrorIs(t, j.Close(ctx), journal.ErrClosed)
}

// appendAllocs returns how many allocations one Append of a record makes on the tick loop, once
// the journal's buffers have grown to the size of the traffic. The writer is held in the storage
// meanwhile, so that only the tick loop's allocations are counted: the count is of the whole
// process, and what the writer does with a batch before it reaches the storage (it decodes the
// bodies it has to check) would be counted too, more of it the later a busy machine wakes it.
func appendAllocs(t *testing.T, inputs []world.Input) float64 {
	t.Helper()

	storage := newGate()
	l := newLab(t)
	j, _, _ := l.start(t, storage, l.options())
	rec := journal.TickRecord{Inputs: inputs}

	const runs = 200

	appendAll := func() {
		for range runs + 1 {
			rec.Tick++

			require.NoError(t, j.Append(rec))
		}
	}

	// Two rounds grow both of the journal's log buffers: the one being filled and the one the
	// writer holds.
	for range 2 {
		storage.hold(gateAppend)
		appendAll()
		storage.release(gateAppend)
		require.NoError(t, j.Sync(testContext(t)))
	}

	storage.hold(gateAppend)

	// One record for the writer to take and get stuck on, before anything is counted.
	for len(storage.entered) > 0 {
		<-storage.entered
	}

	rec.Tick++

	require.NoError(t, j.Append(rec))
	require.Equal(t, gateAppend, <-storage.entered)

	allocs := testing.AllocsPerRun(runs, func() {
		rec.Tick++

		if err := j.Append(rec); err != nil {
			panic(err)
		}
	})

	storage.release(gateAppend)
	require.NoError(t, j.Close(testContext(t)))

	return allocs
}

// TestAppendAllocatesNothing: handing a tick's record to the writer allocates nothing on the tick
// loop. The record has every kind of input in it, acknowledgements of outbox messages included.
//
// A record with a body the writer will have to check costs the tick loop a note of where the
// record is, and that allocates nothing either: with two trees in it, Append allocates what the
// trees' codec allocates to encode them, which here is the reflection codec walking a List, and
// nothing more.
func TestAppendAllocatesNothing(t *testing.T) {
	bump, spawn := Bump{By: 3, Note: "note"}, &Spawn{N: 2}
	ack := world.OutboxAck{ID: world.OutboxID{Tick: 7, Seq: 1}}
	inputs := []world.Input{
		{Sender: player("a"), Seq: 1, Body: bump},
		{Sender: player("b"), Seq: 2, Body: spawn},
		{Sender: world.HostIdentity, Body: Nudge{By: 1}},
		{Sender: player("c"), Seq: 3, Body: (*Bump)(nil)},
		{Sender: player("c"), Seq: 4, Body: struct{ X int }{X: 1}},
		{Sender: world.HostIdentity, Body: ack},
		{Sender: world.HostIdentity, Body: &ack},
		{Sender: world.HostIdentity, Body: (*world.OutboxAck)(nil)},
	}

	require.Zero(t, appendAllocs(t, inputs))

	tree := treeOf(3)

	codec, err := wire.CodecFor[Tree](newLab(t).catalog)
	require.NoError(t, err)

	var buf []byte

	encoding := testing.AllocsPerRun(200, func() {
		buf = codec.Append(buf[:0], &tree)
		buf = codec.Append(buf[:0], &tree)
	})

	withTrees := append(slices.Clone(inputs),
		world.Input{Sender: player("d"), Seq: 5, Body: tree},
		world.Input{Sender: player("d"), Seq: 6, Body: &tree},
	)

	require.InDelta(t, encoding, appendAllocs(t, withTrees), 0)
}
