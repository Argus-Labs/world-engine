package server_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/snapshot"
	"github.com/argus-labs/world-engine/world/wire"
)

// TestMidTickPanicCrashOnlyHaltAndPoisoning verifies the full v3 crash-only halt lifecycle:
//  1. Mid-tick panic halts Serve with *world.PanicError (no shutdown snapshot written).
//  2. halt.json is written with exact SnapshotTick, FatalTick, CommandSeqs, LinkMsgIDs, Phase, Panic.
//  3. Connected clients receive CodeUnavailable (GOODBYE_REASON_STOPPING), links close without Flush.
//  4. Restart loads halt.json, poisons fatal CommandSeqs in session.Memory (client resends get
//     REPLY_CODE_INTERNAL without re-running game code), and passes poisoned LinkMsgIDs to Link.Recovered.
//  5. First post-recovery committed tick snapshots cleanly and clears halt.json.
func TestMidTickPanicCrashOnlyHaltAndPoisoning(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	factory := game(2, withSignals, withTrouble)

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	t.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	link := newInjector()
	opts := crashOptions(t, dir, factory, func(o *server.Options) {
		o.Links = []server.Link{link}
		o.MeterProvider = meters
		o.Log = zerolog.Nop()
	})

	first := steppedWith(t, dir, factory, opts)
	catalog := first.host.Catalog()

	alice := newCaller(t, 0, catalog).connect(first.url)
	token, _ := alice.said()

	// Step cleanly to tick 5 and wait for snapshot 5 to be durable.
	first.stepTo(5)
	first.snapshotOf(5)
	first.durable(5)
	alice.at(5)

	// Queue a bystander hit (seq 1), a fatal Boom command (seq 2), and a link message with ID.
	alice.hit(1)
	alice.boom(2)
	require.Eventually(t, func() bool { return first.host.SessionStats().Admitted == 2 },
		30*time.Second, time.Millisecond)

	link.queue <- injectedInput{
		item:  world.InputItem{Sender: world.HostIdentity, Body: Pulse{Value: 7}},
		msgID: "link-msg-99",
	}

	// Step 1 tick (tick 6): Boom panics inside the "trouble" phase!
	_, stepErr := first.debug.Step(t.Context(), request(&worldv3.StepRequest{Ticks: 1}))
	require.Error(t, stepErr)

	served, stopped := first.stopped()
	require.True(t, stopped, "the shard did not halt after mid-tick panic")

	var panicErr *world.PanicError
	require.ErrorAs(t, served, &panicErr)
	assert.Equal(t, "trouble", panicErr.Phase)
	assert.Equal(t, "boom", panicErr.Panic)

	// Session ended with CodeUnavailable.
	requireCode(t, connect.CodeUnavailable, alice.ended())

	// No shutdown snapshot was written for tick 6: latest snapshot on disk is still tick 5.
	ticks, err := snapshot.Ticks(dir)
	require.NoError(t, err)
	assert.Equal(t, []world.TickNum{5}, ticks)

	// Link was closed WITHOUT Flush (crash-only halt).
	calls := link.snapshot()
	require.NotEmpty(t, calls)
	assert.Equal(t, "close", calls[len(calls)-1].kind)

	for _, c := range calls {
		assert.NotEqual(t, "flush", c.kind, "crash-only halt must not call link.Flush")
	}

	// MetricShardHalts recorded reason="panic".
	assert.Equal(t, int64(1), collect(t, reader).counts(t, server.MetricShardHalts, "world.halt.reason")["panic"])

	// halt.json holds the exact fatal inputs and snapshot tick.
	haltRec, ok, err := snapshot.ReadHalt(dir)
	require.NoError(t, err)
	require.True(t, ok, "halt.json must be written on panic")
	assert.Equal(t, world.TickNum(5), haltRec.SnapshotTick)
	assert.Equal(t, world.TickNum(6), haltRec.FatalTick)
	assert.Equal(t, 1, haltRec.HaltCount)
	assert.Equal(t, "trouble", haltRec.Phase)
	assert.Equal(t, "boom", haltRec.Panic)
	assert.Equal(t, []string{"link-msg-99"}, haltRec.LinkMsgIDs)
	require.Len(t, haltRec.CommandSeqs, 2)

	// Restart a second host on the same snapshot directory.
	link2 := &recordingLink{}
	secondOpts := crashOptions(t, dir, factory, func(o *server.Options) {
		o.Links = []server.Link{link2}
		o.SnapshotRate = 0 // Verify first post-recovery tick snapshots anyway to clear halt.json!
	})

	second := serve(t, secondOpts, factory)

	rec := second.host.Recovery()
	require.NotNil(t, rec.Halt)
	assert.Equal(t, world.TickNum(5), rec.Snapshot)
	assert.Equal(t, world.TickNum(5), rec.Tick)
	assert.Equal(t, world.TickNum(6), rec.Halt.FatalTick)

	// Link.Recovered received the poisoned link message IDs.
	require.Eventually(t, func() bool { return link2.committed() >= 6 }, 30*time.Second, time.Millisecond)
	assert.Equal(t, []string{"link-msg-99"}, link2.poisoned)

	// First post-recovery committed tick wrote a new snapshot and cleared halt.json!
	require.Eventually(t, func() bool {
		_, exists, err := snapshot.ReadHalt(dir)
		return err == nil && !exists
	}, 30*time.Second, time.Millisecond, "halt.json must be cleared after first post-recovery snapshot")

	// Alice reconnects with her token and resends seq 1 and seq 2: both are poisoned and answered
	// REPLY_CODE_INTERNAL without re-executing game code (so Boom does NOT crash the shard again!).
	alice.close()
	alice.connect(second.url)

	again, kept := alice.said()
	assert.Equal(t, token, again)
	require.True(t, kept)

	alice.hit(1)
	alice.boom(2)

	assert.Equal(t, codeInternal, alice.reply(1).Code)
	assert.Equal(t, codeInternal, alice.reply(2).Code)
	requireNotRun(t, second, 2)
	assert.Equal(t, int64(heroHP), health(t, second, 0), "poisoned hit did not land")

	// Subsequent command (seq 3) runs normally.
	alice.hit(3)
	assert.Equal(t, codeOK, alice.reply(3).Code)
	assert.Equal(t, int64(heroHP)-1, health(t, second, 0))

	require.NoError(t, second.stop())
}

