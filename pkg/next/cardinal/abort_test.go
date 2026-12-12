package cardinal_test

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Hand-written operations for the fuzz systems (see fuzz_test.go and model_test.go).

func fzSpawn() fzOp                                  { return fzOp{Kind: opSpawn} }
func fzDestroy(e cardinal.Entity) fzOp               { return fzOp{Kind: opDestroy, E: e} }
func fzSetA(e cardinal.Entity, v int64) fzOp         { return fzOp{Kind: opSetA, E: e, V: v} }
func fzSetB(e cardinal.Entity, v int64) fzOp         { return fzOp{Kind: opSetB, E: e, V: v} }
func fzMutB(e cardinal.Entity, v int64) fzOp         { return fzOp{Kind: opMutB, E: e, V: v} }
func fzTakeA(slot uint8, e cardinal.Entity) fzOp     { return fzOp{Kind: opTakeA, P: slot, E: e} }
func fzWriteA(slot uint8, v int64) fzOp              { return fzOp{Kind: opWriteA, P: slot, V: v} }
func fzDeleteA(e cardinal.Entity) fzOp               { return fzOp{Kind: opDeleteA, E: e} }
func fzDeleteB(e cardinal.Entity) fzOp               { return fzOp{Kind: opDeleteB, E: e} }
func fzSignal(v int64) fzOp                          { return fzOp{Kind: opSignal, V: v} }
func fzEmit(e cardinal.Entity, v int64) fzOp         { return fzOp{Kind: opEmit, E: e, V: v} }
func fzStateSet(v int64) fzOp                        { return fzOp{Kind: opStateSet, V: v} }
func fzStateTake() fzOp                              { return fzOp{Kind: opStateTake} }
func fzStateWrite(v int64) fzOp                      { return fzOp{Kind: opStateWrite, V: v} }
func fzUrgentA(e cardinal.Entity) fzOp               { return fzOp{Kind: opUrgentA, E: e} }
func fzPanic() fzOp                                  { return fzOp{Kind: opPanic} }
func fzSpawnChild(parent cardinal.Entity) fzOp       { return fzOp{Kind: opSpawnChild, E: parent} }
func fzPush(queue uint8, v int64) fzOp               { return fzOp{Kind: opPush, P: queue, V: v} }
func fzDrain(queue uint8, count int64) fzOp          { return fzOp{Kind: opDrain, P: queue, V: count} }
func fzKeepSet(v int64) fzOp                         { return fzOp{Kind: opKeepSet, V: v} }
func fzFloatB(e cardinal.Entity, v int64) fzOp       { return fzOp{Kind: opFloatB, E: e, V: v} }
func fzResetRun() fzOp                               { return fzOp{Kind: opReset} }
func fzMailTo(addr uint8, v int64) fzOp              { return fzOp{Kind: opPost, P: fzPostTarget(0, addr), V: v} }
func fzParcelTo(addr uint8, v int64) fzOp            { return fzOp{Kind: opPost, P: fzPostTarget(1, addr), V: v} }
func fzAccept(ops ...fzOp) fzCmdSpec                 { return fzCmdSpec{outcome: outcomeOK, ops: ops} }
func fzReject(ops ...fzOp) fzCmdSpec                 { return fzCmdSpec{outcome: outcomeReject, ops: ops} }
func fzOutcome(outcome uint8, ops ...fzOp) fzCmdSpec { return fzCmdSpec{outcome: outcome, ops: ops} }

// nextSpawns returns the IDs the next n spawns will get, without spawning.
func (h *fzHarness) nextSpawns(n int) []cardinal.Entity {
	probe := h.d.m.clone()
	out := make([]cardinal.Entity, n)

	for i := range out {
		out[i] = probe.spawn()
	}

	return out
}

// fzSnapshot is the whole state of a shard built from the fuzz module, read through its View
// without the digest: two shards hold the same state exactly when their snapshots are equal.
type fzSnapshot struct {
	Tick        cardinal.TickNum
	InitPending bool
	SpawnSeq    uint64
	Slots       []cardinal.EntitySlot
	Free        []uint32
	A           []string
	B           []string
	StateN      int64
	StateLog    []int64
	SigLog      []int64
	Keep        fzKeep
	Jobs        []fzJob
	ShardJobs   []fzShardJob
	Mail        []cardinal.Posted[fzMail]
	Parcels     []string
}

