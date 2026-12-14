package replica_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/replica"
	"github.com/argus-labs/world-engine/world/replica/replicatest"
)

// Slow is declared SyncEvery(4): it flushes on ticks 4, 8, 12 and so on. OwnSlow is SyncEvery(3).

func slow(n int64) Slow { return Slow{X: float64(n), Y: float64(n) / 2} }

// syncRun steps a world with one client and records, per tick, the Slow rows its frame carried.
type syncRun struct {
	*testWorld

	a *client
}

func newSyncRun(t *testing.T) *syncRun {
	t.Helper()

	w := newWorld(t)

	return &syncRun{testWorld: w, a: w.connect(alice, nil)}
}

// run runs one tick with the ops as a command and returns the Slow rows the frame upserts and
// the entities whose Slow row it deletes.
func (r *syncRun) run(ops ...Op) (map[world.Entity]Slow, []world.Entity) {
	r.t.Helper()

	var inputs []world.Input
	if len(ops) > 0 {
		inputs = append(inputs, r.do(alice, ops...))
	}

	frames := r.step(inputs...)
	frame := r.tickFrame(frames, r.a)
	r.deliver(frames, r.a)

	return upserted[Slow](r.testWorld, frame), deleted[Slow](r.testWorld, frame)
}

func (r *syncRun) held(e world.Entity) Slow {
	r.t.Helper()

	row, ok := replica.Get[Slow](r.a.mirror, e)
	require.True(r.t, ok)

	return row
}

func TestSyncEveryFlushesOnItsTicks(t *testing.T) {
	t.Parallel()

	r := newSyncRun(t)

	// Ticks 1 to 3: the row changes every tick and nothing of it travels.
	for n := int64(2); n <= 4; n++ {
		ups, dels := r.run(Op{Kind: opSetSlow, Entity: freeRoot, N: n})
		assert.Empty(t, ups, "tick %d is not a flush tick", r.shard.TickNum())
		assert.Empty(t, dels)
		assert.Equal(t, Slow{X: 1}, r.held(freeRoot), "the client holds the value last sent")
	}

	// Tick 4: one upsert with the latest value, and only for the row that changed.
	ups, _ := r.run(Op{Kind: opSetSlow, Entity: freeRoot, N: 5})
	assert.Equal(t, map[world.Entity]Slow{freeRoot: slow(5)}, ups)
	r.requireExact(r.a)

	// Ticks 5 to 7 are quiet again; a row changed on tick 5 waits for tick 8, also when nothing
	// touches the table on tick 8 itself.
	ups, _ = r.run(Op{Kind: opSetSlow, Entity: aliceRoot, N: 6})
	assert.Empty(t, ups)

	for range 2 {
		ups, _ = r.run()
		assert.Empty(t, ups)
	}

	ups, _ = r.run()
	assert.Equal(t, world.TickNum(8), r.shard.TickNum())
	assert.Equal(t, map[world.Entity]Slow{aliceRoot: slow(6)}, ups)
	r.requireExact(r.a)

	// Nothing changed since: the next flush is empty.
	for range 4 {
		ups, _ = r.run()
		assert.Empty(t, ups)
	}
}

func TestSyncEveryInsertsAndDeletesTravelAtOnce(t *testing.T) {
	t.Parallel()

	r := newSyncRun(t)

	// Tick 1: an insert goes out on its own tick.
	ups, _ := r.run(Op{Kind: opSetSlow, Entity: freeChild, N: 3})
	assert.Equal(t, map[world.Entity]Slow{freeChild: slow(3)}, ups)
	r.requireExact(r.a)

	// Tick 2: so does a delete, of a row and of a destroyed entity's row alike.
	_, dels := r.run(Op{Kind: opDelSlow, Entity: freeChild}, Op{Kind: opDestroy, Entity: aliceRoot})
	assert.ElementsMatch(t, []world.Entity{freeChild, aliceRoot}, dels)
	r.requireExact(r.a)
}

