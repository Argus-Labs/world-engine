package sync_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
)

func limitedClient(w *testWorld, viewer world.Identity, interest sync.Interest) *client {
	w.t.Helper()
	id, err := w.builder.Connect(viewer, interest)
	require.NoError(w.t, err)
	c := &client{id: id, identity: viewer, mirror: sync.NewMirror(w.catalog)}
	w.baseline(c)

	return c
}

func preferAlice(_ world.Identity, root world.Entity) uint8 {
	if root == aliceRoot {
		return 2
	}

	return 0
}

func TestBudgetKeepsLatestAndIndependentViewsUntilASilentTick(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	// A byte fits no row. The guarantee of one update still makes progress.
	first := limitedClient(w, bob, sync.LimitUpdates[Pub](nil, 1, preferAlice))
	second := limitedClient(w, bob, sync.LimitUpdates[Pub](nil, 1, nil))
	unlimited := w.connect(bob, nil)
	frames := w.step(
		w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 7}, Op{Kind: opSetPub, Entity: aliceRoot, N: 5}),
	)
	assert.Equal(t, map[world.Entity]Pub{aliceRoot: {N: 5, Tag: "pub"}}, upserted[Pub](w, w.tickFrame(frames, first)))
	assert.Equal(t, map[world.Entity]Pub{freeRoot: {N: 7, Tag: "pub"}}, upserted[Pub](w, w.tickFrame(frames, second)))
	assert.Len(t, upserted[Pub](w, w.tickFrame(frames, unlimited)), 2)
	w.deliver(frames, first, second, unlimited)
	frames = w.step(
		w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 8}, Op{Kind: opSetPub, Entity: aliceRoot, N: 6}),
	)
	w.deliver(frames, first, second, unlimited)
	frames = w.step()
	w.deliver(frames, first, second, unlimited)

	for _, c := range []*client{first, second, unlimited} {
		value, ok := sync.Get[Pub](c.mirror, freeRoot)
		require.True(t, ok)
		assert.Equal(t, int64(8), value.N)
		value, ok = sync.Get[Pub](c.mirror, aliceRoot)
		require.True(t, ok)
		assert.Equal(t, int64(6), value.N)
	}
}

func TestBudgetNeverDefersOwnershipEntryEventsDeletesOrReplies(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	visible := &listInterest{}
	visible.show(aliceRoot, freeRoot)
	c := limitedClient(w, alice, sync.LimitUpdates[Pub](visible, 1, nil))
	frames := w.step(w.do(
		alice,
		Op{Kind: opSetPub, Entity: freeRoot, N: 5},
		Op{Kind: opSetPub, Entity: freeChild, N: 6},
		Op{
			Kind:   opSetPub,
			Entity: aliceRoot,
			N:      7,
		},
		Op{Kind: opSetOwn, Entity: aliceKid, N: 8},
		Op{Kind: opShout, N: 9},
	))
	frame := w.tickFrame(frames, c)
	assert.Len(t, frame.GetReplies(), 1)
	assert.Len(t, frame.GetEvents(), 1)
	assert.Contains(t, upserted[Pub](w, frame), aliceRoot)
	assert.Contains(t, upserted[Own](w, frame), aliceKid)
	assert.NotContains(t, upserted[Pub](w, frame), freeChild)
	w.deliver(frames, c)
	visible.show(aliceRoot)

	frames = w.step()
	frame = w.tickFrame(frames, c)
	assert.Empty(t, upserted[Pub](w, frame))
	assert.ElementsMatch(t, []world.Entity{freeRoot, freeChild}, deleted[Pub](w, frame))
	w.deliver(frames, c)
	visible.show(aliceRoot, freeRoot)

	frames = w.step()
	assert.Len(t, upserted[Pub](w, w.tickFrame(frames, c)), 2)
	w.deliver(frames, c)
	_, ok := sync.Get[Own](c.mirror, freeChild)
	assert.False(t, ok)
}

