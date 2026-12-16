package world_test

import (
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

// TestLoadRejectsInvalidState: a state that could not have come from a shard is refused, and the
// shard keeps the state it had.
func TestLoadRejectsInvalidState(t *testing.T) {
	t.Parallel()

	cases := map[string]func(src *fakeSource){
		"a row for an entity that is not alive": func(src *fakeSource) {
			src.rows["ld.hpComp"] = append(src.rows["ld.hpComp"], fakeRow{ent(1, 2), hpComp{}})
		},
		"a row for an older generation": func(src *fakeSource) {
			src.rows["ld.tagComp"] = []fakeRow{{ent(0, 2), tagComp{}}}
		},
		"a row for a slot that does not exist": func(src *fakeSource) {
			src.rows["ld.hpComp"] = []fakeRow{{ent(9, 1), hpComp{}}}
		},
		"two rows for one entity": func(src *fakeSource) {
			src.rows["ld.hpComp"] = append(src.rows["ld.hpComp"], fakeRow{ent(2, 1), hpComp{}})
		},
		"a free slot missing from the free list": func(src *fakeSource) { src.free = []uint32{3} },
		"a live slot on the free list":           func(src *fakeSource) { src.free = []uint32{3, 0} },
		"a free-list entry twice":                func(src *fakeSource) { src.free = []uint32{3, 3} },
		"a free-list entry out of range":         func(src *fakeSource) { src.free = []uint32{3, 7} },
		"generation zero":                        func(src *fakeSource) { src.slots[1].Generation = 0 },
		"alive and retired":                      func(src *fakeSource) { src.slots[0].Retired = true },
		"a retired slot on the free list":        func(src *fakeSource) { src.slots[1].Retired = true },
		"the source's own error":                 func(src *fakeSource) { src.fail = world.ErrInvalidState },

		"a free slot with an owner":            func(src *fakeSource) { src.slots[1].Owner = "p:a" },
		"a free slot with a parent":            func(src *fakeSource) { src.slots[1].Parent = ent(0, 3) },
		"a free slot with a spawn number":      func(src *fakeSource) { src.slots[1].Seq = 2 },
		"a live slot with no spawn number":     func(src *fakeSource) { src.slots[2].Seq = 0 },
		"two live slots with one spawn number": func(src *fakeSource) { src.slots[2].Seq = 4 },
		"a spawn number not yet issued":        func(src *fakeSource) { src.seq = 10 },
		"a parent that is not alive":           func(src *fakeSource) { src.slots[4].Parent = ent(1, 2) },
		"a parent of an older generation":      func(src *fakeSource) { src.slots[4].Parent = ent(0, 2) },
		"a parent whose slot does not exist":   func(src *fakeSource) { src.slots[4].Parent = ent(9, 1) },
		"a parent spawned after its child":     func(src *fakeSource) { src.slots[0].Seq, src.seq = 13, 13 },
		"an entity that is its own parent":     func(src *fakeSource) { src.slots[2].Parent = ent(2, 1) },
		"a child with another owner":           func(src *fakeSource) { src.slots[4].Owner = "p:b" },
		"two entities that are each other's parent": func(src *fakeSource) {
			src.slots[0].Parent, src.slots[4].Parent, src.slots[5].Parent = ent(4, 1), ent(0, 3), 0
		},
	}

	for name, corrupt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			shard, err := world.New(loadModule())
			require.NoError(t, err)

			kept, err := shard.Spawn("keep", hpComp{Current: 7}, listComp{Items: world.ListOf(1, 2)})
			require.NoError(t, err)
			require.NoError(t, world.SetSingleton(shard, counterSingleton{Value: 5}))

			// Children, a second owner and queued items: none of it is in a row, and all of it has
			// to come back when the load is refused.
			first, err := shard.SpawnChild(kept, tagComp{Label: "first"})
			require.NoError(t, err)
			second, err := shard.SpawnChild(kept)
			require.NoError(t, err)
			other, err := shard.Spawn("other")
			require.NoError(t, err)
			require.NoError(t, world.PushQueue(shard, loadJob{N: 1}))
			require.NoError(t, world.PushQueue(shard, otherJob{N: 2}))

			_, err = shard.Tick()
			require.NoError(t, err)

			digest := shard.Digest()
			src := validSource()
			corrupt(src)

			require.ErrorIs(t, shard.Load(src), world.ErrInvalidState)

			assert.Equal(t, digest, shard.Digest())
			assert.Equal(t, digest, shard.RecomputeDigest())
			assert.Equal(t, world.TickNum(1), shard.TickNum())
			assert.True(t, shard.Alive(kept))
			assert.Equal(t, []world.Entity{first, second}, slices.Collect(shard.Children(kept)))
			assert.Equal(t, kept, shard.Parent(second))
			assert.Equal(t, []world.Entity{kept, first, second}, slices.Collect(shard.OwnedBy("keep")))
			assert.Equal(t, []world.Entity{other}, slices.Collect(shard.OwnedBy("other")))
			assert.Empty(t, slices.Collect(shard.OwnedBy("p:a")), "nothing of the refused state is left")
			assert.Equal(t, []loadJob{{N: 1}}, world.QueueItems[loadJob](shard))
			assert.Equal(t, []otherJob{{N: 2}}, world.QueueItems[otherJob](shard))
			assert.Equal(t, uint64(4), shard.View().SpawnSeq())

			hp, _ := world.Get[hpComp](shard, kept)
			assert.Equal(t, hpComp{Current: 7}, hp)

			counter, _ := world.GetSingleton[counterSingleton](shard)
			assert.Equal(t, 5, counter.Value)

			// And it still works: the links are whole, so a destroy still takes the subtree.
			_, err = shard.Tick()
			require.NoError(t, err)

			shard.Destroy(kept)
			assert.False(t, shard.Alive(first))
			assert.False(t, shard.Alive(second))
			assert.Empty(t, slices.Collect(shard.OwnedBy("keep")))
			assert.Equal(t, shard.Digest(), shard.RecomputeDigest())
		})
	}
}

