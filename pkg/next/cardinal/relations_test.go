package cardinal_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// fzTree builds this tree out of tick, with an fzA row on every node, and returns its nodes:
//
//	root
//	├── a
//	│   ├── a1
//	│   └── a2
//	└── b
//	    └── b1
//
// The nodes are spawned in the order root, a, b, a1, b1, a2, so spawn order and depth-first order
// differ.
type fzTree struct{ root, a, b, a1, b1, a2 cardinal.Entity }

func (tree fzTree) all() []cardinal.Entity {
	return []cardinal.Entity{tree.root, tree.a, tree.b, tree.a1, tree.b1, tree.a2}
}

func (h *fzHarness) tree(t *testing.T) fzTree {
	t.Helper()

	var tree fzTree

	spawn := func(parent cardinal.Entity, v int64) cardinal.Entity {
		want := h.d.m.spawnChild(parent)
		if parent == 0 {
			want = h.d.m.spawnAs(fzOwner2, 0)
		}

		h.d.m.setA(h.d.born(want), v)
		h.d.m.commitSetup()

		for _, s := range []*cardinal.Shard{h.first, h.second} {
			var (
				got cardinal.Entity
				err error
			)

			if parent != 0 {
				got, err = s.SpawnChild(parent, fzA{V: v})
			} else {
				got, err = s.Spawn(fzOwner2, fzA{V: v})
			}

			require.NoError(t, err)
			require.Equal(t, want, got)
		}

		return want
	}

	tree.root = spawn(0, 1)
	tree.a = spawn(tree.root, 2)
	tree.b = spawn(tree.root, 3)
	tree.a1 = spawn(tree.a, 4)
	tree.b1 = spawn(tree.b, 5)
	tree.a2 = spawn(tree.a, 6)

	h.check(t)

	return tree
}

// TestDestroyTakesTheSubtree: destroying an entity destroys every descendant with it, depth-first
// with children in spawn order. That order is the order the rows leave their tables in and the
// order the slots are freed in, so it decides what the next spawns are called.
func TestDestroyTakesTheSubtree(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	h.prefill(t, 6)
	tree := h.tree(t)
	depthFirst := []cardinal.Entity{tree.root, tree.a, tree.a1, tree.a2, tree.b, tree.b1}

	res, err := h.run(t, h.d.build(fzSpec{pre: []fzOp{fzDestroy(tree.root)}}), true)
	require.NoError(t, err)

	assert.Equal(t, depthFirst, res.Changes.Destroyed)
	assert.Equal(t, depthFirst, changeOf(res, "fz.fzA").Deleted)

	for _, e := range tree.all() {
		assert.False(t, h.first.Alive(e))
		assert.False(t, cardinal.Has[fzA](h.first, e))
	}

	// The slots were freed in that order, and the last one freed is the first one reused.
	var reused []uint32
	for _, e := range h.nextSpawns(len(depthFirst)) {
		reused = append(reused, e.Index())
	}

	slices.Reverse(reused)

	for i, e := range depthFirst {
		assert.Equal(t, e.Index(), reused[i])
	}

	h.finish(t)
}

// TestDestroyInsideTheTree: destroying a node in the middle takes what is under it and leaves the
// rest, and the parent stops listing it.
func TestDestroyInsideTheTree(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	tree := h.tree(t)

	res, err := h.run(t, h.d.build(fzSpec{
		// b1 goes first on its own, so the destroy of the root's subtree finds it already gone.
		pre:  []fzOp{fzDestroy(tree.b1), fzDestroy(tree.a)},
		cmds: []fzCmdSpec{fzReject(fzDestroy(tree.root)), fzAccept(fzSetA(tree.a1, 9), fzSpawnChild(tree.a))},
	}), true)
	require.NoError(t, err)

	assert.Equal(t, []cardinal.Entity{tree.b1, tree.a, tree.a1, tree.a2}, res.Changes.Destroyed)
	assert.Empty(t, res.Changes.Spawned, "a child cannot be spawned under a destroyed entity")
	assert.Equal(t, []cardinal.Entity{tree.b}, slices.Collect(h.first.Children(tree.root)))
	assert.Empty(t, slices.Collect(h.first.Children(tree.b)))
	assert.Equal(t, []cardinal.Entity{tree.root, tree.b}, slices.Collect(h.first.OwnedBy(fzOwner2)))
	assert.Equal(t, cardinal.Entity(0), h.first.Parent(tree.a))
	assert.Equal(t, tree.root, h.first.Parent(tree.b))
	// The counter is a diagnostic, not state: the first shard ran the tick twice, around a restore.
	assert.Equal(t, uint64(2), h.second.DroppedWrites(), "the write to a1 and the spawn under a")

	h.finish(t)
}