// TestCrashLoopBreakerRefusesBootAfterMaxHalts verifies that MaxHaltsPerSnapshot panics from the
// same snapshot tick (including a fresh shard at snapshot tick 0!) trip snapshot.ErrCrashLoop and
// refuse boot.
func TestCrashLoopBreakerRefusesBootAfterMaxHalts(t *testing.T) {
	t.Parallel()

	t.Run("after snapshot", func(t *testing.T) {
		t.Parallel()

		const maxHalts = 3

		factory := game(1, withTrouble)

		// Establish a snapshot at tick 3 first.
		initHost := startStepped(t, factory)
		initHost.stepTo(3)
		initHost.snapshotOf(3)
		initHost.durable(3)
		require.NoError(t, initHost.stop())

		dir := initHost.dir

		// Trigger maxHalts consecutive panics from snapshot tick 3 via Poison input.
		for attempt := 1; attempt <= maxHalts; attempt++ {
			link := newInjector()
			opts := options(t, dir, factory)
			opts.Links = []server.Link{link}
			opts.MaxHaltsPerSnapshot = maxHalts
			opts.Log = zerolog.Nop()

			r := serve(t, opts, factory)

			link.queue <- injectedInput{item: world.InputItem{Sender: world.HostIdentity, Body: Poison{}}}

			err, stopped := r.stopped()
			require.True(t, stopped, "attempt %d did not halt", attempt)

			var panicErr *world.PanicError
			require.ErrorAs(t, err, &panicErr, "attempt %d", attempt)

			rec, ok, readErr := snapshot.ReadHalt(dir)
			require.NoError(t, readErr)
			require.True(t, ok)
			assert.Equal(t, attempt, rec.HaltCount)
			assert.Equal(t, world.TickNum(3), rec.SnapshotTick)
		}

		// The (maxHalts+1)-th boot refuses to start with snapshot.ErrCrashLoop.
		reader := sdkmetric.NewManualReader()
		meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

		t.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

		opts := options(t, dir, factory)
		opts.MaxHaltsPerSnapshot = maxHalts
		opts.MeterProvider = meters
		opts.Log = zerolog.Nop()

		_, err := server.New(opts, factory)
		require.ErrorIs(t, err, snapshot.ErrCrashLoop)
		halts := collect(t, reader).counts(t, server.MetricShardHalts, "world.halt.reason")
		assert.Equal(t, int64(1), halts["crash_loop"])
	})

	t.Run("fresh shard tick 1 panic before any snapshot", func(t *testing.T) {
		t.Parallel()

		const maxHalts = 2

		dir := t.TempDir()
		factory := game(1, func(c *gameConfig) {
			c.onTick = func(ctx *world.Context) {
				if ctx.Tick == 1 {
					panic("tick-1-boom")
				}
			}
		})

		for attempt := 1; attempt <= maxHalts; attempt++ {
			opts := options(t, dir, factory)
			opts.MaxHaltsPerSnapshot = maxHalts
			opts.Log = zerolog.Nop()

			r := serve(t, opts, factory)
			err, stopped := r.stopped()
			require.True(t, stopped, "attempt %d did not halt", attempt)

			var panicErr *world.PanicError
			require.ErrorAs(t, err, &panicErr)

			rec, ok, readErr := snapshot.ReadHalt(dir)
			require.NoError(t, readErr)
			require.True(t, ok)
			assert.Equal(t, world.TickNum(0), rec.SnapshotTick)
			assert.Equal(t, world.TickNum(1), rec.FatalTick)
			assert.Equal(t, attempt, rec.HaltCount)
		}

		opts := options(t, dir, factory)
		opts.MaxHaltsPerSnapshot = maxHalts
		opts.Log = zerolog.Nop()

		_, err := server.New(opts, factory)
		require.ErrorIs(t, err, snapshot.ErrCrashLoop)
	})
}

