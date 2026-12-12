package journal_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// held returns the IDs of the messages a shard's outboxes hold, in ID order.
func held(shard *cardinal.Shard) []cardinal.OutboxID {
	view := shard.View()

	var ids []cardinal.OutboxID

	for i := range view.Outboxes() {
		box := view.Outbox(i)

		for at := range box.Len() {
			ids = append(ids, box.Message(at).ID)
		}
	}

	slices.SortFunc(ids, cardinal.OutboxID.Compare)

	return ids
}

func hostAck(id cardinal.OutboxID) cardinal.Input {
	return cardinal.Input{Sender: cardinal.HostIdentity, Body: cardinal.OutboxAck{ID: id}}
}

func hostAckPointer(id cardinal.OutboxID) cardinal.Input {
	return cardinal.Input{Sender: cardinal.HostIdentity, Body: &cardinal.OutboxAck{ID: id}}
}

// parcels returns bumps that each post a parcel.
func parcels(n int) []cardinal.Input {
	inputs := make([]cardinal.Input, n)

	for i := range inputs {
		inputs[i] = cardinal.Input{
			Sender: player("a"), Seq: uint64(i), Body: Bump{By: labParcelFrom + uint64(i), Note: "parcel"},
		}
	}

	return inputs
}

// TestOutboxAcksAreLoggedAndReplayed: an acknowledgement of an outbox message is an input the
// log holds as what it is, in each form the shard takes it in. A host acknowledges, by the IDs
// the results gave it, as a value and as a pointer; names a message that was never posted, one
// already acknowledged, the same one twice, one the very tick posts; sends a pointer to nothing;
// and a player sends one, which is not a player's to send. A replay of the log removes the same
// messages at the same ticks and answers every input the same way, and so does a recovery.
func TestOutboxAcksAreLoggedAndReplayed(t *testing.T) {
	t.Parallel()

	const ticks = 60

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())
	hash := hasher{catalog: live.catalog}

	var (
		// pending is what the host has seen posted and not yet seen acknowledged, oldest first.
		pending   []cardinal.OutboxID
		gone      []cardinal.OutboxID
		outcomes  = make([]outcome, 1, ticks+1)
		sent      int
		removed   int
		refused   int
		byValue   int
		byPointer int
	)

	for tick := cardinal.TickNum(1); tick <= ticks; tick++ {
		inputs := parcels(1 + int(tick%3))

		// want is what this tick's acknowledgements must remove, and ok what each input's reply
		// must say.
		var want []cardinal.OutboxID

		ok := slices.Repeat([]bool{true}, len(inputs))
		add := func(in cardinal.Input, accepted bool) {
			inputs = append(inputs, in)
			ok = append(ok, accepted)
			sent++
		}

		// The host is a few messages behind, so the outboxes are never empty between ticks.
		if len(pending) > 4 {
			add(hostAck(pending[0]), true)
			add(hostAckPointer(pending[1]), true)

			want = append(want, pending[0], pending[1])
			byValue, byPointer = byValue+1, byPointer+1

			if tick%4 == 0 {
				// The same message twice in one tick: it is removed once.
				add(hostAck(pending[1]), true)
			}
		}

		switch tick % 5 {
		case 0:
			add(hostAck(cardinal.OutboxID{Tick: 9000, Seq: 3}), true)
		case 1:
			add(hostAckPointer(cardinal.OutboxID{Tick: tick, Seq: 0}), true)
		case 2:
			add(cardinal.Input{Sender: cardinal.HostIdentity, Body: (*cardinal.OutboxAck)(nil)}, false)
		case 3:
			if len(gone) > 0 {
				add(hostAck(gone[0]), true)
			}
		case 4:
			// Not the host's to send: the message it names stays.
			if len(pending) > 2 {
				add(cardinal.Input{Sender: player("b"), Seq: 77, Body: cardinal.OutboxAck{ID: pending[2]}}, false)
			}
		}

		res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
		require.NoError(t, err)
		require.Len(t, res.Replies, len(inputs))

		for i, reply := range res.Replies {
			require.Equal(t, ok[i], reply.OK(), "tick %d input %d: %+v", tick, i, reply)

			if !reply.OK() {
				refused++
			}
		}

		slices.SortFunc(want, cardinal.OutboxID.Compare)
		require.True(t, slices.Equal(want, res.Changes.OutboxAcked),
			"tick %d: acknowledged %v, want %v", tick, res.Changes.OutboxAcked, want)
		require.NotEmpty(t, res.Changes.Outbox, "tick %d", tick)

		for seq, msg := range res.Changes.Outbox {
			require.Equal(t, cardinal.OutboxID{Tick: tick, Seq: uint32(seq)}, msg.ID)

			pending = append(pending, msg.ID)
		}

		pending = slices.DeleteFunc(pending, func(id cardinal.OutboxID) bool { return slices.Contains(want, id) })

		gone = append(gone, want...)
		removed += len(want)

		require.Equal(t, pending, held(live.shard), "tick %d", tick)

		outcomes = append(outcomes, hash.outcomeOf(t, res))
	}

	require.Greater(t, removed, ticks)
	require.Greater(t, refused, ticks/5)
	require.Positive(t, byValue)
	require.Positive(t, byPointer)
	require.NotEmpty(t, pending)
	require.NoError(t, j.Sync(ctx))

	// Every acknowledgement is in the log as one, and nothing is in it as a body the shard does
	// not know.
	entries, err := journal.ReadLog(ctx, storage)
	require.NoError(t, err)

	logged := 0

	for _, e := range entries {
		logged += e.Acks

		require.Zero(t, e.Unknown, "%+v", e)
	}

	require.Equal(t, sent, logged)

	wantBox, wantHeld := hash.outboxOf(t, live.shard)

	// A replay from the first tick.
	replica := newLab(t)
	replicaHash := hasher{catalog: replica.catalog}
	replayed := 0

	require.NoError(t, j.Replay(replica.shard, 1, ticks, func(res cardinal.TickResult) {
		replayed++

		require.Equal(t, outcomes[res.Tick], replicaHash.outcomeOf(t, res), "tick %d", res.Tick)
	}))
	require.Equal(t, ticks, replayed)
	require.Equal(t, live.shard.Digest(), replica.shard.Digest())

	gotBox, gotHeld := replicaHash.outboxOf(t, replica.shard)

	require.Equal(t, wantHeld, gotHeld)
	require.Equal(t, wantBox, gotBox)

	// A recovery after a kill, from a snapshot that holds messages and the log after it.
	second := newLab(t)
	secondHash := hasher{catalog: second.catalog}
	j2, _, recovery := second.start(t, storage.Crash(), second.options())

	require.Equal(t, cardinal.TickNum(ticks), recovery.Tick)
	require.Positive(t, recovery.Snapshot)
	require.Positive(t, recovery.Replayed)
	require.Equal(t, live.shard.Digest(), second.shard.Digest())
	require.Equal(t, pending, held(second.shard))

	gotBox, _ = secondHash.outboxOf(t, second.shard)

	require.Equal(t, wantBox, gotBox)
	require.NoError(t, j2.Close(ctx))
	require.NoError(t, j.Close(ctx))
}

