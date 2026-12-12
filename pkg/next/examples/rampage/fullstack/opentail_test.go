package fullstack_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/shard/game"
)

// TestAnAbortTheKillCutOff makes, in this process, the one state of a killed shard's journal whose
// last tick a replay cannot take: the record of the last tick is stored, the tick aborted, and
// the marker that says so is not stored. TestKillAndRestart meets it only when a kill happens to
// fall on a tick that aborts and beats the journal's writer to the marker: it did once in some
// thirty runs.
//
// A recovery of such a directory runs the last record again as the live tick it was, meets the
// abort again, logs it and goes on: nothing is lost. A replay of the directory before any
// recovery reproduces every tick before that one and reports the tick as the log's open tail,
// which is not a divergence, and which the replay could not check. replayLeft tells that from a
// journal that really does not replay, and this test holds it to both.
//
// The journal is written here under the simulation version of the shard binary, built from the
// same source, so that the binary's replay counts the ticks as its own and verifies them.
func TestAnAbortTheKillCutOff(t *testing.T) {
	const (
		trippedAt = 12
		ticks     = 20
	)

	s := setup{tickRate: 20, seats: 4, mobs: 24, runTicks: 500, chaos: true, snapshotRate: 50}
	shard, catalog := s.build(t)
	dir := t.TempDir()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	version := simVersion(t, native(), s)
	options := func(onAbort func(cardinal.TickNum, error)) journal.Options {
		return journal.Options{
			Catalog: catalog, Lock: game.WireLock(), Shard: s.shardOptions(t), ModuleConfig: s.config().Encode(),
			SnapshotEvery: uint64(s.snapshotRate), KeepSnapshots: -1, Strict: true, OnAbort: onAbort,
			SimVersion: version,
		}
	}

	var (
		log  *journal.Journal
		left string
	)

	storage, err := journal.NewFileStorage(dir)
	require.NoError(t, err)

	// The journal calls OnAbort when a tick has aborted and before it logs that it did. Once the
	// tick's record is stored, the directory is what a kill at that moment leaves behind.
	log, err = journal.Open(storage, options(func(tick cardinal.TickNum, _ error) {
		require.Equal(t, cardinal.TickNum(trippedAt), tick)
		require.NoError(t, log.Sync(ctx))

		left = copyJournal(t, dir)
	}))
	require.NoError(t, err)

	_, err = log.Recover(shard)
	require.NoError(t, err)

	driver, err := journal.NewDriver(log, shard)
	require.NoError(t, err)

	player := playerIdentity(0)
	digests := map[cardinal.TickNum]uint64{}

	for tick := cardinal.TickNum(1); tick <= ticks; tick++ {
		var inputs []cardinal.Input

		switch tick {
		case 1:
			inputs = append(inputs, cardinal.Input{
				Sender: cardinal.HostIdentity, Body: transport.Connected{Identity: player},
			})
		case trippedAt:
			inputs = append(inputs, cardinal.Input{Sender: player, Seq: 1, Body: arena.Trip{}})
		}

		res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
		require.NoError(t, err)
		require.Equal(t, tick, res.Tick)

		digests[res.Tick] = res.Digest

		if tick == trippedAt {
			require.Equal(t, cardinal.CodeInternal, res.Replies[0].Code, "the tick did not abort")
		}
	}

	require.NoError(t, driver.Close(ctx))
	require.NotEmpty(t, left, "no tick aborted")

	// A replay of what the kill left: every tick before the last, and the last one set aside.
	got, open := replayLeft(t, s, left)
	require.True(t, open, "the replay took a tick whose abort the log does not have")
	require.Equal(t, cardinal.TickNum(trippedAt), got.last)
	require.Len(t, got.digests, trippedAt-1)

	for tick, digest := range got.digests {
		require.Equal(t, digests[tick], digest, "tick %d", tick)
	}

	// The shard binary's replay of it says the same: the ticks before reproduce and are verified,
	// the last one is named as the open tail, with its abort, and the mode does not fail; it exits
	// with ExitUnverified, because the tail was not checked.
	ofBinary := copyJournal(t, left)
	ran := runShard(t, native(), s.env(ofBinary), "replay", "--journal", ofBinary, "--digests")
	require.Equal(t, host.ExitUnverified, ran.code, "stdout: %.2000s\nstderr: %s", ran.stdout, ran.stderr)
	require.Regexp(t, fmt.Sprintf(`\nopen tail tick=%d reason=".*tripped.*"\n`, trippedAt), ran.stdout)

	printed := parseReplay(t, ran.stdout)
	require.True(t, printed.ok, "stdout: %.2000s", ran.stdout)
	require.False(t, printed.verified)
	require.Equal(t, uint64(trippedAt-1), printed.to)
	require.Equal(t, uint64(trippedAt-1), printed.ticks)
	require.Equal(t, [3]uint64{trippedAt - 1, 0, 0}, printed.counts, "verified, reconstructed, unverified")
	require.Equal(t, got.digests, printed.digests)

	// A recovery of it: the last record is run again, aborts again, and commits without its
	// command, to the state the first process reached.
	again, _ := s.build(t)
	recovered := copyJournal(t, left)

	storage, err = journal.NewFileStorage(recovered)
	require.NoError(t, err)

	second, err := journal.Open(storage, options(nil))
	require.NoError(t, err)

	recovery, err := second.Recover(again)
	require.NoError(t, err)
	require.True(t, recovery.Rerun, "the recovery did not run the last record again")
	require.Equal(t, cardinal.TickNum(trippedAt), again.TickNum())
	require.Equal(t, digests[trippedAt], again.Digest())
	require.NoError(t, second.Close(ctx))

	// What the recovery left says that the tick aborted, and so it replays to its last tick.
	whole, open := replayLeft(t, s, recovered)
	require.False(t, open)
	require.Equal(t, cardinal.TickNum(trippedAt), whole.last)
	require.Equal(t, digests[trippedAt], whole.digests[trippedAt])
	requireAborted(t, whole, trippedAt)
}