// TestChildrenKeepSpawnOrder: Children, Of and OwnedBy visit in spawn order whatever slots the
// entities landed in, and a shard loaded from a view visits in the same order.
func TestChildrenKeepSpawnOrder(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	tree := h.tree(t)

	// a1's slot is freed, and the next child of a takes it: a lower slot than a2's, spawned later.
	_, err := h.run(t, h.d.build(fzSpec{pre: []fzOp{fzDestroy(tree.a1)}}), false)
	require.NoError(t, err)

	late := h.nextSpawns(1)[0]
	require.Equal(t, tree.a1.Index(), late.Index())
	require.Less(t, late.Index(), tree.a2.Index())

	_, err = h.run(t, h.d.build(fzSpec{pre: []fzOp{fzSpawnChild(tree.a), fzSetA(late, 7)}}), true)
	require.NoError(t, err)

	want := []cardinal.Entity{tree.a2, late}
	assert.Equal(t, want, slices.Collect(h.first.Children(tree.a)))
	assert.Equal(t, fzOwner2, h.first.Owner(late), "a child has its parent's owner")
	assert.Equal(t,
		[]cardinal.Entity{tree.root, tree.a, tree.b, tree.b1, tree.a2, late},
		slices.Collect(h.first.OwnedBy(fzOwner2)))

	loaded, err := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
	require.NoError(t, err)
	require.NoError(t, loaded.Load(h.first.View()))
	assert.Equal(t, want, slices.Collect(loaded.Children(tree.a)))
	assert.Equal(t, slices.Collect(h.first.OwnedBy(fzOwner2)), slices.Collect(loaded.OwnedBy(fzOwner2)))

	// The loaded shard cascades as the original does.
	loaded.Destroy(tree.a)
	h.first.Destroy(tree.a)
	assert.Equal(t, h.first.Digest(), loaded.Digest())
	assert.Equal(t, loaded.Digest(), loaded.RecomputeDigest())
}

// TestSpawnChildOutOfTick covers the setup API.
func TestSpawnChildOutOfTick(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
	require.NoError(t, err)

	alice := cardinal.PlayerIdentity("alice")
	parent, err := shard.Spawn(alice)
	require.NoError(t, err)

	child, err := shard.SpawnChild(parent, fzA{V: 1})
	require.NoError(t, err)
	assert.Equal(t, parent, shard.Parent(child))
	assert.Equal(t, alice, shard.Owner(child))

	before := shard.Digest()

	_, err = shard.SpawnChild(parent, struct{}{})
	require.ErrorIs(t, err, cardinal.ErrUnregisteredComponent)
	assert.Equal(t, before, shard.Digest(), "a spawn that fails leaves no entity behind")

	shard.Destroy(parent)

	got, err := shard.SpawnChild(parent, fzA{V: 2})
	require.ErrorIs(t, err, cardinal.ErrInvalidEntity)
	assert.Zero(t, got)
	assert.False(t, shard.Alive(child))
	assert.NotEqual(t, before, shard.Digest())
	assert.Empty(t, slices.Collect(shard.OwnedBy(alice)))
	assert.Empty(t, slices.Collect(shard.OwnedBy("")), "the empty identity owns nothing")
}

type remHP struct{ V int64 }

type remTag struct{ Name string }

// remLog is what remWatcher saw: one line per removed row.
type remLog struct {
	HP   cardinal.List[int64]
	Who  cardinal.List[cardinal.Entity]
	Tags cardinal.List[string]
}

type remCmd struct {
	Destroy, Delete, Revive cardinal.Entity
	Fail                    bool
}

type remEditor struct {
	Cmds  cardinal.Cmds[remCmd]
	HP    cardinal.Write[remHP]
	World cardinal.Entities
}

func (s remEditor) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[remCmd]) error {
		s.World.Destroy(c.Body.Destroy)

		if hp := s.HP.Mut(c.Body.Delete); hp != nil {
			hp.V += 100 // the value the row last held is what a watcher sees
		}

		s.HP.Delete(c.Body.Delete)
		s.HP.Set(c.Body.Revive, remHP{V: -1})

		if c.Body.Fail {
			return cardinal.Reject("no")
		}

		return nil
	})
}

type remWatcher struct {
	HP   cardinal.Removed[remHP]
	Tags cardinal.Removed[remTag]
	Log  cardinal.WriteSingleton[remLog]
}