func TestBudgetAgeWinsAgainstContinuousHigherPriorityChanges(t *testing.T) {
	t.Parallel()
	w := newWorld(t)

	c := limitedClient(w, bob, sync.LimitUpdates[Pub](nil, 1, preferAlice))
	for i := int64(2); i < 8; i++ {
		frames := w.step(
			w.do(alice, Op{Kind: opSetPub, Entity: aliceRoot, N: i}, Op{Kind: opSetPub, Entity: freeRoot, N: i}),
		)
		w.deliver(frames, c)
		value, ok := sync.Get[Pub](c.mirror, freeRoot)
		require.True(t, ok)
		assert.GreaterOrEqual(t, value.N, i-2)
	}
}

func TestDeferredUpdatesCannotSurviveRemovalResetOrReplacementBaseline(t *testing.T) {
	t.Parallel()

	for _, action := range []string{"delete", "destroy", "reset", "baseline"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			c := limitedClient(w, bob, sync.LimitUpdates[Pub](nil, 1, preferAlice))
			frames := w.step(
				w.do(alice, Op{Kind: opSetPub, Entity: aliceRoot, N: 7}, Op{Kind: opSetPub, Entity: freeRoot, N: 42}),
			)
			w.deliver(frames, c)

			switch action {
			case "delete":
				frames = w.step(w.do(alice, Op{Kind: opDelPub, Entity: freeRoot}))
			case "destroy":
				frames = w.step(w.do(alice, Op{Kind: opDestroy, Entity: freeRoot}))
			case "reset":
				frames = w.step(w.do(alice, Op{Kind: opReset}))
			case "baseline":
				w.baseline(c)
				frames = w.step()
			}

			assert.Empty(t, upserted[Pub](w, w.tickFrame(frames, c)))
			w.deliver(frames, c)
			frames = w.step()
			assert.NotEqual(t, int64(42), upserted[Pub](w, w.tickFrame(frames, c))[freeRoot].N)
		})
	}
}

func TestBudgetFitsTheActualEncodedBatch(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	small := limitedClient(w, bob, sync.LimitUpdates[Pub](nil, 34, nil))
	large := limitedClient(w, bob, sync.LimitUpdates[Pub](nil, 128, nil))
	frames := w.step(w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 9},
		Op{Kind: opSetPub, Entity: freeChild, N: 8}, Op{Kind: opSetPub, Entity: aliceRoot, N: 7},
		Op{Kind: opSetPub, Entity: aliceKid, N: 6}))
	slowFrame := w.tickFrame(frames, small)
	allFrame := w.tickFrame(frames, large)
	assert.Len(t, upserted[Pub](w, allFrame), 4)
	assert.NotEmpty(t, upserted[Pub](w, slowFrame))
	assert.Less(t, len(upserted[Pub](w, slowFrame)), 4)
	// This frame has no replies, owner data, or other changes. The tick and
	// ServerMessage envelope account for four more bytes.
	assert.LessOrEqual(t, len(frameBytes(t, frames, small.id)), 38)
	w.deliver(frames, small, large)

	for range 3 {
		w.deliver(w.step(), small, large)
	}

	for _, e := range []world.Entity{freeRoot, freeChild, aliceRoot, aliceKid} {
		expected, ok := sync.Get[Pub](large.mirror, e)
		require.True(t, ok)
		got, ok := sync.Get[Pub](small.mirror, e)
		require.True(t, ok)
		assert.Equal(t, expected, got)
	}
}

func TestUpdateBudgetRequiresOneOrdinaryPublicTable(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	for _, interest := range []sync.Interest{
		sync.LimitUpdates[Slow](nil, 1, nil),
		sync.LimitUpdates[Own](nil, 1, nil),
		sync.LimitUpdates[Secret](nil, 1, nil),
	} {
		_, err := w.builder.Connect(alice, interest)
		require.Error(t, err)
	}

	assert.Zero(t, w.builder.Sessions())
	c := limitedClient(w, bob, sync.LimitUpdates[Pub](nil, 1, nil))
	frames := w.step(
		w.do(
			alice,
			Op{Kind: opSetSlow, Entity: aliceRoot, N: 8},
			Op{Kind: opUrgentSlow, Entity: aliceRoot},
			Op{Kind: opSetPub, Entity: aliceRoot, N: 7},
			Op{Kind: opSetPub, Entity: freeRoot, N: 8},
		),
	)
	assert.Contains(t, upserted[Slow](w, w.tickFrame(frames, c)), aliceRoot)
}