type rvWide struct{ W int64 }

// rvLocalShard builds a shard whose one table has the wire name "rv.rvLocal". A type declared in
// a function has the name of every other type so declared, so the two shards this returns give
// one wire name to two Go types.
func rvLocalShard(t *testing.T, text bool) *world.World {
	t.Helper()

	if text {
		type rvLocal struct{ V string }

		s := rvShard(t, world.Module("rv", world.Component[rvLocal]()))
		rvSpawn(t, s, "p:text", rvLocal{V: "kept"})

		return s
	}

	type rvLocal struct{ V int64 }

	s := rvShard(t, world.Module("rv", world.Component[rvLocal]()))
	rvSpawn(t, s, "p:number", rvLocal{V: 7})

	return s
}

// TestLoadFromShardWithOtherTypes records what Load(View) does when the two shards do
// not register the same types. A table or singleton only the destination has is left empty or
// zero. One only the source has is dropped without an error: StateSource is asked for the
// destination's types and has no way to say it holds more, so telling a migration that drops a
// table from a load into the wrong shard is left to the caller. The same wire name with another
// Go type is refused and the shard keeps its state.
func TestLoadFromShardWithOtherTypes(t *testing.T) {
	t.Parallel()

	src := rvShard(t, world.Module("rv",
		world.Component[rvHP](),
		world.Component[rvWide](),
		world.Singleton[rvTally](),
	))
	e := rvSpawn(t, src, "p:a", rvHP{V: 4}, rvWide{W: 9})
	require.NoError(t, world.SetSingleton(src, rvTally{Sum: 3}))

	dst := rvShard(t, world.Module("rv",
		world.Component[rvPos](),
		world.Component[rvHP](),
		world.Singleton[rvClock](),
	))
	rvSpawn(t, dst, "p:old", rvPos{X: 1}, rvHP{V: 1})
	require.NoError(t, world.SetSingleton(dst, rvClock{Count: 5}))

	require.NoError(t, dst.Load(src.View()))

	state := rvStateOf(dst)
	assert.Equal(t, []rvRow{{E: e, V: rvHP{V: 4}}}, state.Tables["rv.rvHP"])
	assert.Empty(t, state.Tables["rv.rvPos"], "a table the source lacks is empty")
	assert.NotContains(t, state.Tables, "rv.rvWide", "a table the destination lacks is dropped")
	assert.Equal(t, rvClock{}, state.Singles["rv.rvClock"], "a singleton the source lacks is zero")
	assert.Equal(t, world.Identity("p:a"), dst.Owner(e))
	assert.Equal(t, dst.Digest(), dst.RecomputeDigest())
	assert.NotEqual(t, src.Digest(), dst.Digest(), "the digest depends on the registered types")

	// The same wire name for another Go type: refused, and nothing changes.
	number, text := rvLocalShard(t, false), rvLocalShard(t, true)
	before := rvStateOf(text)

	require.ErrorIs(t, text.Load(number.View()), world.ErrInvalidState)
	assert.Equal(t, before, rvStateOf(text))
	assert.Equal(t, text.Digest(), text.RecomputeDigest())
}

