package world_test

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

// fakeSource is a hand-built state, as a snapshot decoder would produce.
type fakeSource struct {
	tick    world.TickNum
	pending bool
	seq     uint64
	slots   []world.EntitySlot
	free    []uint32
	rows    map[string][]fakeRow
	singles map[string]any
	queued  map[string][]any
	fail    error
}

type fakeRow struct {
	e world.Entity
	v any
}

func (f *fakeSource) Tick() world.TickNum               { return f.tick }
func (f *fakeSource) InitPending() bool                 { return f.pending }
func (f *fakeSource) SpawnSeq() uint64                  { return f.seq }
func (f *fakeSource) EntitySlots() int                  { return len(f.slots) }
func (f *fakeSource) EntitySlot(i int) world.EntitySlot { return f.slots[i] }
func (f *fakeSource) FreeList() []uint32                { return f.free }

func (f *fakeSource) LoadTable(entry *world.SchemaEntry, into *world.TableLoader) error {
	if into.Entry() != entry {
		return fmt.Errorf("loader is for %s, not %s", into.Entry().Name, entry.Name) //nolint:err113 // test.
	}

	for _, row := range f.rows[entry.Name] {
		reflect.NewAt(entry.Type, into.Append(row.e)).Elem().Set(reflect.ValueOf(row.v))
	}

	return f.fail
}

func (f *fakeSource) LoadSingleton(entry *world.SchemaEntry, into *world.SingletonLoader) error {
	if v, ok := f.singles[entry.Name]; ok {
		reflect.NewAt(into.Entry().Type, into.Ptr()).Elem().Set(reflect.ValueOf(v))
	}

	return nil
}

func (f *fakeSource) LoadQueue(entry *world.SchemaEntry, into *world.QueueLoader) error {
	for _, v := range f.queued[entry.Name] {
		reflect.NewAt(into.Entry().Type, into.Append()).Elem().Set(reflect.ValueOf(v))
	}

	return nil
}

func ent(index, gen uint32) world.Entity {
	return world.Entity(uint64(index)<<32 | uint64(gen))
}

// validSource has two roots and two children of the first root. The children were spawned in the
// opposite order to their slots, so their slot order is not their spawn order.
func validSource() *fakeSource {
	return &fakeSource{
		tick: 41,
		seq:  12,
		slots: []world.EntitySlot{
			{Generation: 3, Alive: true, Owner: "p:a", Seq: 4},
			{Generation: 2},
			{Generation: 1, Alive: true, Owner: "p:b", Seq: 9},
			{Generation: 5},
			{Generation: 1, Alive: true, Owner: "p:a", Parent: ent(0, 3), Seq: 11},
			{Generation: 2, Alive: true, Owner: "p:a", Parent: ent(0, 3), Seq: 10},
		},
		free: []uint32{3, 1},
		rows: map[string][]fakeRow{
			"ld.hpComp":  {{ent(2, 1), hpComp{Current: 2, Max: 20}}, {ent(0, 3), hpComp{Current: 1, Max: 10}}},
			"ld.tagComp": {{ent(0, 3), tagComp{Label: "zero"}}, {ent(4, 1), tagComp{Label: "later"}}},
		},
		singles: map[string]any{"ld.counterSingleton": counterSingleton{Value: 12}},
		queued:  map[string][]any{"ld.loadJob": {loadJob{N: 7}, loadJob{N: 8}}},
	}
}

type loadJob struct{ N int }

type otherJob struct{ N int }

// loadIdler holds the Drain handles a queue must have and never drains, so a tick leaves the
// queues as they are.
type loadIdler struct {
	Jobs   world.Drain[loadJob]
	Others world.Drain[otherJob]
}

func (loadIdler) Run(world.Tick) {}

func loadModule() world.ModuleDef {
	return world.Module("ld",
		world.Component[hpComp](),
		world.Component[tagComp](),
		world.Component[listComp](), // the source has no rows for this one
		world.Singleton[counterSingleton](),
		world.Singleton[runLog](), // nor a value for this one
		world.Queue[loadJob](),
		world.Queue[otherJob](), // nor items for this one
		world.System(loadIdler{}),
	)
}