func (s remWatcher) Run(cardinal.Tick) {
	var seen remLog

	for e, hp := range s.HP.All() {
		seen.HP.Append(hp.V)
		seen.Who.Append(e)
	}

	for _, tag := range s.Tags.All() {
		seen.Tags.Append(tag.Name)
	}

	s.Log.Set(seen)
}

// TestRemovedYieldsTheRowsDeletedThisTick: a system scheduled after the delete sees each removed
// row once, with the value it last held, whether it was deleted or its entity was destroyed, in a
// table the deleting system has no handle for too. A row set again is not removed; a rejected
// command removed nothing; the next tick starts with nothing removed.
func TestRemovedYieldsTheRowsDeletedThisTick(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("rem",
		cardinal.Component[remHP](),
		cardinal.Component[remTag](),
		cardinal.Singleton[remLog](),
		cardinal.Command[remCmd](),
		cardinal.System[remEditor](),
		cardinal.System[remWatcher](),
	))
	require.NoError(t, err)

	alice := cardinal.PlayerIdentity("alice")
	spawn := func(parent cardinal.Entity, hp int64, tag string) cardinal.Entity {
		t.Helper()

		var e cardinal.Entity
		if parent == 0 {
			e, err = shard.Spawn(alice, remHP{V: hp}, remTag{Name: tag})
		} else {
			e, err = shard.SpawnChild(parent, remHP{V: hp}, remTag{Name: tag})
		}

		require.NoError(t, err)

		return e
	}

	tick := func(cmds ...remCmd) remLog {
		t.Helper()

		in := cardinal.TickInput{}
		for i, cmd := range cmds {
			in.Inputs = append(in.Inputs, cardinal.Input{Sender: alice, Seq: uint64(i), Body: cmd})
		}

		_, err = shard.Tick(in)
		require.NoError(t, err)

		seen, _ := cardinal.GetSingleton[remLog](shard)

		return seen
	}

	parent := spawn(0, 1, "parent")
	child := spawn(parent, 2, "child")
	loner := spawn(0, 3, "loner")
	back := spawn(0, 4, "back")
	kept := spawn(0, 5, "kept")

	seen := tick(
		remCmd{Delete: loner},
		remCmd{Delete: back},
		remCmd{Destroy: kept, Fail: true}, // rejected: kept is not removed
		remCmd{Destroy: parent, Revive: back},
		remCmd{Delete: back}, // deleted, set again, deleted again: listed once, where it first was
	)

	assert.Equal(t, []cardinal.Entity{loner, back, parent, child}, slices.Collect(seen.Who.Values()))
	assert.Equal(t, []int64{103, 99, 1, 2}, slices.Collect(seen.HP.Values()),
		"each row with the value it held when it was last deleted")
	assert.Equal(t, []string{"parent", "child"}, slices.Collect(seen.Tags.Values()),
		"a destroy removes rows in every table; a Delete only its own")

	seen = tick(remCmd{Delete: loner})
	assert.Zero(t, seen.Who.Len(), "nothing is removed twice, and a new tick starts clean")
	assert.True(t, shard.Alive(kept))
}

// TestRemovedThroughSavepoints: a row that is deleted, set again and deleted again, before and
// inside commands that are kept or rolled back, is removed once or not at all. The fuzz systems
// check Removed against the model after every operation, and the harness checks the ChangeSet's
// Deleted list and the order the rows leave the table in.
func TestRemovedThroughSavepoints(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	e := h.prefill(t, 12) // e[i] has an fzA row unless i%3 == 0

	res, err := h.run(t, h.d.build(fzSpec{
		pre: []fzOp{
			fzDeleteA(e[1]), fzSetA(e[1], 5), fzDeleteA(e[1]), // deleted twice: removed once
			fzDeleteA(e[2]), fzSetA(e[2], 6), // deleted and set again: not removed
			fzDeleteA(e[4]),
		},
		cmds: []fzCmdSpec{
			// Rolled back: e[2] is not removed after all, e[4] stays removed with the value it had,
			// e[5] was never removed, e[1] is removed once, where it first was.
			fzReject(
				fzDeleteA(e[2]),
				fzSetA(e[4], 7),
				fzDeleteA(e[4]),
				fzDeleteA(e[5]),
				fzSetA(e[1], 8),
				fzDeleteA(e[1]),
			),
			// Kept: e[4] is set again, e[7] removed, e[2] removed for the second time.
			fzAccept(fzSetA(e[4], 9), fzDeleteA(e[7]), fzDeleteA(e[2])),
			fzOutcome(outcomeError, fzSetA(e[7], 1), fzSetA(e[1], 2), fzDestroy(e[8])),
		},
		post:  []fzOp{fzSetA(e[7], 3), fzDeleteA(e[7]), fzDestroy(e[10])},
		cmds2: []fzCmdSpec{fzReject(fzSetA(e[10], 4), fzSetA(e[2], 4)), fzAccept(fzDeleteA(e[11]), fzSetA(e[11], 11))},
	}), true)
	require.NoError(t, err)

	a := changeOf(res, "fz.fzA")
	assert.Equal(t, []cardinal.Entity{e[1], e[2], e[7], e[10]}, a.Deleted, "in the order they were first deleted")
	assert.Equal(t, []cardinal.Entity{e[4]}, rowEntities(a.Updated))
	assert.Empty(t, a.Inserted)

	h.finish(t)
}