// A view reads live tables. Clearing the destination before reading its own
// view would erase the source rows and leave the entities alive.
func TestLoadOfOwnViewWipesTables(t *testing.T) {
	t.Parallel()

	s := rvShard(t, rvPlainModule())
	for i := range 5 {
		rvSpawn(t, s, "p:a", rvHP{V: int64(i)})
	}

	before := rvStateOf(s)
	require.Len(t, before.Tables["rv.rvHP"], 5)

	if err := s.Load(s.View()); err != nil {
		require.ErrorIs(t, err, world.ErrInvalidState)
	}

	assert.Equal(t, before, rvStateOf(s), "loading a shard's own view must be refused or change nothing")
	assert.Equal(t, s.Digest(), s.RecomputeDigest())
}

// Load must leave the shard unchanged even if a malformed source panics
// after the first slots have already been overwritten.
func TestLoadPanicsOnMalformedSource(t *testing.T) {
	t.Parallel()

	build := func(t *testing.T) (*world.World, rvState) {
		t.Helper()

		s := rvShard(t, rvPlainModule())
		for i := range 3 {
			rvSpawn(t, s, "p:a", rvHP{V: int64(i)})
		}

		return s, rvStateOf(s)
	}

	t.Run("nil source", func(t *testing.T) {
		t.Parallel()

		s, before := build(t)

		var err error

		escaped := rvPanicOf(func() { err = s.Load(nil) })
		assert.Nil(t, escaped, "Load(nil) panicked")

		if escaped == nil {
			require.ErrorIs(t, err, world.ErrInvalidState)
		}

		assert.Equal(t, before, rvStateOf(s))
	})

	t.Run("negative slot count", func(t *testing.T) {
		t.Parallel()

		s, before := build(t)

		var err error

		escaped := rvPanicOf(func() { err = s.Load(&rvSource{count: -1}) })
		assert.Nil(t, escaped, "Load panicked on a negative EntitySlots")

		if escaped == nil {
			require.ErrorIs(t, err, world.ErrInvalidState)
		}

		assert.Equal(t, before, rvStateOf(s))
	})

	t.Run("a source that fails part way leaves the shard changed", func(t *testing.T) {
		t.Parallel()

		s, before := build(t)

		// The source says it has five slots and holds two: a truncated snapshot.
		src := &rvSource{count: 5, slots: []world.EntitySlot{{Generation: 7}, {Generation: 7}}, free: []uint32{0, 1}}

		_ = rvPanicOf(func() { _ = s.Load(src) })

		assert.Equal(t, before, rvStateOf(s), "a Load that did not succeed changed the shard")
		assert.Equal(t, s.Digest(), s.RecomputeDigest())
	})
}

// obNoOutboxes is a state source from before outboxes existed: it has no LoadOutbox.
type obNoOutboxes struct {
	world.StateSource
}

// obFilled is a state source whose outboxes hold what fill appends.
type obFilled struct {
	world.StateSource

	fill func(entry *world.SchemaEntry, into *world.OutboxLoader)
}

func (f obFilled) LoadOutbox(entry *world.SchemaEntry, into *world.OutboxLoader) error {
	f.fill(entry, into)
	return nil
}