func TestSyncEveryInsertDeleteReinsertBetweenFlushes(t *testing.T) {
	t.Parallel()

	r := newSyncRun(t)

	for range 4 {
		r.run()
	}

	// Ticks 5, 6 and 7 lie between the flushes of 4 and 8.
	ups, dels := r.run(Op{Kind: opSetSlow, Entity: freeChild, N: 1})
	assert.Equal(t, map[world.Entity]Slow{freeChild: slow(1)}, ups, "tick 5: insert")
	assert.Empty(t, dels)

	ups, dels = r.run(Op{Kind: opDelSlow, Entity: freeChild})
	assert.Empty(t, ups)
	assert.Equal(t, []world.Entity{freeChild}, dels, "tick 6: delete")
	assert.False(t, replica.Has[Slow](r.a.mirror, freeChild))

	ups, dels = r.run(Op{Kind: opSetSlow, Entity: freeChild, N: 2})
	assert.Equal(t, map[world.Entity]Slow{freeChild: slow(2)}, ups, "tick 7: insert again")
	assert.Empty(t, dels)
	r.requireExact(r.a)

	// Tick 8, the flush: the row is as it was sent, so it is not sent again.
	ups, dels = r.run()
	assert.Empty(t, ups)
	assert.Empty(t, dels)
	r.requireExact(r.a)
}

func TestSyncEveryInsertThenChangeBeforeTheFlush(t *testing.T) {
	t.Parallel()

	r := newSyncRun(t)

	// Tick 1 inserts, tick 2 changes: the client holds the inserted value until the flush.
	r.run(Op{Kind: opSetSlow, Entity: freeChild, N: 1})

	ups, _ := r.run(Op{Kind: opSetSlow, Entity: freeChild, N: 2})
	assert.Empty(t, ups)
	assert.Equal(t, slow(1), r.held(freeChild))

	r.run()

	ups, _ = r.run()
	assert.Equal(t, map[world.Entity]Slow{freeChild: slow(2)}, ups)
}

func TestSyncEveryDeleteAndInsertInOneTickIsAChange(t *testing.T) {
	t.Parallel()

	r := newSyncRun(t)

	// The row is deleted and set again inside one tick. It existed before the tick and exists
	// after it, so to a client it changed, and a change waits for the flush.
	ups, dels := r.run(Op{Kind: opDelSlow, Entity: freeRoot}, Op{Kind: opSetSlow, Entity: freeRoot, N: 7})
	assert.Empty(t, ups)
	assert.Empty(t, dels)
	assert.Equal(t, Slow{X: 1}, r.held(freeRoot))

	r.run()
	r.run()

	ups, _ = r.run()
	assert.Equal(t, map[world.Entity]Slow{freeRoot: slow(7)}, ups)
}

func TestSyncEveryARowThatChangesBackIsNotSent(t *testing.T) {
	t.Parallel()

	r := newSyncRun(t)

	r.run(Op{Kind: opSetSlow, Entity: freeRoot, N: 4})
	r.run()
	r.run()

	ups, _ := r.run()
	assert.Equal(t, map[world.Entity]Slow{freeRoot: slow(4)}, ups, "tick 4 sends the new value")

	// Between the flushes of ticks 4 and 8 the row goes to another value and comes back.
	r.run(Op{Kind: opSetSlow, Entity: freeRoot, N: 6})
	r.run(Op{Kind: opSetSlow, Entity: freeRoot, N: 4})
	r.run()

	ups, _ = r.run()
	assert.Equal(t, world.TickNum(8), r.shard.TickNum())
	assert.Empty(t, ups, "the row holds the value last sent: the flush skips it")
	r.requireExact(r.a)

	// The skip left nothing behind: the next real change is flushed as usual.
	r.run(Op{Kind: opSetSlow, Entity: freeRoot, N: 5})
	r.run()
	r.run()

	ups, _ = r.run()
	assert.Equal(t, map[world.Entity]Slow{freeRoot: slow(5)}, ups)
}

func TestUrgentSendsTheRowThisTick(t *testing.T) {
	t.Parallel()

	r := newSyncRun(t)

	// Tick 1: two rows change, one is marked urgent. Only that one travels.
	ups, _ := r.run(
		Op{Kind: opSetSlow, Entity: freeRoot, N: 3},
		Op{Kind: opSetSlow, Entity: aliceRoot, N: 3},
		Op{Kind: opUrgentSlow, Entity: freeRoot},
	)
	assert.Equal(t, map[world.Entity]Slow{freeRoot: slow(3)}, ups)
	assert.Equal(t, Slow{X: 1}, r.held(aliceRoot))

	// Tick 2: urgent on a row whose value clients already hold sends nothing.
	ups, _ = r.run(Op{Kind: opUrgentSlow, Entity: freeRoot})
	assert.Empty(t, ups)

	// Tick 3: a row that changed on an earlier tick and is marked urgent now goes out now, with
	// its latest value, although this tick did not change it.
	ups, _ = r.run(Op{Kind: opUrgentSlow, Entity: aliceRoot})
	assert.Equal(t, map[world.Entity]Slow{aliceRoot: slow(3)}, ups)

	// Tick 4: both rows were sent since they last changed, so the flush has nothing left.
	ups, _ = r.run()
	assert.Empty(t, ups)
	r.requireExact(r.a)

	// On a flush tick urgent adds nothing: the row is sent once.
	r.run()
	r.run()
	r.run()

	ups, _ = r.run(Op{Kind: opSetSlow, Entity: freeRoot, N: 8}, Op{Kind: opUrgentSlow, Entity: freeRoot})
	assert.Equal(t, world.TickNum(8), r.shard.TickNum())
	assert.Equal(t, map[world.Entity]Slow{freeRoot: slow(8)}, ups)
}