// TestSnapshotCarriesUnacknowledgedMessages: a message that was posted and not acknowledged is
// state, so a snapshot holds it. A shard that recovers from the snapshot alone, with no log to
// replay, has the messages the live shard had, with the IDs, addresses and bodies they had, and
// an acknowledgement removes one from it as it would have from the live shard.
func TestSnapshotCarriesUnacknowledgedMessages(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)
	_, driver, _ := live.start(t, storage, live.options())
	hash := hasher{catalog: live.catalog}

	for tick := 1; tick <= 7; tick++ {
		_, err := driver.Tick(cardinal.TickInput{Inputs: parcels(2)})
		require.NoError(t, err)
	}

	// One from the middle is acknowledged, so the snapshot has to say which are left and not just
	// how many.
	res, err := driver.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		hostAck(cardinal.OutboxID{Tick: 3, Seq: 1}),
	}})
	require.NoError(t, err)
	require.Equal(t, []cardinal.OutboxID{{Tick: 3, Seq: 1}}, res.Changes.OutboxAcked)

	want := held(live.shard)
	wantBox, wantHeld := hash.outboxOf(t, live.shard)

	// Two parcels a tick, and a receipt from the clerk at ticks 3 and 6, less the one acknowledged.
	require.Len(t, want, 7*2+2-1)
	require.Equal(t, len(want), wantHeld)
	require.NotContains(t, want, cardinal.OutboxID{Tick: 3, Seq: 1})

	// A clean stop leaves a snapshot of the last tick, and the next start replays nothing.
	require.NoError(t, driver.Close(ctx))

	second := newLab(t)
	secondHash := hasher{catalog: second.catalog}
	j2, driver2, recovery := second.start(t, storage, second.options())

	require.Equal(t, cardinal.TickNum(8), recovery.Snapshot)
	require.Zero(t, recovery.Replayed)
	require.False(t, recovery.Rerun)
	require.Equal(t, live.shard.Digest(), second.shard.Digest())
	require.Equal(t, want, held(second.shard))

	gotBox, _ := secondHash.outboxOf(t, second.shard)

	require.Equal(t, wantBox, gotBox)

	box, ok := second.shard.View().OutboxByName("lab.Parcel")
	require.True(t, ok)

	first := box.Message(0)

	assert.Equal(t, cardinal.OutboxID{Tick: 1, Seq: 0}, first.ID)
	assert.Equal(t, labDepot, first.To)
	assert.Equal(t, Parcel{Sum: labParcelFrom + uint64(len("parcel")), Note: "parcel"}, first.Value())

	receipts, ok := second.shard.View().OutboxByName("lab.Receipt")
	require.True(t, ok)
	require.Equal(t, 2, receipts.Len())
	assert.Equal(t, labLedger, receipts.Message(0).To)

	// The recovered shard takes an acknowledgement of a message it never posted itself.
	res, err = driver2.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		hostAckPointer(cardinal.OutboxID{Tick: 1, Seq: 0}), hostAck(receipts.Message(1).ID),
	}})
	require.NoError(t, err)
	require.Equal(t, []cardinal.OutboxID{{Tick: 1, Seq: 0}, {Tick: 6, Seq: 2}}, res.Changes.OutboxAcked)
	require.Len(t, held(second.shard), len(want)-2+1, "two gone, and tick 9's receipt posted")
	require.NoError(t, j2.Close(ctx))
}