func snapshotOf(t *testing.T, s *cardinal.Shard) fzSnapshot {
	t.Helper()

	view := s.View()
	snap := fzSnapshot{
		Tick:        view.Tick(),
		InitPending: view.InitPending(),
		SpawnSeq:    view.SpawnSeq(),
		Free:        append([]uint32(nil), view.FreeList()...), // nil when empty, however it got empty
		Jobs:        cardinal.QueueItems[fzJob](s),
		ShardJobs:   cardinal.QueueItems[fzShardJob](s),
		Mail:        cardinal.OutboxOf[fzMail](s),
	}

	for _, parcel := range cardinal.OutboxOf[fzParcel](s) {
		snap.Parcels = append(snap.Parcels, fmt.Sprintf("%s to %q: %s", parcel.ID, parcel.To, dumpParcel(parcel.Body)))
	}

	for i := range view.EntitySlots() {
		snap.Slots = append(snap.Slots, view.EntitySlot(i))
	}

	tableA, ok := view.TableByName("fz.fzA")
	require.True(t, ok)

	for i := range tableA.Len() {
		e, ptr := tableA.Row(i)
		snap.A = append(snap.A, fmt.Sprintf("%s=%d", e, (*fzA)(ptr).V))
	}

	tableB, ok := view.TableByName("fz.fzB")
	require.True(t, ok)

	for i := range tableB.Len() {
		e, ptr := tableB.Row(i)
		snap.B = append(snap.B, fmt.Sprintf("%s=%s", e, dumpB((*fzB)(ptr))))
	}

	state, _ := cardinal.GetSingleton[fzState](s)
	snap.StateN, snap.StateLog = state.N, slices.Collect(state.Log.Values())

	sigLog, _ := cardinal.GetSingleton[fzSigLog](s)
	snap.SigLog = slices.Collect(sigLog.Seen.Values())
	snap.Keep, _ = cardinal.GetSingleton[fzKeep](s)

	return snap
}

// dumpB writes a row out as the state it is: a float by its bits, a NaN as "NaN" whatever bits
// it has.
func dumpB(b *fzB) string {
	float := fmt.Sprintf("%016x", math.Float64bits(b.F))
	if math.IsNaN(b.F) {
		float = "NaN"
	}

	return fmt.Sprintf("%q %v %s", b.Name, slices.Collect(b.Items.Values()), float)
}

// dumpParcel writes a parcel out as the state it is.
func dumpParcel(p fzParcel) string {
	return fmt.Sprintf("%d %q %v", p.V, p.Label, slices.Collect(p.Items.Values()))
}

// dumpResult writes out everything a tick reported: replies, the ChangeSet with the values its
// row and message pointers lead to, and the digest.
func dumpResult(res cardinal.TickResult) string {
	var b strings.Builder

	fmt.Fprintf(&b, "tick %d digest %016x reset %t\n", res.Tick, res.Digest, res.Changes.Reset)

	for _, reply := range res.Replies {
		fmt.Fprintf(&b, "reply %d %s %s %q\n", reply.Seq, reply.Sender, reply.Code, reply.Message)
	}

	row := func(name string, r cardinal.Row) string {
		if name == "fz.fzA" {
			return fmt.Sprintf("%s=%d", r.Entity, (*fzA)(r.Ptr).V)
		}

		return fmt.Sprintf("%s=%s", r.Entity, dumpB((*fzB)(r.Ptr)))
	}

	cs := res.Changes
	for _, change := range cs.Tables {
		fmt.Fprintf(&b, "table %s (%s)\n", change.Name, change.Visibility)

		for _, r := range change.Inserted {
			fmt.Fprintf(&b, "  + %s\n", row(change.Name, r))
		}

		for _, r := range change.Updated {
			fmt.Fprintf(&b, "  ~ %s\n", row(change.Name, r))
		}

		fmt.Fprintf(&b, "  - %v\n  ! %v\n", change.Deleted, change.Urgent)
	}

	for _, change := range cs.Singletons {
		fmt.Fprintf(&b, "singleton %s\n", change.Name)
	}

	for _, change := range cs.Queues {
		fmt.Fprintf(&b, "queue %s -%d +%d\n", change.Name, change.Popped, change.Pushed)
	}

	for _, msg := range cs.Outbox {
		body := fmt.Sprint(msg.Value())
		if parcel, ok := msg.Value().(fzParcel); ok {
			body = dumpParcel(parcel)
		}

		fmt.Fprintf(&b, "posted %s %s to %q: %s\n", msg.Entry.Name, msg.ID, msg.To, body)
	}

	fmt.Fprintf(&b, "acked %v\n", cs.OutboxAcked)
	fmt.Fprintf(&b, "events %v\nspawned %v\ndestroyed %v\n", cardinal.EventsOf[fzEv](cs), cs.Spawned, cs.Destroyed)

	return b.String()
}