// TestSnapshotWriterFailureHaltsShard verifies that a fatal async snapshot writer error halts
// the serving shard immediately with snapshot.ErrWriterFailed, skips shutdown snapshot and Flush,
// and increments MetricShardHalts{reason="snapshot"}.
func TestSnapshotWriterFailureHaltsShard(t *testing.T) {
	t.Parallel()

	diskFull := errors.New("simulated disk full")
	factory := game(1)

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	t.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	link := &recordingLink{}
	dir := t.TempDir()

	var writes atomic.Int32

	opts := options(t, dir, factory)
	opts.SnapshotRate = 5
	opts.Links = []server.Link{link}
	opts.MeterProvider = meters
	opts.Log = zerolog.Nop()
	opts.BeforeSnapshotWrite = func(world.TickNum, []byte) error {
		if writes.Add(1) == 1 {
			return nil // Let first snapshot succeed.
		}

		return diskFull
	}

	r := serve(t, opts, factory)

	err, stopped := r.stopped()
	require.True(t, stopped, "writer failure must halt the shard")
	require.ErrorIs(t, err, snapshot.ErrWriterFailed)
	require.ErrorIs(t, err, diskFull)

	assert.Equal(t, int64(1), collect(t, reader).counts(t, server.MetricShardHalts, "world.halt.reason")["snapshot"])

	calls := link.snapshot()
	assert.Equal(t, "close", calls[len(calls)-1].kind)

	for _, c := range calls {
		assert.NotEqual(t, "flush", c.kind, "halted shard must not call link.Flush")
	}
}

