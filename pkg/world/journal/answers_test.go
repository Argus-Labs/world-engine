package journal_test

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/journal"
	"github.com/argus-labs/world-engine/pkg/world/transport"
)

// Old version 3 files may contain a saved reply. Preserve that reply when
// recovering those files, even though a current writer never records one.
func TestRecoveryAnswersWhatTheLogRecords(t *testing.T) {
	t.Parallel()

	// The number a session hands a command to the shard under: the client's number with its
	// sequence space above it, as transport.Memory reads it back.
	const seq = 1<<63 | 1<<32 | 1

	ctx := testContext(t)
	storage := journal.NewMemStorage()

	a := newLab(t)
	written := a.options()
	written.ModuleConfig = []byte("a")

	ja, driver, _ := a.start(t, storage, written)

	res, err := driver.Tick(world.TickInput{Inputs: []world.Input{
		{Sender: player("lee"), Seq: seq, Body: Bump{}},
	}})
	require.NoError(t, err)
	require.Equal(t, "nothing to add", res.Replies[0].Message)

	reply := res.Replies[0]

	_, err = driver.Tick(world.TickInput{})
	require.NoError(t, err)
	require.NoError(t, ja.Sync(ctx))

	killed := storage.Crash()
	ids, err := killed.Segments(ctx)
	require.NoError(t, err)

	commits := 0

	for _, id := range ids {
		data, err := killed.ReadSegment(ctx, id)
		require.NoError(t, err)

		var legacy []byte

		for _, payload := range journal.Payloads(data) {
			if payload[0] == journal.CommitKind {
				// A current commit contains just the tick, digest and zero reply count.
				commits++

				require.Len(t, payload, 11)
				require.Zero(t, payload[10])

				if commits == 1 {
					// Give the first commit a v3 reply for input zero.
					payload = append(payload[:10:10], 1, 0)
					payload = binary.AppendUvarint(payload, uint64(len(reply.Code)))
					payload = append(payload, reply.Code...)
					payload = binary.AppendUvarint(payload, uint64(len(reply.Message)))
					payload = append(payload, reply.Message...)
				}
			}

			legacy = append(legacy, journal.Frame(payload)...)
		}

		require.NoError(t, killed.RemoveSegment(ctx, id))
		require.NoError(t, killed.AppendSegment(ctx, id, legacy))
		require.NoError(t, killed.SyncSegment(ctx, id))
	}

	require.Equal(t, 2, commits)

	require.NoError(t, ja.Close(ctx))

	// recoverAs recovers a copy of the killed log with a build and a configuration, and returns
	// what a host would have: the answer tick 1 gives the command, and the sequence memory.
	recoverAs := func(l *lab, config string) (journal.Recovery, string, []byte, error) {
		opts := l.options()
		opts.ModuleConfig = []byte(config)

		memory := transport.NewMemory(0)
		answer := ""

		opts.OnRecoveredTick = func(res world.TickResult) {
			memory.Replay(res)

			if res.Tick == 1 {
				answer = res.Replies[0].Message
			}
		}

		j, err := journal.Open(killed.Clone(), opts)
		require.NoError(t, err)

		recovery, err := j.Recover(l.shard)
		require.NoError(t, j.Close(ctx))

		return recovery, answer, memory.AppendSnapshot(nil, nil), err
	}

	_, answer, remembered, err := recoverAs(newLab(t), "a")
	require.NoError(t, err)
	require.Equal(t, "nothing to add", answer)

	otherwise := labConfig{refusal: "a different answer"}

	// Another configuration: another build's history, run unchecked, with A's answers.
	recovery, answer, memory, err := recoverAs(newLabWith(t, otherwise), "b")
	require.NoError(t, err)
	assert.Equal(t, journal.Checks{Unverified: 2}, recovery.Checks)
	assert.Equal(t, "nothing to add", answer, "the answer the log records, which the client was given")
	assert.Equal(t, remembered, memory, "the sequence memory A's own recovery rebuilds")

	// A's configuration: only the answer tells B from A, and the answer diverges.
	_, _, _, err = recoverAs(newLabWith(t, otherwise), "a")

	var diverged *journal.DivergenceError

	require.ErrorAs(t, err, &diverged)
	assert.Equal(t, world.TickNum(1), diverged.Tick)
	assert.Zero(t, diverged.Want, "the state did not diverge")
	assert.Zero(t, diverged.Got, "the state did not diverge")
	assert.Contains(t, diverged.Reason, `"nothing to add"`)
	assert.Contains(t, diverged.Reason, `"a different answer"`)

	// A replay goes the same two ways.
	replayAs := func(config string) (journal.Audit, string, error) {
		opts := newLab(t).options()
		opts.ModuleConfig = []byte(config)

		reader, err := journal.Open(killed.Clone(), opts)
		require.NoError(t, err)

		replayed := ""
		audit, err := reader.Audit(newLabWith(t, otherwise).shard, 1, 2, func(res world.TickResult) {
			if res.Tick == 1 {
				replayed = res.Replies[0].Message
			}
		})
		require.NoError(t, reader.Close(ctx))

		return audit, replayed, err
	}

	audit, answer, err := replayAs("b")
	require.NoError(t, err)
	assert.Equal(t, journal.Checks{Unverified: 2}, audit.Checks)
	assert.Zero(t, audit.OpenTail)
	assert.Equal(t, "nothing to add", answer)

	_, _, err = replayAs("a")
	require.ErrorAs(t, err, &diverged)
	assert.Equal(t, world.TickNum(1), diverged.Tick)
}
