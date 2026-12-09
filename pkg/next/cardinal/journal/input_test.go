package journal_test

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// TestInputsRoundTrip: every shape of input the shard can be handed comes back from the log as
// the shard was handed it: a value, a pointer, a nil pointer to a registered type, a type the
// shard has never heard of, text outside ASCII and text that is not text, an empty sender, the
// largest sequence number, a value of a type that holds itself, and the acknowledgement of an
// outbox message as a value, as a pointer, as a nil pointer and from a sender that may not send it.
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
		{Sender: player("h"), Seq: 9, Body: Bump{By: 1, Note: "caf\xc3"}},
		{Sender: player("i"), Seq: 10, Body: treeOf(3)},
		{Sender: cardinal.HostIdentity, Body: cardinal.OutboxAck{ID: cardinal.OutboxID{Tick: 9, Seq: 2}}},
		{Sender: cardinal.HostIdentity, Body: &cardinal.OutboxAck{}},
		{Sender: cardinal.HostIdentity, Body: (*cardinal.OutboxAck)(nil)},
		{Sender: player("j"), Seq: 11, Body: cardinal.OutboxAck{}},
	}

	// What the shard made of each, which a replay has to make of it too.
	const (
		nilAck     = 13
		playersAck = 14
	)

	res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
	require.NoError(t, err)
	require.Len(t, res.Replies, len(inputs))
	require.True(t, res.Replies[nilAck-2].OK() && res.Replies[nilAck-1].OK(), "the host's acknowledgements")
	require.False(t, res.Replies[nilAck].OK(), "a pointer to no acknowledgement")
	require.False(t, res.Replies[playersAck].OK(), "an acknowledgement that is not the host's")

	want := hash.outcomeOf(t, res)
	codes := make([]cardinal.ReplyCode, len(res.Replies))

	for i, reply := range res.Replies {
		codes[i] = reply.Code
	}

	require.NoError(t, j.Sync(testContext(t)))

	// The log tells the acknowledgements from the bodies of types the shard does not know.
	entries, err := journal.ReadLog(testContext(t), storage)
	require.NoError(t, err)

	// The record, and its commit record after it.
	require.Equal(t, "commit", entries[len(entries)-1].Kind)

	record := entries[len(entries)-2]

	require.Equal(t, journal.LogEntry{
		Segment: record.Segment, Kind: "record", Tick: 1, Inputs: len(inputs), Acks: 4, Unknown: 2,
	}, record)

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

// TestInvalidUTF8IsLoggedAndReplayed: the shard runs whatever body it is handed, a string that is
// not valid UTF-8 included, and the log gives the string back as it was. The tick is logged, made
// durable, recovered and replayed like any other, and so is the message the tick posted, which
// carries the string into the outbox and from there into a snapshot.
func TestInvalidUTF8IsLoggedAndReplayed(t *testing.T) {
	t.Parallel()

	const bad = "\xff\xfe caf\xc3"

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())
	hash := hasher{catalog: live.catalog}

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(51, 15)), labMix{}, 5, &ran)

	inputs := []cardinal.Input{
		{Sender: player("a"), Seq: 1, Body: Bump{By: labParcelFrom, Note: bad}},
		{Sender: player("b"), Seq: 2, Body: &Bump{By: 1, Note: bad[:1]}},
	}

	res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
	require.NoError(t, err)
	require.Equal(t, cardinal.CodeOK, res.Replies[0].Code)
	require.Equal(t, cardinal.CodeOK, res.Replies[1].Code)

	// The first bump posted a parcel with its note in it; the second added two to the tally.
	parcel := Parcel{Sum: tally(t, live.shard).Sum - 2, Note: bad}

	require.NotEmpty(t, res.Changes.Outbox)
	require.Equal(t, parcel, res.Changes.Outbox[0].Value())

	want := hash.outcomeOf(t, res)

	require.NoError(t, j.Sync(ctx))
	require.NoError(t, j.Err())
	require.Equal(t, cardinal.TickNum(6), driver.Durable())
	require.Zero(t, j.Stats().Checked, "no record here has a body that needs checking")

	// A replay hands the shard the same strings, and it does the same with them.
	replica := newLab(t)
	replicaHash := hasher{catalog: replica.catalog}

	var got outcome

	require.NoError(t, j.Replay(replica.shard, 1, 6, func(res cardinal.TickResult) {
		got = replicaHash.outcomeOf(t, res)
	}))
	require.Equal(t, want, got)
	require.Equal(t, live.shard.Digest(), replica.shard.Digest())

	// So does a recovery from the log, after a kill.
	second := newLab(t)
	j2, _, recovery := second.start(t, storage.Clone(), second.options())

	assert.Equal(t, cardinal.TickNum(6), recovery.Tick)
	assert.Equal(t, 6, recovery.Replayed)
	assert.Equal(t, live.shard.Digest(), second.shard.Digest())
	require.NoError(t, j2.Close(ctx))

	// And a recovery from a snapshot alone, which holds the message with the string in it.
	require.NoError(t, driver.Close(ctx))

	third := newLab(t)
	j3, _, recovery := third.start(t, storage, third.options())

	assert.Equal(t, cardinal.TickNum(6), recovery.Snapshot)
	assert.Zero(t, recovery.Replayed)
	assert.Equal(t, live.shard.Digest(), third.shard.Digest())

	parcels, ok := third.shard.View().OutboxByName("lab.Parcel")
	require.True(t, ok)

	last := parcels.Message(parcels.Len() - 1)
	assert.Equal(t, cardinal.OutboxID{Tick: 6, Seq: 0}, last.ID)
	assert.Equal(t, parcel, last.Value())
	require.NoError(t, j3.Close(ctx))
}