// TestLoad: Load replaces a shard's whole state with one read from a StateSource, in the source's
// own row order, and the shard then behaves as the shard the state came from.
func TestLoad(t *testing.T) {
	t.Parallel()

	shard, err := world.New(loadModule())
	require.NoError(t, err)

	// Something to be replaced.
	_, err = shard.Spawn("old", hpComp{Current: 99}, listComp{Items: world.ListOf(1)})
	require.NoError(t, err)
	require.NoError(t, world.SetSingleton(shard, runLog{Lines: world.ListOf("old")}))
	require.NoError(t, world.PushQueue(shard, otherJob{N: 1}))

	require.NoError(t, shard.Load(validSource()))

	assert.Equal(t, world.TickNum(41), shard.TickNum())
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())

	view := shard.View()
	assert.Equal(t, world.TickNum(41), view.Tick())
	assert.Equal(t, 3, view.Tables())
	assert.Equal(t, 2, view.Singletons())
	assert.Equal(t, 2, view.Queues())
	assert.Equal(t, []uint32{3, 1}, view.FreeList())
	assert.Equal(t, uint64(12), view.SpawnSeq())
	assert.False(t, view.InitPending())
	assert.Equal(t, world.EntitySlot{Generation: 3, Alive: true, Owner: "p:a", Seq: 4}, view.EntitySlot(0))
	assert.Equal(t, world.EntitySlot{Generation: 2}, view.EntitySlot(1))
	assert.Equal(t,
		world.EntitySlot{Generation: 1, Alive: true, Owner: "p:a", Parent: ent(0, 3), Seq: 11}, view.EntitySlot(4))

	// The parent links are back, in spawn order, which is not slot order here.
	assert.Equal(t, []world.Entity{ent(5, 2), ent(4, 1)}, slices.Collect(shard.Children(ent(0, 3))))
	assert.Equal(t, ent(0, 3), shard.Parent(ent(4, 1)))
	assert.Zero(t, shard.Parent(ent(2, 1)))
	assert.Equal(t, []world.Entity{ent(0, 3), ent(5, 2), ent(4, 1)}, slices.Collect(shard.OwnedBy("p:a")))
	assert.Equal(t, []world.Entity{ent(2, 1)}, slices.Collect(shard.OwnedBy("p:b")))
	assert.Empty(t, slices.Collect(shard.OwnedBy("old")), "what the shard held before is gone")

	// The queues are back, front first; a queue the source has no items for is empty.
	assert.Equal(t, []loadJob{{N: 7}, {N: 8}}, world.QueueItems[loadJob](shard))
	assert.Empty(t, world.QueueItems[otherJob](shard))

	jobs, ok := view.QueueByName("ld.loadJob")
	require.True(t, ok)
	require.Equal(t, 2, jobs.Len())
	assert.Equal(t, loadJob{N: 8}, *(*loadJob)(jobs.Item(1)))
	assert.Equal(t, "ld.loadJob", view.Queue(0).Entry().Name)

	hp, ok := view.TableByName("ld.hpComp")
	require.True(t, ok)
	assert.Equal(t, []world.Entity{ent(2, 1), ent(0, 3)}, hp.Entities(), "the source's row order is kept")
	assert.Equal(t, "ld.hpComp", view.Table(0).Entry().Name)

	got, ok := world.Get[hpComp](shard, ent(0, 3))
	require.True(t, ok)
	assert.Equal(t, hpComp{Current: 1, Max: 10}, got)
	assert.True(t, world.Has[tagComp](shard, ent(0, 3)))
	assert.False(t, world.Has[tagComp](shard, ent(2, 1)))
	assert.False(t, world.Has[hpComp](shard, ent(0, 2)), "an older generation of a live slot")
	assert.Equal(t, world.Identity("p:b"), shard.Owner(ent(2, 1)))

	lists, _ := view.TableByName("ld.listComp")
	assert.Zero(t, lists.Len(), "a table the source has no rows for is empty")

	counter, _ := world.GetSingleton[counterSingleton](shard)
	assert.Equal(t, 12, counter.Value)

	log, _ := world.GetSingleton[runLog](shard)
	assert.Zero(t, log.Lines.Len(), "a singleton the source has no value for is zero")

	// The next spawn takes the slot on top of the loaded free list, at its stored generation, and
	// the next spawn number.
	next, err := shard.SpawnChild(ent(0, 3))
	require.NoError(t, err)
	assert.Equal(t, ent(1, 2), next)
	assert.Equal(t, uint64(13), shard.View().EntitySlot(1).Seq)
	assert.Equal(t, []world.Entity{ent(5, 2), ent(4, 1), ent(1, 2)}, slices.Collect(shard.Children(ent(0, 3))))

	// A second shard loaded from the first one's view is the same shard, and stays the same.
	twin, err := world.New(loadModule())
	require.NoError(t, err)
	require.NoError(t, twin.Load(shard.View()))
	assert.Equal(t, shard.Digest(), twin.Digest())

	for _, s := range []*world.World{shard, twin} {
		spawned, spawnErr := s.Spawn("later", tagComp{Label: "x"})
		require.NoError(t, spawnErr)
		assert.Equal(t, ent(3, 5), spawned)

		_, tickErr := s.Tick()
		require.NoError(t, tickErr)

		// The loaded links work as built ones do: destroying the parent takes its three children.
		s.Destroy(ent(0, 3))
		assert.False(t, s.Alive(ent(4, 1)))
		assert.False(t, s.Alive(ent(5, 2)))
		assert.False(t, s.Alive(ent(1, 2)))
		assert.Empty(t, slices.Collect(s.OwnedBy("p:a")))
	}

	assert.Equal(t, shard.Digest(), twin.Digest())
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())
	assert.Equal(t, world.TickNum(42), twin.TickNum())

	// A state left by a reset tick says so, and the loaded shard runs its Init systems next.
	pending := validSource()
	pending.pending = true

	require.NoError(t, twin.Load(pending))
	assert.True(t, twin.View().InitPending())
	assert.NotEqual(t, shard.Digest(), twin.Digest())
}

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
	other, err := world.New(fuzzModule())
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
	fresh, err := world.New(fuzzModule())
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

