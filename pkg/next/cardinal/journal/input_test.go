package journal_test

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// TestInputsRoundTrip: every shape of input the shard can be handed comes back from the log as
// the shard was handed it: a value, a pointer, a nil pointer to a registered type, a type the
// shard has never heard of, text outside ASCII, an empty sender, the largest sequence number.
func TestInputsRoundTrip(t *testing.T) {
	t.Parallel()

	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())
	hash := hasher{catalog: live.catalog}

	inputs := []cardinal.Input{
		{Sender: player("a"), Seq: 1, Body: Bump{By: 3, Note: "héllo, 世界 🎮"}},
		{Sender: player("b"), Seq: ^uint64(0), Body: &Bump{By: 4, Note: ""}},
		{Sender: player("c"), Seq: 3, Body: (*Bump)(nil)},
		{Sender: player("d"), Seq: 4, Body: struct{ X int }{X: 1}},
		{Sender: player("e"), Seq: 5, Body: nil},
		{Sender: "", Seq: 6, Body: Bump{By: 5}},
		{Sender: cardinal.HostIdentity, Body: &Nudge{By: 2}},
		{Sender: player("f"), Seq: 7, Body: Bump{}},
		{Sender: player("g"), Seq: 8, Body: &Spawn{N: 3}},
	}

	res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
	require.NoError(t, err)
	require.Len(t, res.Replies, len(inputs))

	want := hash.outcomeOf(t, res)
	codes := make([]cardinal.ReplyCode, len(res.Replies))

	for i, reply := range res.Replies {
		codes[i] = reply.Code
	}

	require.NoError(t, j.Sync(testContext(t)))

	replica := newLab(t)
	replicaHash := hasher{catalog: replica.catalog}
	replayed := 0

	err = j.Replay(replica.shard, 1, 1, func(res cardinal.TickResult) {
		replayed++

		require.Equal(t, want, replicaHash.outcomeOf(t, res))

		for i, reply := range res.Replies {
			assert.Equal(t, codes[i], reply.Code, "input %d", i)
		}
	})
	require.NoError(t, err)
	require.Equal(t, 1, replayed)
	require.Equal(t, live.shard.Digest(), replica.shard.Digest())
	require.NoError(t, j.Close(testContext(t)))
}

// TestInputThatWillNotDecodeIsNeverMadeDurable: the shard runs whatever body it is handed, a
// string that is not valid UTF-8 included, and the wire package's decoder, which a replay has to
// use, refuses to give such a string back. So the journal's writer decodes every record before it
// writes it, and stops the journal at one that will not decode: the record is not written, the
// watermark never covers its tick, and a recovery comes back to the tick before it.
//
// This is a stopgap. With a decoder in the wire package that accepts whatever its encoder wrote,
// the record would be written and replayed like any other.
func TestInputThatWillNotDecodeIsNeverMadeDurable(t *testing.T) {
	t.Parallel()

	var reported errorLog

	storage := journal.NewMemStorage()
	live := newLab(t)

	opts := live.options()
	opts.OnError = reported.add

	j, driver, _ := live.start(t, storage, opts)
	r := rand.New(rand.NewPCG(51, 15))

	var ran history

	drive(t, live, driver, r, labMix{}, 5, &ran)
	require.NoError(t, j.Sync(testContext(t)))

	// The shard takes the command: nothing in the core minds the string.
	res, err := driver.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: player("a"), Seq: 1, Body: Bump{By: 1, Note: "\xff\xfe"}},
	}})
	require.NoError(t, err)
	require.Equal(t, cardinal.CodeOK, res.Replies[0].Code)

	require.Eventually(t, func() bool { return j.Err() != nil }, time.Minute, time.Millisecond)
	require.ErrorIs(t, j.Err(), journal.ErrFailed)
	require.ErrorIs(t, j.Err(), journal.ErrMalformedInput)
	require.ErrorContains(t, j.Err(), "tick 6 input 0")
	require.Equal(t, cardinal.TickNum(5), driver.Durable())

	_, err = driver.Tick(cardinal.TickInput{})
	require.ErrorIs(t, err, journal.ErrMalformedInput)
	require.ErrorIs(t, driver.Close(testContext(t)), journal.ErrMalformedInput)
	require.NotEmpty(t, reported.all())

	// Nothing of tick 6 reached storage, synced or not.
	entries, err := journal.ReadLog(testContext(t), storage)
	require.NoError(t, err)

	for _, e := range entries {
		require.LessOrEqual(t, e.Tick, uint64(5), "%+v", e)
	}

	second := newLab(t)
	j2, _, recovery := second.start(t, storage.Clone(), second.options())

	assert.Equal(t, cardinal.TickNum(5), recovery.Tick)
	assert.Equal(t, ran.digests[5], second.shard.Digest())
	require.NoError(t, j2.Close(testContext(t)))
}