// TestRestoreWithUnacknowledgedMessages: a shard recovered at a tick where its outboxes hold
// messages goes on exactly as the shard that was never interrupted. For every later tick the
// digest, the changes, the messages posted, the messages acknowledged and the replies are the
// uninterrupted run's; and among the acknowledgements that arrive after the restore are ones for
// messages posted before it, which only a shard that got its outboxes back can honour.
func TestRestoreWithUnacknowledgedMessages(t *testing.T) {
	t.Parallel()

	const ticks = 240

	for seed := range uint64(6) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()

			ctx := testContext(t)
			storage := journal.NewMemStorage()
			live := newLab(t)
			j, driver, _ := live.start(t, storage, live.options())
			hash := hasher{catalog: live.catalog}
			r := rand.New(rand.NewPCG(seed, 0x0b0c))
			mix := labMix{poison: 60, whistle: 15}

			// Restore points: a snapshot tick, the tick after one, and ticks between.
			points := []cardinal.TickNum{labEvery * 3, labEvery*3 + 1}
			for len(points) < 8 {
				points = append(points, cardinal.TickNum(2+r.IntN(ticks-40)))
			}

			slices.Sort(points)
			points = slices.Compact(points)

			type restorePoint struct {
				storage *journal.MemStorage
				box     uint64
				held    []cardinal.OutboxID
			}

			var ran history

			stores := map[cardinal.TickNum]restorePoint{}
			posted, acked := 0, 0

			for tick := cardinal.TickNum(1); tick <= ticks; tick++ {
				drive(t, live, driver, r, mix, 1, &ran)

				if !slices.Contains(points, tick) {
					continue
				}

				require.NoError(t, j.Sync(ctx))

				box, _ := hash.outboxOf(t, live.shard)
				stores[tick] = restorePoint{storage: storage.Clone(), box: box, held: held(live.shard)}
			}

			require.NoError(t, j.Close(ctx))

			var (
				restores, withMessages int
				// honoured counts the acknowledgements, after a restore, of messages posted before it.
				honoured int
				// stale counts the restore points at which a message older than the host's lag was
				// still held: one the host forgot, or one it will never name.
				stale int
			)

			for _, at := range points {
				point := stores[at]

				second := newLab(t)
				secondHash := hasher{catalog: second.catalog}
				j2, driver2, recovery := second.start(t, point.storage.Crash(), second.options())

				require.Equal(t, at, recovery.Tick)
				require.Equal(t, ran.digests[at], second.shard.Digest())
				require.Equal(t, point.held, held(second.shard), "restored at tick %d", at)

				box, _ := secondHash.outboxOf(t, second.shard)

				require.Equal(t, point.box, box, "restored at tick %d", at)

				restores++

				if len(point.held) > 0 {
					withMessages++
				}

				if len(point.held) > 0 && point.held[0].Tick+2*labAckLag < at {
					stale++
				}

				for tick := at + 1; tick <= ticks; tick++ {
					res, err := driver2.Tick(cardinal.TickInput{Inputs: ran.inputs[tick]})
					require.NoError(t, err)
					require.Equal(t, ran.outcomes[tick], secondHash.outcomeOf(t, res),
						"restored at %d, tick %d", at, tick)

					for _, id := range res.Changes.OutboxAcked {
						if id.Tick <= at {
							honoured++
						}
					}

					if at == points[0] {
						posted += len(res.Changes.Outbox)
						acked += len(res.Changes.OutboxAcked)
					}
				}

				require.NoError(t, j2.Close(ctx))
			}

			t.Logf("%d restores, %d with messages held (%d with messages older than the host's lag); "+
				"%d acknowledgements after a restore of messages posted before it; "+
				"after the first restore %d messages posted, %d acknowledged",
				restores, withMessages, stale, honoured, posted, acked)

			// The run has to have exercised what the test is about.
			require.Equal(t, restores, withMessages, "every restore point had messages held")
			require.Positive(t, stale)
			require.Positive(t, honoured)
			require.Greater(t, acked, 50)
			require.Greater(t, posted, 50)
		})
	}
}