// -------------------------------------------------------------------------------------------------
// Rollback deploy newer-snapshot refusal and corrupt snapshot fallback
// -------------------------------------------------------------------------------------------------

type v1Stats struct {
	HP int64
}

type v2Stats struct {
	HP     int64
	Shield int64
}

type v2Buff struct {
	Power int32
}

type statsGameV1 struct {
	stats world.Table[v1Stats]
}

func (g *statsGameV1) Init(ctx *world.Context) {
	e := ctx.Entities.Spawn(playerIdentity(0))
	g.stats.Set(e, v1Stats{HP: 100})
}

func (g *statsGameV1) Update(*world.Context) {}

type statsGameV2 struct {
	stats world.Table[v2Stats]
	buffs world.Table[v2Buff]
}

func (g *statsGameV2) Init(ctx *world.Context) {
	e := ctx.Entities.Spawn(playerIdentity(0))
	g.stats.Set(e, v2Stats{HP: 77, Shield: 25})
	g.buffs.Set(e, v2Buff{Power: 9})
}

func (g *statsGameV2) Update(*world.Context) {}

// TestNewerSnapshotRefusedUnlessAllowed verifies rollback-deploy safety: an older schema build
// refuses a snapshot written by a newer schema revision with snapshot.ErrNewerSnapshot unless
// AllowNewerSnapshot is explicitly set, in which case it restores cleanly.
func TestNewerSnapshotRefusedUnlessAllowed(t *testing.T) {
	t.Parallel()

	f1 := func(reg *world.Registry) world.Game {
		return &statsGameV1{stats: world.NewTable[v1Stats](reg, "game.Stats", world.Public)}
	}
	f2 := func(reg *world.Registry) world.Game {
		return &statsGameV2{
			stats: world.NewTable[v2Stats](reg, "game.Stats", world.Public),
			buffs: world.NewTable[v2Buff](reg, "game.Buff", world.Public),
		}
	}

	// Build lineage-linked locks: lock1 -> lock2 (additive field + additive table).
	w1, err := world.New(f1)
	require.NoError(t, err)

	defer func() { _ = w1.Close() }()

	w2, err := world.New(f2)
	require.NoError(t, err)

	defer func() { _ = w2.Close() }()

	s1, err := wire.Reflect(w1.Schema())
	require.NoError(t, err)
	s2, err := wire.Reflect(w2.Schema())
	require.NoError(t, err)

	lock1 := wire.NewLock(s1)
	lock2, findings := lock1.Update(s2)
	require.False(t, wire.Breaking(findings), "v2 must be additive over v1: %v", findings)

	cat1, err := wire.Bind(w1.Schema(), lock1, wire.WithReflection())
	require.NoError(t, err)
	cat2, err := wire.Bind(w2.Schema(), lock2, wire.WithReflection())
	require.NoError(t, err)

	dir := t.TempDir()

	// Run v2 briefly and stop cleanly to write a newer-revision snapshot.
	link := &recordingLink{}
	opts2 := server.Options{
		Project:       "test",
		ShardID:       "rollback",
		TickRate:      testTickRate,
		Listen:        "127.0.0.1:0",
		SnapshotDir:   dir,
		Catalog:       cat2,
		Links:         []server.Link{link},
		Authenticator: session.DevAuthenticator{},
		Log:           zerolog.Nop(),
	}

	r2 := serve(t, opts2, f2)
	require.Eventually(t, func() bool { return link.committed() >= 5 }, 30*time.Second, time.Millisecond)
	require.NoError(t, r2.stop())

	// Roll back to v1 with AllowNewerSnapshot=false: must refuse with snapshot.ErrNewerSnapshot.
	opts1 := server.Options{
		Project:       "test",
		ShardID:       "rollback",
		TickRate:      testTickRate,
		Listen:        "127.0.0.1:0",
		SnapshotDir:   dir,
		Catalog:       cat1,
		Authenticator: session.DevAuthenticator{},
		Log:           zerolog.Nop(),
	}

	_, err = server.New(opts1, f1)
	require.ErrorIs(t, err, snapshot.ErrNewerSnapshot)

	// Enable AllowNewerSnapshot=true: restores cleanly with Newer==true and preserves HP==77.
	opts1.AllowNewerSnapshot = true
	opts1.Debug = true
	opts1.ManagementListen = "127.0.0.1:0"

	r1 := serve(t, opts1, f1)

	rec := r1.host.Recovery()
	assert.False(t, rec.Fresh)
	assert.False(t, rec.SameSchema)
	assert.True(t, rec.Newer)
	assert.GreaterOrEqual(t, rec.Snapshot, world.TickNum(5))

	// Check restored HP==77 via State.
	var restoredHP int64

	require.NoError(t, r1.host.State(t.Context(), func(shard *world.World) {
		view := shard.View()
		for i := range view.Tables() {
			tbl := view.Table(i)
			if tbl.Entry().Name == "game.Stats" {
				for row := range tbl.Len() {
					_, ptr := tbl.Row(row)
					restoredHP = (*v1Stats)(ptr).HP
				}
			}
		}
	}))
	assert.Equal(t, int64(77), restoredHP)

	require.NoError(t, r1.stop())
}