func TestUrgentOnAnEveryTickTableChangesNothing(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	// Pub has no SyncEvery; its rows travel every tick whether or not anything is marked.
	frames := w.step(w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 2}))
	assert.Len(t, upserted[Pub](w, w.tickFrame(frames, a)), 1)
}

func TestSyncEveryLateJoinerHoldsWhatTheOthersHold(t *testing.T) {
	t.Parallel()

	for _, back := range []bool{true, false} {
		r := newSyncRun(t)

		r.run(Op{Kind: opSetSlow, Entity: freeRoot, N: 4})

		for range 3 {
			r.run()
		}

		// Tick 5: the row moves away from the value tick 4 sent.
		r.run(Op{Kind: opSetSlow, Entity: freeRoot, N: 6})

		// A session that joins now is given the value the others hold, not the newer committed one.
		late := r.connect(bob, nil)
		row, ok := replica.Get[Slow](late.mirror, freeRoot)
		require.True(t, ok)
		assert.Equal(t, slow(4), row)
		assert.Equal(t, r.held(freeRoot), row)

		// Tick 6: the row goes back, or does not. Had the late joiner been given the value of
		// tick 5, a row that went back would be skipped by the flush of tick 8 and leave that
		// session holding a value the shard no longer has, for good.
		var inputs []world.Input
		if back {
			inputs = append(inputs, r.do(alice, Op{Kind: opSetSlow, Entity: freeRoot, N: 4}))
		}

		r.deliver(r.step(inputs...), r.a, late)
		r.deliver(r.step(), r.a, late)

		frames := r.step()
		assert.Equal(t, world.TickNum(8), r.shard.TickNum())

		// One encoding of the flush serves both sessions.
		for _, c := range []*client{r.a, late} {
			ups := upserted[Slow](r.testWorld, r.tickFrame(frames, c))
			if back {
				assert.Empty(t, ups)
			} else {
				assert.Equal(t, map[world.Entity]Slow{freeRoot: slow(6)}, ups)
			}
		}

		r.deliver(frames, r.a, late)
		r.requireExact(r.a)
		r.requireExact(late)
	}
}

func TestSyncEveryOnAnOwnerTable(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a, b := w.connect(alice, nil), w.connect(bob, nil)

	// OwnSlow flushes on ticks 3, 6, 9: to the owner, and to nobody else.
	for tick := 1; tick <= 6; tick++ {
		frames := w.step(w.do(bob, Op{Kind: opSetOwnSlow, Entity: aliceRoot, N: int64(10 + tick)}))
		fa, fb := w.tickFrame(frames, a), w.tickFrame(frames, b)

		assert.Empty(t, upserted[OwnSlow](w, fb))

		if tick%ownSlowEvery == 0 {
			want := OwnSlow{Mark: ownMark(alice), N: int64(10 + tick)}
			assert.Equal(t, map[world.Entity]OwnSlow{aliceRoot: want}, upserted[OwnSlow](w, fa))
		} else {
			assert.Empty(t, upserted[OwnSlow](w, fa))
		}

		w.deliver(frames, a, b)
	}

	w.requireExact(a)
	w.requireExact(b)
}

