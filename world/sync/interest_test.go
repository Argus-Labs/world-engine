package sync_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/sync/synctest"
)

// listInterest is an interest the test sets by hand. The builder asks it after each tick, so what
// a test puts in before a tick is what the session sees once that tick is built.
type listInterest struct {
	set sync.EntitySet
}

func (l *listInterest) Visible(world.Identity) sync.EntitySet { return l.set }

func (l *listInterest) show(roots ...world.Entity) {
	l.set.Clear()

	for _, e := range roots {
		l.set.Add(e)
	}
}

// watcher is a client whose interest is a listInterest.
type watcher struct {
	w      *testWorld
	id     sync.SessionID
	mirror *sync.Mirror
	list   *listInterest
}

func newWatcher(w *testWorld, identity world.Identity, roots ...world.Entity) *watcher {
	w.t.Helper()

	list := &listInterest{}
	list.show(roots...)

	id, err := w.builder.Connect(identity, list)
	require.NoError(w.t, err)

	parts, err := w.builder.Baseline(id)
	require.NoError(w.t, err)

	mirror := sync.NewMirror(w.catalog)
	for _, part := range parts {
		require.NoError(w.t, mirror.Apply(part))
	}

	return &watcher{w: w, id: id, mirror: mirror, list: list}
}

// apply gives the watcher its frame and checks its mirror against what its interest holds.
func (x *watcher) apply(frames []sync.Frame, identity world.Identity) {
	x.w.t.Helper()

	for _, frame := range frames {
		if frame.Session == x.id {
			require.NoError(x.w.t, x.mirror.Apply(frame.AppendTo(nil)))
		}
	}

	want := synctest.Visible(x.w.shard, x.w.catalog, identity, x.list.set)
	require.Empty(x.w.t, synctest.Diff(x.w.catalog, want, synctest.Held(x.mirror, x.w.catalog)))
}

func TestInterestDecidesPublicRowsOnly(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	x := newWatcher(w, alice, freeRoot)

	// The session sees the unowned root and, with it, its child. It does not see Alice's own
	// entities' Public rows, and it still holds their Owner rows: those follow the identity.
	assert.True(t, sync.Has[Pub](x.mirror, freeRoot))
	assert.True(t, sync.Has[Pub](x.mirror, freeChild))
	assert.False(t, sync.Has[Pub](x.mirror, aliceRoot))
	assert.True(t, sync.Has[Own](x.mirror, aliceRoot))
	assert.True(t, sync.Has[Own](x.mirror, aliceKid))

	frames := w.step(w.do(alice,
		Op{Kind: opSetPub, Entity: freeChild, N: 5},
		Op{Kind: opSetPub, Entity: aliceKid, N: 5},
		Op{Kind: opSetOwn, Entity: aliceKid, N: 5},
	))
	x.apply(frames, alice)

	row, _ := sync.Get[Pub](x.mirror, freeChild)
	assert.Equal(t, int64(5), row.N)
	assert.False(t, sync.Has[Pub](x.mirror, aliceKid))

	own, _ := sync.Get[Own](x.mirror, aliceKid)
	assert.Equal(t, int64(5), own.N)
}

func TestViewersSplitAndRejoin(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := newWatcher(w, alice, freeRoot, aliceRoot)
	b := newWatcher(w, bob, freeRoot, aliceRoot)

	// The public changes match, but only Alice gets the Owner row and
	// reply. Only Bob gets the addressed event.
	frames := w.step(w.do(alice,
		Op{Kind: opSetPub, Entity: freeChild, N: 5},
		Op{Kind: opSetOwn, Entity: aliceKid, N: 6},
		Op{Kind: opWhisper, Who: string(bob), N: 7},
	))
	a.apply(frames, alice)
	b.apply(frames, bob)
	assert.Len(t, a.mirror.Replies(), 1)
	assert.Empty(t, b.mirror.Replies())
	assert.Empty(t, sync.EventsOf[Whisper](a.mirror))
	assert.Len(t, sync.EventsOf[Whisper](b.mirror), 1)

	// Same highest index, different membership. Bob must lose the root
	// without overwriting Alice's frame, even if they shared the last one.
	b.list.show(aliceRoot)

	frames = w.step(w.do(alice, Op{Kind: opSetPub, Entity: freeChild, N: 8}))
	a.apply(frames, alice)
	b.apply(frames, bob)

	// Matching final sets are insufficient. Only Bob needs the entering rows.
	b.list.show(freeRoot, aliceRoot)

	frames = w.step()
	a.apply(frames, alice)
	b.apply(frames, bob)
	assert.Empty(t, upserted[Pub](w, frameFor(t, w, frames, a.id)))
	assert.Len(t, upserted[Pub](w, frameFor(t, w, frames, b.id)), 2)

	// Both views now change together, including the about-to-leave event.
	a.list.show(aliceRoot)
	b.list.show(aliceRoot)

	frames = w.step(w.do(alice, Op{Kind: opSeen, Entity: freeChild, N: 9}))
	a.apply(frames, alice)
	b.apply(frames, bob)

	for _, x := range []*watcher{a, b} {
		assert.Equal(t, []Seen{{Entity: freeChild, N: 9}}, sync.EventsOf[Seen](x.mirror))
	}
}