// tweakedSource is a shard's view with some of what Load reads replaced.
type tweakedSource struct {
	cardinal.StateView

	slot    func(i int, slot cardinal.EntitySlot) cardinal.EntitySlot
	seq     uint64
	pending bool
}

func (s tweakedSource) EntitySlot(i int) cardinal.EntitySlot {
	slot := s.StateView.EntitySlot(i)
	if s.slot != nil {
		slot = s.slot(i, slot)
	}

	return slot
}

func (s tweakedSource) SpawnSeq() uint64 {
	return s.StateView.SpawnSeq() + s.seq
}

func (s tweakedSource) InitPending() bool {
	return s.StateView.InitPending() != s.pending
}

// TestDigestCoversRelations: two states that differ only in who is whose child, in the order two
// entities were spawned in, in the spawn counter, in whether the Init systems are still to run, or
// in the order of a queue are different states: the next ticks would differ, so the digests must.
func TestDigestCoversRelations(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	tree := h.tree(t)
	base := h.first.Digest()

	load := func(src cardinal.StateSource) uint64 {
		t.Helper()

		shard, err := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
		require.NoError(t, err)
		require.NoError(t, shard.Load(src))
		require.Equal(t, shard.Digest(), shard.RecomputeDigest())

		return shard.Digest()
	}

	view := h.first.View()
	require.Equal(t, base, load(tweakedSource{StateView: view}), "an untouched source loads to the same state")

	// a2 becomes a child of b instead of a: same slots, owners and spawn numbers.
	moved := load(tweakedSource{StateView: view, slot: func(i int, slot cardinal.EntitySlot) cardinal.EntitySlot {
		if uint32(i) == tree.a2.Index() {
			slot.Parent = tree.b
		}

		return slot
	}})
	assert.NotEqual(t, base, moved, "the parent of an entity")

	// a2 becomes a root.
	orphaned := load(tweakedSource{StateView: view, slot: func(i int, slot cardinal.EntitySlot) cardinal.EntitySlot {
		if uint32(i) == tree.a2.Index() {
			slot.Parent = 0
		}

		return slot
	}})
	assert.NotEqual(t, base, orphaned)
	assert.NotEqual(t, moved, orphaned)

	// b1 and a2, the two newest, swap spawn numbers: a's and b's children are the same sets, but
	// the owner's entities come in another order.
	seqB1, seqA2 := view.EntitySlot(int(tree.b1.Index())).Seq, view.EntitySlot(int(tree.a2.Index())).Seq
	swapped := load(tweakedSource{StateView: view, slot: func(i int, slot cardinal.EntitySlot) cardinal.EntitySlot {
		switch uint32(i) {
		case tree.b1.Index():
			slot.Seq = seqA2
		case tree.a2.Index():
			slot.Seq = seqB1
		}

		return slot
	}})
	assert.NotEqual(t, base, swapped, "the order two entities were spawned in")

	assert.NotEqual(t, base, load(tweakedSource{StateView: view, seq: 1}), "the spawn counter")
	assert.NotEqual(t, base, load(tweakedSource{StateView: view, pending: true}), "a pending Init run")

	// The same two jobs queued in the two orders.
	digests := make([]uint64, 2)

	for i, order := range [][]int64{{1, 2}, {2, 1}} {
		shard, err := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
		require.NoError(t, err)

		for _, v := range order {
			require.NoError(t, cardinal.PushQueue(shard, fzShardJob{V: v}))
		}

		digests[i] = shard.Digest()
		require.Equal(t, digests[i], shard.RecomputeDigest())
	}

	assert.NotEqual(t, digests[0], digests[1], "the order of a queue")
}