type viewProbeSource struct {
	world.StateView

	self  world.StateView
	probe func(world.StateView)
}

func (s viewProbeSource) LoadTable(entry *world.SchemaEntry, into *world.TableLoader) error {
	s.probe(s.self)
	return s.StateView.LoadTable(entry, into)
}

// TestLoadRejectsWrappedSelfViewAccessors checks that every StateView table, singleton, queue and
// outbox accessor rejects reads while the world it views is being loaded.
func TestLoadRejectsWrappedSelfViewAccessors(t *testing.T) {
	t.Parallel()

	target, err := world.New(fuzzModule())
	require.NoError(t, err)

	other, err := world.New(fuzzModule())
	require.NoError(t, err)

	_, err = target.Spawn(fzOwner2, fzA{V: 7})
	require.NoError(t, err)

	before := target.Digest()
	probes := []struct {
		name string
		fn   func(world.StateView)
	}{
		{"Tables", func(v world.StateView) { _ = v.Tables() }},
		{"Table", func(v world.StateView) { _ = v.Table(0) }},
		{"TableByName", func(v world.StateView) { _, _ = v.TableByName("fz.fzA") }},
		{"Singletons", func(v world.StateView) { _ = v.Singletons() }},
		{"Singleton", func(v world.StateView) { _, _ = v.Singleton(0) }},
		{"Queues", func(v world.StateView) { _ = v.Queues() }},
		{"Queue", func(v world.StateView) { _ = v.Queue(0) }},
		{"QueueByName", func(v world.StateView) { _, _ = v.QueueByName("fz.fzShardJob") }},
		{"Outboxes", func(v world.StateView) { _ = v.Outboxes() }},
		{"Outbox", func(v world.StateView) { _ = v.Outbox(0) }},
		{"OutboxByName", func(v world.StateView) { _, _ = v.OutboxByName("fz.fzNote") }},
	}

	for _, tc := range probes {
		loadErr := target.Load(viewProbeSource{StateView: other.View(), self: target.View(), probe: tc.fn})
		require.ErrorIs(t, loadErr, world.ErrInvalidState, tc.name)
		assert.Equal(t, before, target.Digest(), tc.name)
	}
}