// TestInterleavedEventOrderingCustomInterest verifies exact cross-audience emission ordering for
// filtered viewers (and view sharing when filtered viewers have no To events).
func TestInterleavedEventOrderingCustomInterest(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := newWatcher(w, alice, freeRoot)
	b := newWatcher(w, bob, aliceRoot)
	c := newWatcher(w, charlie, freeRoot)
	d := newWatcher(w, "p:d", freeRoot)

	frames := w.step(w.do(alice,
		Op{Kind: opWhisper, Who: string(alice), N: 1},
		Op{Kind: opSeen, Entity: freeRoot, N: 2},
		Op{Kind: opWhisper, Who: string(alice), N: 3},
		Op{Kind: opSeen, Entity: aliceRoot, N: 4},
		Op{Kind: opShout, N: 5},
		Op{Kind: opWhisper, Who: string(bob), N: 6},
		Op{Kind: opSeen, Entity: freeRoot, N: 7},
		Op{Kind: opWhisper, Who: string(alice), N: 8},
	))

	// Charlie and Dave have the same interest and no To events: their filtered public parts share
	// the same backing buffer and are marked Shared.
	pc, pd := frames[2].Parts(), frames[3].Parts()
	require.Len(t, pc, 2)
	require.Len(t, pd, 2)
	assert.True(t, pc[1].Shared)
	assert.True(t, pd[1].Shared)
	assert.Same(t, &pc[1].Bytes[0], &pd[1].Bytes[0])

	a.apply(frames, alice)
	b.apply(frames, bob)
	c.apply(frames, charlie)
	d.apply(frames, "p:d")

	assert.Equal(t, []any{
		Whisper{To: string(alice), Mark: toMark(string(alice)), N: 1},
		Seen{Entity: freeRoot, N: 2},
		Whisper{To: string(alice), Mark: toMark(string(alice)), N: 3},
		Shout{N: 5},
		Seen{Entity: freeRoot, N: 7},
		Whisper{To: string(alice), Mark: toMark(string(alice)), N: 8},
	}, gotEvents(a.mirror))

	assert.Equal(t, []any{
		Seen{Entity: aliceRoot, N: 4},
		Shout{N: 5},
		Whisper{To: string(bob), Mark: toMark(string(bob)), N: 6},
	}, gotEvents(b.mirror))

	wantShared := []any{
		Seen{Entity: freeRoot, N: 2},
		Shout{N: 5},
		Seen{Entity: freeRoot, N: 7},
	}
	assert.Equal(t, wantShared, gotEvents(c.mirror))
	assert.Equal(t, wantShared, gotEvents(d.mirror))
}

func TestEnteringSendsRowsAndLeavingDeletesThem(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	x := newWatcher(w, bob, freeRoot)

	// Alice's root comes into view and the unowned one goes out, in a tick that changes neither.
	x.list.show(aliceRoot)

	frames := w.step()
	frame := frameFor(t, w, frames, x.id)

	// Entering: every row under the root, though none of them changed this tick.
	assert.Equal(t, map[world.Entity]Pub{aliceRoot: {N: 1, Tag: "seed"}, aliceKid: {N: 2, Tag: "seed"}},
		upserted[Pub](w, frame))
	assert.Equal(t, map[world.Entity]Pos{aliceRoot: {X: 1}}, upserted[Pos](w, frame))
	// Leaving: a delete for every row the session held under the root.
	assert.ElementsMatch(t, []world.Entity{freeRoot, freeChild}, deleted[Pub](w, frame))
	assert.ElementsMatch(t, []world.Entity{freeRoot}, deleted[Pos](w, frame))

	x.apply(frames, bob)

	// A root that stays in view sends only what changes.
	frames = w.step(w.do(alice, Op{Kind: opSetPub, Entity: aliceKid, N: 9}, Op{Kind: opSetPub, Entity: freeRoot, N: 9}))
	frame = frameFor(t, w, frames, x.id)
	assert.Equal(t, map[world.Entity]Pub{aliceKid: {N: 9, Tag: "pub"}}, upserted[Pub](w, frame))
	assert.Empty(t, frame.GetDeletes())
	x.apply(frames, bob)

	// A row that is deleted while in view is deleted for the session; one that is out of view is
	// not mentioned.
	frames = w.step(w.do(alice, Op{Kind: opDestroy, Entity: aliceKid}, Op{Kind: opDestroy, Entity: freeChild}))
	frame = frameFor(t, w, frames, x.id)
	assert.Equal(t, []world.Entity{aliceKid}, deleted[Pub](w, frame))
	x.apply(frames, bob)
}