// TestAckOnAnAbortedTick: an acknowledgement in a tick that aborts is lost with the attempt, as
// everything the attempt did is. The driver runs the tick again without its commands, and the
// acknowledgements stay in, as signals do: they are the host's, and the host has no way to know
// they have to be sent again. The tick that commits removes the messages, and a replay does the
// same from the log.
func TestAckOnAnAbortedTick(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)

	aborts := 0

	opts := live.options()
	opts.OnAbort = func(cardinal.TickNum, error) { aborts++ }

	j, driver, _ := live.start(t, storage, opts)
	hash := hasher{catalog: live.catalog}

	var outcomes []outcome

	tick := func(inputs ...cardinal.Input) cardinal.TickResult {
		res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
		require.NoError(t, err)

		outcomes = append(outcomes, hash.outcomeOf(t, res))

		return res
	}

	tick(parcels(3)...)
	tick(parcels(1)...)

	first := cardinal.OutboxID{Tick: 1}
	second := cardinal.OutboxID{Tick: 1, Seq: 1}
	third := cardinal.OutboxID{Tick: 1, Seq: 2}

	// The tick panics at the poison. Its bump is a command and is taken out of the second
	// attempt; the acknowledgements are not.
	res := tick(
		hostAck(first),
		cardinal.Input{Sender: player("a"), Seq: 1, Body: Poison{}},
		hostAckPointer(third),
		cardinal.Input{Sender: player("b"), Seq: 2, Body: Bump{By: labParcelFrom}},
		cardinal.Input{Sender: cardinal.HostIdentity, Body: (*cardinal.OutboxAck)(nil)},
	)

	require.Equal(t, 1, aborts)
	require.Equal(t, cardinal.TickNum(3), res.Tick)
	require.Equal(t, []cardinal.OutboxID{first, third}, res.Changes.OutboxAcked)

	codes := make([]cardinal.ReplyCode, len(res.Replies))
	for i, reply := range res.Replies {
		codes[i] = reply.Code
	}

	assert.Equal(t, cardinal.CodeOK, codes[0])
	assert.Equal(t, cardinal.CodeInternal, codes[1])
	assert.Equal(t, cardinal.CodeOK, codes[2])
	assert.Equal(t, cardinal.CodeInternal, codes[3])
	assert.NotEqual(t, cardinal.CodeOK, codes[4])
	assert.NotEqual(t, cardinal.CodeInternal, codes[4], "refused by the shard, and not by the driver")

	// The bump was taken out, so no parcel was posted: only the clerk's receipt.
	require.Len(t, res.Changes.Outbox, 1)
	require.Equal(t, []cardinal.OutboxID{second, {Tick: 2}, {Tick: 3}}, held(live.shard))

	require.NoError(t, j.Sync(ctx))
	require.Equal(t, []string{"record", "abort", "commit"}, logKinds(t, storage, 3))

	// The log as a kill leaves it before the tick's commit record, which waits for the next tick's
	// batch: the record and the abort are the last things in it, and nothing says whether the
	// second attempt committed.
	killed := storage.Crash()
	require.Equal(t, cardinal.TickNum(3), cutLastCommit(t, killed))

	afterAbort, heldAfterAbort := live.shard.Digest(), held(live.shard)

	entries, err := journal.ReadLog(ctx, killed)
	require.NoError(t, err)
	require.Equal(t, "record", entries[len(entries)-2].Kind)
	require.Equal(t, 3, entries[len(entries)-2].Acks, "the two acknowledgements and the pointer to none")

	tick(hostAck(second))
	require.NoError(t, j.Sync(ctx))

	// The replay does not run the attempt that aborted, and removes the same messages.
	replica := newLab(t)
	replicaHash := hasher{catalog: replica.catalog}

	require.NoError(t, j.Replay(replica.shard, 1, 4, func(res cardinal.TickResult) {
		require.Equal(t, outcomes[res.Tick-1], replicaHash.outcomeOf(t, res), "tick %d", res.Tick)
	}))
	require.Equal(t, live.shard.Digest(), replica.shard.Digest())
	require.Equal(t, held(live.shard), held(replica.shard))

	// The recovery from the kill makes the second attempt itself, acknowledgements included.
	recovered := newLab(t)
	j2, _, recovery := recovered.start(t, killed, recovered.options())

	require.Equal(t, cardinal.TickNum(3), recovery.Tick)
	require.True(t, recovery.Rerun)
	require.Equal(t, afterAbort, recovered.shard.Digest())
	require.Equal(t, heldAfterAbort, held(recovered.shard))
	require.NoError(t, j2.Close(ctx))
	require.NoError(t, j.Close(ctx))
}