// TestCorruptNewestSnapshotFallsBackToOlder verifies that corrupt newest .wsnap files are skipped
// during boot (recorded in Recovery.SkippedSnapshots) in favor of older retained valid snapshots,
// and that all-corrupt snapshots refuse boot with snapshot.ErrCorrupt.
func TestCorruptNewestSnapshotFallsBackToOlder(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	factory := game(1)

	link := &recordingLink{}
	opts := options(t, dir, factory)
	opts.SnapshotRate = 5
	opts.KeepSnapshots = 3
	opts.Links = []server.Link{link}

	r := serve(t, opts, factory)
	require.Eventually(t, func() bool {
		ticks, err := snapshot.Ticks(dir)
		return err == nil && len(ticks) >= 2
	}, 30*time.Second, time.Millisecond)
	require.NoError(t, r.stop())

	ticks, err := snapshot.Ticks(dir)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(ticks), 2)

	olderTick := ticks[len(ticks)-2]
	newestTick := ticks[len(ticks)-1]

	// Corrupt the newest snapshot file on disk.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	var snapFiles []string

	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".wsnap" {
			snapFiles = append(snapFiles, filepath.Join(dir, e.Name()))
		}
	}

	require.GreaterOrEqual(t, len(snapFiles), 2)

	newestPath := snapFiles[len(snapFiles)-1]
	data, err := os.ReadFile(newestPath)
	require.NoError(t, err)
	require.NotEmpty(t, data)

	data[len(data)-1] ^= 0xff
	require.NoError(t, os.WriteFile(newestPath, data, 0o600))

	// Boot falls back to olderTick and records the corrupt newest snapshot in SkippedSnapshots.
	next, err := server.New(options(t, dir, factory), factory)
	require.NoError(t, err)

	rec := next.Recovery()
	assert.False(t, rec.Fresh)
	assert.Equal(t, olderTick, rec.Snapshot)
	assert.Equal(t, olderTick, rec.Tick)
	assert.NotEqual(t, newestTick, rec.Snapshot)
	require.Len(t, rec.SkippedSnapshots, 1)
	require.NoError(t, next.Close())

	// Corrupt ALL snapshots: boot refuses with snapshot.ErrCorrupt.
	for _, p := range snapFiles {
		if p == newestPath {
			continue
		}

		raw, err := os.ReadFile(p)
		require.NoError(t, err)

		raw[len(raw)-1] ^= 0xff
		require.NoError(t, os.WriteFile(p, raw, 0o600))
	}

	_, err = server.New(options(t, dir, factory), factory)
	require.ErrorIs(t, err, snapshot.ErrCorrupt)
}