// TestOutboxLoadValidation: Load refuses a source that cannot say what the outboxes hold, and one
// whose outboxes hold what no run of the shard could have left, and leaves the shard as it was.
func TestOutboxLoadValidation(t *testing.T) {
	t.Parallel()

	source := obShard(t)
	obTick(t, source, obSend{To: obHome, Text: "a", Bill: 1})
	obTick(t, source)

	note := obNote{Text: "n"}
	bill := obBill{Amount: 2}

	notes := func(ids ...world.OutboxID) func(*world.SchemaEntry, *world.OutboxLoader) {
		return func(entry *world.SchemaEntry, into *world.OutboxLoader) {
			if entry.Name != "ob.obNote" {
				return
			}

			for _, id := range ids {
				into.AppendCopy(id, obHome, unsafe.Pointer(&note))
			}
		}
	}

	cases := map[string]struct {
		src  world.StateSource
		want string
	}{
		"a source with no outboxes": {
			obNoOutboxes{source.View()}, "is not an OutboxSource",
		},
		"IDs out of order": {
			obFilled{source.View(), notes(obID(1, 1), obID(1, 0))}, "after message 1/1",
		},
		"an ID twice": {
			obFilled{source.View(), notes(obID(2, 0), obID(2, 0))}, "after message 2/0",
		},
		"an ID from a tick that has not run": {
			obFilled{source.View(), notes(obID(3, 0))}, "no tick up to 2 can have posted",
		},
		"an ID from tick 0": {
			obFilled{source.View(), notes(obID(0, 0))}, "no tick up to 2 can have posted",
		},
		"an ID in two outboxes": {
			obFilled{source.View(), func(entry *world.SchemaEntry, into *world.OutboxLoader) {
				if entry.Name == "ob.obNote" {
					into.AppendCopy(obID(1, 0), obHome, unsafe.Pointer(&note))
					into.AppendCopy(obID(2, 0), obHome, unsafe.Pointer(&note))
				} else {
					*(*obBill)(into.Append(obID(2, 0), obAway)) = bill
				}
			}}, "two outboxes hold a message with ID 2/0",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			shard := obShard(t)
			obTick(t, shard, obSend{To: obAway, Text: "mine"})

			before := shard.Digest()

			err := shard.Load(tc.src)
			require.ErrorIs(t, err, world.ErrInvalidState)
			require.ErrorContains(t, err, tc.want)

			assert.Equal(t, before, shard.Digest())
			assert.Equal(t, before, shard.RecomputeDigest())
			assert.Equal(t, []world.Posted[obNote]{{ID: obID(1, 0), To: obAway, Body: obNote{Text: "mine"}}},
				world.OutboxOf[obNote](shard))
		})
	}

	t.Run("a valid source, through the loader", func(t *testing.T) {
		t.Parallel()

		shard := obShard(t)

		require.NoError(
			t,
			shard.Load(obFilled{source.View(), func(entry *world.SchemaEntry, into *world.OutboxLoader) {
				assert.Equal(t, entry, into.Entry())

				if entry.Name == "ob.obNote" {
					*(*obNote)(into.Append(obID(1, 0), obHome)) = note
					into.AppendCopy(obID(2, 5), obAway, unsafe.Pointer(&note))
				} else {
					*(*obBill)(into.Append(obID(1, 1), obAway)) = bill
				}
			}}),
		)

		assert.Equal(t, shard.Digest(), shard.RecomputeDigest())
		assert.Equal(t, []world.Posted[obNote]{
			{ID: obID(1, 0), To: obHome, Body: note},
			{ID: obID(2, 5), To: obAway, Body: note},
		}, world.OutboxOf[obNote](shard))
		assert.Equal(
			t,
			[]world.Posted[obBill]{{ID: obID(1, 1), To: obAway, Body: bill}},
			world.OutboxOf[obBill](shard),
		)

		// And the loaded messages are acknowledged like posted ones.
		res := obTick(t, shard, obAck(2, 5), obAck(1, 1))
		assert.Equal(t, []world.OutboxID{obID(1, 1), obID(2, 5)}, res.Changes.OutboxAcked)
	})

	t.Run("a shard with no outbox loads a source with none", func(t *testing.T) {
		t.Parallel()

		from, err := world.New(obsModule())
		require.NoError(t, err)

		into, err := world.New(obsModule())
		require.NoError(t, err)
		require.NoError(t, into.Load(obNoOutboxes{from.View()}))
	})
}