// TestAckOnAHaltedTick: a tick that aborts twice did not happen, and neither did its
// acknowledgements: the messages they named are still in the outboxes of the shard that recovers,
// and the acknowledgements come back with the tick's other inputs, in the forms they were sent
// in, for the host to send again.
func TestAckOnAHaltedTick(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())

	_, err := driver.Tick(cardinal.TickInput{Inputs: parcels(3)})
	require.NoError(t, err)

	before := held(live.shard)
	digest := live.shard.Digest()

	first, third := cardinal.OutboxID{Tick: 1}, cardinal.OutboxID{Tick: 1, Seq: 2}
	poison := []cardinal.Input{
		hostAck(first),
		{Sender: cardinal.HostIdentity, Body: Meltdown{}},
		hostAckPointer(third),
		{Sender: cardinal.HostIdentity, Body: (*cardinal.OutboxAck)(nil)},
		{Sender: player("a"), Seq: 5, Body: &Bump{By: labParcelFrom, Note: "late"}},
	}

	_, err = driver.Tick(cardinal.TickInput{Inputs: poison})

	var halt *journal.HaltError

	require.ErrorAs(t, err, &halt)
	require.ErrorIs(t, err, cardinal.ErrShardHalted)
	require.NoError(t, halt.Durable)
	require.Equal(t, before, held(live.shard), "nothing was acknowledged")
	require.NoError(t, driver.Close(ctx))

	// Twice over on the same storage: every start reports the halt until a tick commits in its
	// place.
	left := storage.Clone()

	for range 2 {
		second := newLab(t)
		j2, _, recovery := second.start(t, left, second.options())

		require.Equal(t, cardinal.TickNum(1), recovery.Tick)
		require.Equal(t, digest, second.shard.Digest())
		require.Equal(t, before, held(second.shard))
		require.NotNil(t, recovery.Halt)
		require.Equal(t, cardinal.TickNum(2), recovery.Halt.Tick)

		// The bodies are values now, whatever they were sent as; a pointer to nothing is still that.
		want := []cardinal.Input{
			hostAck(first),
			{Sender: cardinal.HostIdentity, Body: Meltdown{}},
			hostAck(third),
			{Sender: cardinal.HostIdentity, Body: (*cardinal.OutboxAck)(nil)},
			{Sender: player("a"), Seq: 5, Body: Bump{By: labParcelFrom, Note: "late"}},
		}

		require.Equal(t, want, recovery.Halt.Inputs)
		require.NoError(t, j2.Close(ctx))
	}

	// The host leaves out the signal that halted the shard and sends the rest again.
	third2 := newLab(t)
	j3, driver3, recovery := third2.start(t, storage, third2.options())

	require.NotNil(t, recovery.Halt)

	again := slices.DeleteFunc(slices.Clone(recovery.Halt.Inputs), func(in cardinal.Input) bool {
		_, melts := in.Body.(Meltdown)

		return melts
	})

	res, err := driver3.Tick(cardinal.TickInput{Inputs: again})
	require.NoError(t, err)
	require.Equal(t, cardinal.TickNum(2), res.Tick)
	require.Equal(t, []cardinal.OutboxID{first, third}, res.Changes.OutboxAcked)
	require.Len(t, res.Changes.Outbox, 1)
	require.NoError(t, j3.Close(ctx))
	require.ErrorIs(t, j.Close(ctx), journal.ErrClosed)
}