// busyTick is a tick that writes through every path the runtime has: Mut pointers taken before
// Each and inside commands, sets, inserts, deletes, destroys, spawns, signals, events, the
// singleton, urgent marks, an accepted command and a rejected one. e is a prefilled population;
// next is the IDs the tick's spawns will get.
func busyTick(e, next []cardinal.Entity) fzSpec {
	return fzSpec{
		pre: []fzOp{
			fzTakeA(0, e[1]), fzWriteA(0, 111),
			fzSetA(e[2], 5), fzSetA(e[3], 9),
			fzDeleteA(e[4]), fzDeleteB(e[5]),
			fzDestroy(e[7]),
			fzSpawn(), fzSetA(next[0], 1), fzSetB(next[0], 3),
			fzSignal(7), fzEmit(e[1], 8),
			fzStateSet(9), fzStateTake(), fzStateWrite(10),
			fzUrgentA(e[1]), fzMutB(e[10], 4),
		},
		cmds: []fzCmdSpec{
			fzAccept(
				fzWriteA(0, 222), fzTakeA(1, e[8]), fzWriteA(1, 5),
				fzSpawn(), fzSetB(next[1], 6), fzDestroy(e[11]), fzDeleteB(e[13]),
				fzSignal(8), fzEmit(e[2], 9), fzStateWrite(11),
			),
			fzReject(
				fzWriteA(0, 333), fzWriteA(1, 6), fzSpawn(), fzDestroy(e[14]),
				fzSetA(e[16], 77), fzDeleteA(e[2]), fzStateSet(12), fzUrgentA(e[2]), fzMutB(e[10], 5),
				fzSignal(9), fzEmit(e[3], 10),
			),
		},
	}
}

