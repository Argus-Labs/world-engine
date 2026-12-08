package journal_test

import (
	"context"
	"log/slog"
	"math/rand/v2"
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

	// A recovery replays six ticks, the last of them as a live tick, and logs none of them.
	recoveredLog := &countingLog{}
	recovered := newLabWith(t, labConfig{log: recoveredLog})
	j2, driver2, recovery := recovered.start(t, storage.Clone(), recovered.options())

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
	// systems are in fact the same, so the replay arrives at the same state, unchecked.
	recovery, err = recoverWith(func(o *journal.Options) { o.ModuleConfig = []byte("difficulty=2") })
	require.NoError(t, err)
	assert.Equal(t, 5, recovery.Replayed)
	assert.Equal(t, 4, recovery.Unverified, "every replayed tick but the last, which is run as a live tick")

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