func TestEventsAboutAnEntityFollowInterest(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	sees := newWatcher(w, bob, freeRoot)
	blind := newWatcher(w, charlie, aliceRoot)
	leaves := newWatcher(w, "p:d", freeRoot)

	// The third session's interest drops the root in this very tick: it could see the entity when
	// the tick started, so the event is still its to get.
	leaves.list.show()

	frames := w.step(w.do(alice,
		Op{Kind: opSeen, Entity: freeChild, N: 1}, // about a child: goes by its root
		Op{Kind: opShout, N: 2},
		Op{Kind: opSpawn, Who: string(alice), Out: 1},
		Op{Kind: opSeen, Reg: 1, N: 3},
		Op{Kind: opDestroy, Reg: 1},
	))

	for _, x := range []*watcher{sees, blind, leaves} {
		require.NoError(t, x.mirror.Apply(frameBytes(t, frames, x.id)))
		assert.Equal(t, []Shout{{N: 2}}, sync.EventsOf[Shout](x.mirror), "an event about nothing reaches everyone")
	}

	// The event about an entity that lived inside the tick has no root to go by: a session with
	// an interest of its own does not get it.
	assert.Equal(t, []Seen{{Entity: freeChild, N: 1}}, sync.EventsOf[Seen](sees.mirror))
	assert.Empty(t, sync.EventsOf[Seen](blind.mirror))
	assert.Equal(t, []Seen{{Entity: freeChild, N: 1}}, sync.EventsOf[Seen](leaves.mirror))

	// An event about an entity destroyed in the tick reaches the sessions that saw it.
	frames = w.step(w.do(alice, Op{Kind: opSeen, Entity: freeChild, N: 4}, Op{Kind: opDestroy, Entity: freeRoot}))
	require.NoError(t, sees.mirror.Apply(frameBytes(t, frames, sees.id)))
	assert.Equal(t, []Seen{{Entity: freeChild, N: 4}}, sync.EventsOf[Seen](sees.mirror))
	assert.False(t, sync.Has[Pub](sees.mirror, freeChild))
}

func TestACustomInterestMayHoldEverything(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	list := &listInterest{set: sync.AllEntities()}
	id, err := w.builder.Connect(bob, list)
	require.NoError(t, err)

	parts, err := w.builder.Baseline(id)
	require.NoError(t, err)

	mirror := sync.NewMirror(w.catalog)
	for _, part := range parts {
		require.NoError(t, mirror.Apply(part))
	}

	assert.Equal(t, 4, sync.Len[Pub](mirror))

	frames := w.step(w.do(alice, Op{Kind: opSpawn, Who: string(bob), Out: 1}, Op{Kind: opSetPub, Reg: 1, N: 3}))
	require.NoError(t, mirror.Apply(frameBytes(t, frames, id)))
	assert.Equal(t, 5, sync.Len[Pub](mirror))

	// From everything to nothing: every row leaves.
	list.set = sync.EntitySet{}

	frames = w.step()
	require.NoError(t, mirror.Apply(frameBytes(t, frames, id)))
	assert.Zero(t, sync.Len[Pub](mirror))
	assert.Zero(t, sync.Len[Pos](mirror))
}

func TestEntitySet(t *testing.T) {
	t.Parallel()

	var set sync.EntitySet

	assert.False(t, set.Has(e1))
	assert.False(t, set.IsAll())

	set.Add(e3)
	set.Add(e1)
	set.Add(0)
	assert.True(t, set.Has(e1))
	assert.True(t, set.Has(e3))
	assert.False(t, set.Has(e2))
	assert.False(t, set.Has(world.Entity(3<<32|8)), "another generation of the index is another entity")
	assert.False(t, set.Has(0))

	set.Remove(world.Entity(3<<32 | 8))
	assert.True(t, set.Has(e3))
	set.Remove(e3)
	set.Remove(world.Entity(99 << 32))
	assert.False(t, set.Has(e3))

	set.Clear()
	assert.False(t, set.Has(e1))

	all := sync.AllEntities()
	assert.True(t, all.IsAll())
	assert.True(t, all.Has(e2))
	assert.False(t, all.Has(0), "the zero Entity is no entity")

	everything := sync.Everything{}.Visible("p:x")
	assert.True(t, everything.IsAll())
}

func TestInterestDoesNotOutliveAReset(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	x := newWatcher(w, bob, freeRoot)

	// The run is reset while the session's interest still names the root. The reset frame deletes
	// what the session held.
	frames := w.step(w.do(alice, Op{Kind: opReset}))
	require.NoError(t, x.mirror.Apply(frameBytes(t, frames, x.id)))
	assert.Zero(t, sync.Len[Pub](x.mirror))

	// The next tick's Init spawns an entity with the same ID. It is another entity, and this time
	// the session's interest does not hold it: what the session saw of the old one gives it no
	// claim on an event about the new one.
	x.list.show()

	frames = w.step(w.do(alice, Op{Kind: opSeen, Entity: freeRoot, N: 1}))
	require.NoError(t, x.mirror.Apply(frameBytes(t, frames, x.id)))
	assert.Empty(t, sync.EventsOf[Seen](x.mirror))
	assert.Zero(t, sync.Len[Pub](x.mirror))
}

func frameBytes(tb testing.TB, frames []sync.Frame, id sync.SessionID) []byte {
	tb.Helper()

	for _, frame := range frames {
		if frame.Session == id {
			return frame.AppendTo(nil)
		}
	}

	require.FailNow(tb, "no frame for the session")

	return nil
}
