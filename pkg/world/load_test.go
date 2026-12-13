package world_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
)

// panickySource is another shard's view that panics in one of the calls Load makes on it, after
// passing on everything before that call.
type panickySource struct {
	world.StateView

	at string
}

func (s panickySource) trip(at string) {
	if s.at == at {
		panic("boom at " + at)
	}
}

func (s panickySource) EntitySlots() int {
	s.trip("slots")
	return s.StateView.EntitySlots()
}

func (s panickySource) EntitySlot(i int) world.EntitySlot {
	// Not at the first slot: by then Load has overwritten some of the shard's own.
	if i == s.StateView.EntitySlots()-1 {
		s.trip("last slot")
	}

	return s.StateView.EntitySlot(i)
}

func (s panickySource) FreeList() []uint32 {
	s.trip("free list")
	return s.StateView.FreeList()
}

func (s panickySource) LoadTable(entry *world.SchemaEntry, into *world.TableLoader) error {
	err := s.StateView.LoadTable(entry, into)

	s.trip("table " + entry.Name)

	return err
}

func (s panickySource) LoadSingleton(entry *world.SchemaEntry, into *world.SingletonLoader) error {
	err := s.StateView.LoadSingleton(entry, into)

	s.trip("singleton " + entry.Name)

	return err
}

func (s panickySource) LoadQueue(entry *world.SchemaEntry, into *world.QueueLoader) error {
	err := s.StateView.LoadQueue(entry, into)

	s.trip("queue " + entry.Name)

	return err
}

func (s panickySource) LoadOutbox(entry *world.SchemaEntry, into *world.OutboxLoader) error {
	err := s.StateView.LoadOutbox(entry, into)

	s.trip("outbox " + entry.Name)

	return err
}

// TestLoadLeavesTheShardUnchangedWhenItFails: a Load that does not succeed returns an error and
// changes nothing, whatever the source did: it was nil, it panicked at any point, or it was a view
// of the shard itself, bare or wrapped. The shard goes on working afterwards.
func TestLoadLeavesTheShardUnchangedWhenItFails(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	h.prefill(t, 5)
	tree := h.tree(t)

	// The shard holds a message in each outbox, which a failed load must leave there.
	_, err := h.run(t, h.d.build(fzSpec{
		pre: []fzOp{fzPush(0, 3), fzPush(1, 4), fzStateSet(8), fzMailTo(0, 3), fzParcelTo(1, 4)},
	}), false)
	require.NoError(t, err)
	require.Len(t, world.OutboxOf[fzMail](h.first), 1)
	require.Len(t, world.OutboxOf[fzParcel](h.first), 1)

	// The state the failing loads would have brought in: other entities, rows and queue items.
	other, err := world.NewWithOptions(world.Options{}, fuzzModule())
	require.NoError(t, err)

	for i := range 9 {
		e, spawnErr := other.Spawn(fzOwner2, fzA{V: int64(100 + i)}, fzB{F: float64(i)})
		require.NoError(t, spawnErr)

		if i%2 == 0 {
			_, spawnErr = other.SpawnChild(e, fzA{V: int64(200 + i)})
			require.NoError(t, spawnErr)
		}

		if i == 4 {
			other.Destroy(e)
		}
	}

	require.NoError(t, world.PushQueue(other, fzShardJob{V: 9}))
	require.NoError(t, world.SetSingleton(other, fzState{N: 4242}))

	before := snapshotOf(t, h.first)
	digest := h.first.Digest()

	unchanged := func(t *testing.T, loadErr error) {
		t.Helper()

		require.ErrorIs(t, loadErr, world.ErrInvalidState)
		require.Equal(t, before, snapshotOf(t, h.first))
		require.Equal(t, digest, h.first.Digest())
		require.Equal(t, digest, h.first.RecomputeDigest())

		// What is derived from the state was put back with it.
		assert.Equal(t, []world.Entity{tree.a, tree.b}, slices.Collect(h.first.Children(tree.root)))
		assert.Equal(t, []world.Entity{tree.a1, tree.a2}, slices.Collect(h.first.Children(tree.a)))
	}

	points := []string{"slots", "last slot", "free list"}

	for _, entry := range other.Schema() {
		switch entry.Kind {
		case world.KindComponent:
			points = append(points, "table "+entry.Name)
		case world.KindSingleton:
			points = append(points, "singleton "+entry.Name)
		case world.KindQueue:
			points = append(points, "queue "+entry.Name)
		case world.KindOutbox:
			points = append(points, "outbox "+entry.Name)
		case world.KindCommand, world.KindEvent, world.KindSignal:
		}
	}

	require.Len(t, points, 3+2+3+2+2, "every table, singleton, queue and outbox of the module has a point")

	for _, at := range points {
		loadErr := h.first.Load(panickySource{StateView: other.View(), at: at})
		unchanged(t, loadErr)
		require.ErrorContains(t, loadErr, "boom at "+at, "the panic is in the error")
	}

	unchanged(t, h.first.Load(nil))

	// A view of the shard itself: bare, and wrapped in a source that passes the calls on.
	unchanged(t, h.first.Load(h.first.View()))
	unchanged(t, h.first.Load(tweakedSource{StateView: h.first.View()}))
	unchanged(t, h.first.Load(panickySource{StateView: h.first.View()}))

	// The view reads again once the Load is over, and the same source loads when it does not panic.
	fresh, err := world.NewWithOptions(world.Options{}, fuzzModule())
	require.NoError(t, err)
	require.NoError(t, fresh.Load(h.first.View()))
	require.Equal(t, digest, fresh.Digest())

	require.NoError(t, fresh.Load(panickySource{StateView: other.View()}))
	require.Equal(t, other.Digest(), fresh.Digest())

	// The shard is as usable as its twin, which was never loaded into.
	_, err = h.run(t, h.d.build(fzSpec{pre: []fzOp{fzSetA(tree.a, 77), fzPush(0, 5), fzDestroy(tree.b)}}), true)
	require.NoError(t, err)

	h.finish(t)
}