// TestSyncEveryKeepsRowsOfAnyLength: the value last sent is kept, and a flush is compared with
// it, whether the row's encoding is empty, short or long, and when a table holds all three.
func TestSyncEveryKeepsRowsOfAnyLength(t *testing.T) {
	t.Parallel()

	// An Owner row carries its owner's mark: this owner's rows are longer than any other row here.
	long := world.Identity("p:" + strings.Repeat("x", 90))

	w := newWorld(t)
	c := w.connect(long, nil)

	// Tick 1: the long row is inserted, and a Slow row that encodes to no bytes at all.
	w.deliver(w.step(w.do(alice,
		Op{Kind: opSpawn, Who: string(long), Out: 1},
		Op{Kind: opSetOwnSlow, Reg: 1, N: 1},
		Op{Kind: opSetSlow, Reg: 1, N: 0},
	)), c)
	w.requireExact(c)

	var e world.Entity
	for held := range replica.All[OwnSlow](c.mirror) {
		e = held
	}

	require.NotZero(t, e)

	// Tick 2: both rows change. Tick 3, a flush tick of OwnSlow: the long row changes back, and
	// is not sent.
	w.deliver(w.step(w.do(alice,
		Op{Kind: opSetOwnSlow, Entity: e, N: 2}, Op{Kind: opSetSlow, Entity: e, N: 7},
	)), c)

	frames := w.step(w.do(alice, Op{Kind: opSetOwnSlow, Entity: e, N: 1}))
	assert.Empty(t, upserted[OwnSlow](w, w.tickFrame(frames, c)))
	w.deliver(frames, c)

	// Tick 4, a flush tick of Slow: the row that was empty is sent, longer than any Slow row
	// before it, and the rows around it keep their values.
	frames = w.step(w.do(alice, Op{Kind: opSetOwnSlow, Entity: e, N: 5}))
	assert.Equal(t, map[world.Entity]Slow{e: slow(7)}, upserted[Slow](w, w.tickFrame(frames, c)))
	w.deliver(frames, c)

	// A second session of the long identity joins before the long row's next flush: its baseline
	// carries what the first one holds, rows of every length among them.
	late := w.connect(long, nil)
	assert.Equal(t, replicatest.Held(c.mirror, w.catalog), replicatest.Held(late.mirror, w.catalog))

	row, ok := replica.Get[OwnSlow](late.mirror, e)
	require.True(t, ok)
	assert.Equal(t, int64(1), row.N)

	// Ticks 5 and 6: the flush of tick 6 sends the long row to both.
	w.deliver(w.step(), c, late)

	frames = w.step()

	for _, s := range []*client{c, late} {
		want := map[world.Entity]OwnSlow{e: {Mark: ownMark(long), N: 5}}
		assert.Equal(t, want, upserted[OwnSlow](w, w.tickFrame(frames, s)))
	}

	w.deliver(frames, c, late)
	assert.Equal(t, world.TickNum(6), w.shard.TickNum())

	// Ticks 7 and 8: after tick 8, when Slow has flushed too, both hold all there is to see.
	w.deliver(w.step(), c, late)
	w.deliver(w.step(), c, late)
	w.requireExact(c)
	w.requireExact(late)

	// Tick 9, a flush tick of OwnSlow: the long row returns to its first value, which is no longer
	// the value last sent, so it travels.
	frames = w.step(w.do(alice, Op{Kind: opSetOwnSlow, Entity: e, N: 1}))
	want := map[world.Entity]OwnSlow{e: {Mark: ownMark(long), N: 1}}
	assert.Equal(t, want, upserted[OwnSlow](w, w.tickFrame(frames, c)))
}

func TestOwnerUpdatesAcrossReconnects(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	first, other, second := w.connect(alice, nil), w.connect(bob, nil), w.connect(alice, nil)

	update := func(n int64) []replica.Frame {
		return w.step(w.do(alice,
			Op{Kind: opSetOwn, Entity: aliceRoot, N: n},
			Op{Kind: opSetOwnSlow, Entity: aliceRoot, N: n},
		))
	}

	w.deliver(update(10), first, other, second)
	require.NoError(t, w.builder.Disconnect(first.id))
	w.deliver(update(20), other, second)
	row, ok := replica.Get[Own](second.mirror, aliceRoot)
	require.True(t, ok)
	assert.Equal(t, int64(20), row.N)
	require.NoError(t, w.builder.Disconnect(second.id))

	// Alice is offline at the tick 3 flush. Her tick 4 baseline must
	// include the current ordinary row and the earlier flushed slow row.
	w.deliver(update(30), other)
	w.deliver(update(40), other)
	w.requireExact(other)

	back := w.connect(alice, nil)
	row, ok = replica.Get[Own](back.mirror, aliceRoot)
	require.True(t, ok)
	assert.Equal(t, int64(40), row.N)

	slowRow, ok := replica.Get[OwnSlow](back.mirror, aliceRoot)
	require.True(t, ok)
	assert.Equal(t, int64(30), slowRow.N)

	w.deliver(update(50), other, back)
	w.deliver(w.step(), other, back)
	w.requireExact(other)
	w.requireExact(back)
}