// TestAbortEqualsNeverRan: a tick that panics leaves the shard exactly as it was. The state read
// row by row, the tick number and the digest are those from before the tick; they are those of a
// shard that never ran it; and the two shards then run on in step, giving the same IDs to new
// entities, the same ChangeSets, the same replies and the same digests.
func TestAbortEqualsNeverRan(t *testing.T) {
	t.Parallel()

	const population = 70 // more than one table page

	for _, tc := range []struct {
		name   string
		system string
		panic  string
		poison func(spec *fzSpec, e []cardinal.Entity)
	}{
		{
			name: "panic before Each", system: "fz.fzSystem", panic: "fuzz: op panic",
			poison: func(spec *fzSpec, _ []cardinal.Entity) {
				spec.pre = append(spec.pre, fzPanic())
			},
		},
		{
			name: "panic inside a command, after Mut", system: "fz.fzSystem", panic: "fuzz: op panic",
			poison: func(spec *fzSpec, e []cardinal.Entity) {
				spec.cmds = append(spec.cmds, fzAccept(
					fzWriteA(0, 444), fzTakeA(2, e[17]), fzWriteA(2, 1), fzSetA(e[19], 2), fzPanic(),
				))
			},
		},
		{
			name: "a command ends in a panic", system: "fz.fzSystem", panic: "fuzz: command panic",
			poison: func(spec *fzSpec, e []cardinal.Entity) {
				spec.cmds = append(spec.cmds, fzOutcome(outcomePanic, fzWriteA(1, 3), fzDestroy(e[19])))
			},
		},
		{
			name: "panic after Each", system: "fz.fzSystem", panic: "fuzz: op panic",
			poison: func(spec *fzSpec, e []cardinal.Entity) {
				spec.post = []fzOp{fzWriteA(0, 555), fzDeleteA(e[19]), fzSpawn(), fzPanic()}
			},
		},
		{
			// The system recovers the panic and runs on: its script after Each writes, spawns and
			// destroys with the command's savepoint still open. None of it may be left.
			name: "a system recovers a command's panic and carries on", system: "fz.fzSystem", panic: fzRecoveredPanic,
			poison: func(spec *fzSpec, e []cardinal.Entity) {
				spec.cmds = append(spec.cmds,
					fzOutcome(outcomeSwallow, fzWriteA(1, 3), fzDestroy(e[19]), fzSetB(e[18], 22), fzPush(0, 9)),
					// Never reached: Each ended with the panic.
					fzAccept(fzSetA(e[17], 1)),
				)
				spec.post = []fzOp{fzSetA(e[16], 5), fzSpawn(), fzDeleteA(e[15]), fzFloatB(e[14], 5), fzResetRun()}
			},
		},
		{
			name: "a system recovers a command's panic, then panics", system: "fz.fzSystem", panic: fzOpPanic,
			poison: func(spec *fzSpec, e []cardinal.Entity) {
				spec.cmds = append(spec.cmds, fzOutcome(outcomeSwallow, fzSetA(e[19], 2)))
				spec.post = []fzOp{fzSetA(e[16], 5), fzPanic()}
			},
		},
		{
			name: "the last system recovers a command's panic", system: "fz.fzSecond", panic: fzRecoveredPanic,
			poison: func(spec *fzSpec, e []cardinal.Entity) {
				spec.cmds2 = []fzCmdSpec{
					fzAccept(fzTakeA(0, e[1]), fzWriteA(0, 7)),
					fzOutcome(outcomeSwallow, fzWriteA(0, 8), fzDestroy(e[20]), fzDrain(0, 1)),
					fzAccept(fzSetA(e[2], 9)),
				}
			},
		},
		{
			name: "panic in a later system", system: "fz.fzSecond", panic: "fuzz: op panic",
			poison: func(spec *fzSpec, e []cardinal.Entity) {
				spec.post = []fzOp{fzSetA(e[19], 6)}
				spec.cmds2 = []fzCmdSpec{
					fzAccept(fzTakeA(0, e[1]), fzWriteA(0, 7), fzSignal(10)),
					fzReject(fzWriteA(0, 8), fzDestroy(e[20])),
					fzAccept(fzWriteA(0, 9), fzMutB(e[10], 6), fzPanic()),
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ran, never := newFzHarness(t, nil), newFzHarness(t, nil)
			e := ran.prefill(t, population)
			never.prefill(t, population)

			// Some history first, so the tables are not in spawn order and the free list holds three
			// slots: one for each spawn of the busy tick, the rejected command's included.
			warm := fzSpec{pre: []fzOp{
				fzDestroy(e[25]), fzDestroy(e[26]), fzDestroy(e[27]),
				fzDeleteA(e[28]), fzSetA(e[29], 50), fzStateSet(1), fzSignal(2),
			}}

			for _, h := range []*fzHarness{ran, never} {
				_, err := h.run(t, h.d.build(warm), false)
				require.NoError(t, err)
			}

			before := snapshotOf(t, ran.first)
			digest, tickNum := ran.first.Digest(), ran.first.TickNum()

			// Twice: an aborted tick can be run again, aborts again, and still leaves nothing.
			for range 2 {
				spec := busyTick(e, ran.nextSpawns(4))
				tc.poison(&spec, e)

				step := ran.d.build(spec)
				require.True(t, step.abort, "the poison tick must panic")

				res, err := ran.run(t, step, false)
				require.ErrorIs(t, err, cardinal.ErrTickAborted)

				var abort *cardinal.AbortError

				require.ErrorAs(t, err, &abort)
				assert.Equal(t, tc.system, abort.System)
				assert.Equal(t, tc.panic, abort.Panic)
				assert.NotEmpty(t, abort.Stack)
				assert.Contains(t, err.Error(), tc.panic)
				assert.Empty(t, res.Replies)
				assert.Empty(t, res.Changes.Tables)

				require.Equal(t, before, snapshotOf(t, ran.first), "the state changed")
				require.Equal(t, digest, ran.first.Digest())
				require.Equal(t, digest, ran.first.RecomputeDigest())
				require.Equal(t, tickNum, ran.first.TickNum())
				require.Equal(t, snapshotOf(t, never.first), snapshotOf(t, ran.first))
				require.Equal(t, never.first.Digest(), ran.first.Digest())
			}

			// Both shards now run the same busy tick, unpoisoned, then more. It spawns, so a slot
			// the aborted tick took and did not give back would show as a different ID.
			for round := range 3 {
				var results [2]string

				for i, h := range []*fzHarness{ran, never} {
					spec := busyTick(e[round*20:], h.nextSpawns(4))
					spec.post = []fzOp{fzSpawn(), fzSpawn()}

					res, err := h.run(t, h.d.build(spec), false)
					require.NoError(t, err)

					results[i] = dumpResult(res)
				}

				require.Equal(
					t,
					results[1],
					results[0],
					"round %d: the shard that aborted reports a different tick",
					round,
				)
				require.Equal(t, snapshotOf(t, never.first), snapshotOf(t, ran.first))
			}
		})
	}
}

// TestDroppedWritesCountOnlyWhatHappened: a rejected command and an aborted tick take back the
// dropped writes they counted, so the counter of a shard that aborted a tick is the counter of a
// shard that never ran it.
func TestDroppedWritesCountOnlyWhatHappened(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	e := h.prefill(t, 6)

	_, err := h.run(t, h.d.build(fzSpec{pre: []fzOp{fzDestroy(e[0])}}), false)
	require.NoError(t, err)
	require.Zero(t, h.first.DroppedWrites())

	// A write to an entity that is gone counts where it happened: before Each, in the accepted
	// command, after Each. The ones in the rejected and the failed command were undone with them.
	_, err = h.run(t, h.d.build(fzSpec{
		pre: []fzOp{fzSetA(e[0], 1)},
		cmds: []fzCmdSpec{
			fzReject(fzSetA(e[0], 2), fzSpawnChild(e[0])),
			fzAccept(fzSetA(e[0], 3)),
			fzOutcome(outcomeError, fzSetB(e[0], 4), fzSetA(e[0], 4)),
		},
		post: []fzOp{fzSpawnChild(e[0])},
	}), false)
	require.NoError(t, err)

	for _, s := range []*cardinal.Shard{h.first, h.second} {
		assert.Equal(t, uint64(3), s.DroppedWrites())
	}

	// A tick that aborts counted nothing, whether it panicked or its system swallowed a panic.
	for _, outcome := range []uint8{outcomePanic, outcomeSwallow} {
		step := h.d.build(fzSpec{
			pre:  []fzOp{fzSetA(e[0], 5)},
			cmds: []fzCmdSpec{fzAccept(fzSetA(e[0], 6)), fzOutcome(outcome, fzSpawnChild(e[0]))},
			post: []fzOp{fzSetA(e[0], 7)},
		})

		_, err = h.run(t, step, false)
		require.ErrorIs(t, err, cardinal.ErrTickAborted)

		for _, s := range []*cardinal.Shard{h.first, h.second} {
			assert.Equal(t, uint64(3), s.DroppedWrites())
		}
	}
}

// TestTwinShardsHoldDifferentNaNBits: the harness's claim that its two shards hold every NaN with
// different bits is true of the NaNs their systems write, in both fuzz systems and through Set and
// through Mut, and of the ones written from outside a tick. The digests agree all the same.
func TestTwinShardsHoldDifferentNaNBits(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	e := h.prefill(t, 12)

	bitsOf := func(s *cardinal.Shard, entity cardinal.Entity) uint64 {
		row, ok := cardinal.Get[fzB](s, entity)
		require.True(t, ok, "fzB[%s]", entity)
		require.True(t, math.IsNaN(row.F), "fzB[%s] holds %v", entity, row.F)

		return math.Float64bits(row.F)
	}

	differ := func(entity cardinal.Entity, how string) {
		t.Helper()
		require.NotEqual(t, bitsOf(h.first, entity), bitsOf(h.second, entity), how)
	}

	// Prefill wrote bValue(11) to e[11] from outside a tick.
	differ(e[11], "a row set outside a tick")

	_, err := h.run(t, h.d.build(fzSpec{
		pre:   []fzOp{fzFloatB(e[1], 5)},
		cmds:  []fzCmdSpec{fzAccept(fzSetB(e[2], 22))},
		post:  []fzOp{fzFloatB(e[3], 14)},
		pre2:  []fzOp{fzSetB(e[5], 33)},
		cmds2: []fzCmdSpec{fzAccept(fzFloatB(e[6], 23))},
	}), true)
	require.NoError(t, err)

	differ(e[1], "Mut in the first system, before Each")
	differ(e[2], "Set in a command of the first system")
	differ(e[3], "Mut in the first system, after Each")
	differ(e[5], "Set in the second system, before Each")
	differ(e[6], "Mut in a command of the second system")

	// The same field again, with NaNs of other bits on each shard: nothing changed.
	before := [2]uint64{bitsOf(h.first, e[1]), bitsOf(h.second, e[1])}

	res, err := h.run(t, h.d.build(fzSpec{pre: []fzOp{fzFloatB(e[1], 13), fzFloatB(e[6], 31)}}), false)
	require.NoError(t, err)
	require.Empty(t, res.Changes.Tables, "a NaN written over a NaN is no change")

	assert.NotEqual(t, before[0], bitsOf(h.first, e[1]), "the bits in the row did change")
	assert.NotEqual(t, before[1], bitsOf(h.second, e[1]))

	h.finish(t)
}