// TestBodyNestedTooDeepIsNeverMadeDurable: the one body the shard runs and the log cannot give
// back is a value nested deeper than the wire decoder follows, which takes a type that holds
// itself. The journal's writer decodes the records that carry a body of such a type, and no
// others, before it writes them, and stops the journal at one that will not decode: the record is
// not written, the watermark never covers its tick, and a recovery comes back to the tick before.
func TestBodyNestedTooDeepIsNeverMadeDurable(t *testing.T) {
	t.Parallel()

	var reported errorLog

	storage := journal.NewMemStorage()
	live := newLab(t)

	opts := live.options()
	opts.OnError = reported.add

	j, driver, _ := live.start(t, storage, opts)
	hash := hasher{catalog: live.catalog}

	require.Equal(t, []string{"lab.Tree"}, j.UnboundedTypes())

	// A tree well inside what the decoder follows is a body like any other, by value and by
	// pointer, and so is a tree nobody built.
	deep := treeOf(wire.MaxDepth / 4)
	shallow := []cardinal.Input{
		{Sender: player("a"), Seq: 1, Body: deep},
		{Sender: player("b"), Seq: 2, Body: &deep},
		{Sender: player("c"), Seq: 3, Body: (*Tree)(nil)},
		{Sender: player("d"), Seq: 4, Body: Bump{By: 2}},
	}

	var wants []outcome

	for range 4 {
		res, err := driver.Tick(cardinal.TickInput{Inputs: shallow})
		require.NoError(t, err)
		require.Equal(t, cardinal.CodeOK, res.Replies[0].Code)

		wants = append(wants, hash.outcomeOf(t, res))
	}

	// A record with no tree in it is not one the writer decodes.
	res, err := driver.Tick(cardinal.TickInput{Inputs: shallow[3:]})
	require.NoError(t, err)

	wants = append(wants, hash.outcomeOf(t, res))

	require.NoError(t, j.Sync(testContext(t)))
	require.Equal(t, cardinal.TickNum(5), driver.Durable())
	require.Equal(t, uint64(4), j.Stats().Checked)

	replica := newLab(t)
	replicaHash := hasher{catalog: replica.catalog}

	require.NoError(t, j.Replay(replica.shard, 1, 5, func(res cardinal.TickResult) {
		require.Equal(t, wants[res.Tick-1], replicaHash.outcomeOf(t, res), "tick %d", res.Tick)
	}))

	digest := live.shard.Digest()

	// The shard takes a tree far deeper than that too: nothing in the core minds the depth.
	res, err = driver.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: player("d"), Seq: 5, Body: Bump{By: 2}},
		{Sender: player("a"), Seq: 6, Body: treeOf(wire.MaxDepth + wire.MaxDepth/2)},
	}})
	require.NoError(t, err)
	require.Equal(t, cardinal.CodeOK, res.Replies[1].Code)

	require.Eventually(t, func() bool { return j.Err() != nil }, time.Minute, time.Millisecond)
	require.ErrorIs(t, j.Err(), journal.ErrFailed)
	require.ErrorIs(t, j.Err(), journal.ErrMalformedInput)
	require.ErrorContains(t, j.Err(), "tick 6 input 1 (lab.Tree)")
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
	assert.Equal(t, digest, second.shard.Digest())
	require.NoError(t, j2.Close(testContext(t)))
}
