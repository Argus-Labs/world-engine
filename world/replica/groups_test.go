package replica_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/replica"
)

const (
	cy world.Identity = "p:c"

	red  world.Identity = "g:red"
	blue world.Identity = "g:blue"
)

// groupsOf is a membership a test sets by hand, between ticks.
type groupsOf map[world.Identity][]world.Identity

func (m groupsOf) Groups(viewer world.Identity) []world.Identity { return m[viewer] }

// hear sets the groups viewer hears, and returns m.
func (m groupsOf) hear(viewer world.Identity, groups ...world.Identity) groupsOf {
	m[viewer] = groups
	return m
}

// newGroupWorld returns a test world whose players hear groups by m.
func newGroupWorld(t testing.TB, m replica.Membership) *testWorld {
	t.Helper()

	w := newWorld(t, replica.WithMembership(m))
	w.membership = m

	return w
}

// spawnOwned runs a tick that spawns an entity owned by owner, with an Own row, and returns it.
// It must run before any session connects: it builds no frames.
func spawnOwned(w *testWorld, owner world.Identity) world.Entity {
	w.t.Helper()

	result := w.tick(w.do(alice, Op{Kind: opSpawn, Who: string(owner), Out: 1}, Op{Kind: opSetOwn, Reg: 1, N: 1}))
	require.Len(w.t, result.Changes.Spawned, 1)

	return result.Changes.Spawned[0]
}

func TestGroupRowsReachEveryHearer(t *testing.T) {
	t.Parallel()

	m := make(groupsOf).hear(alice, red).hear(bob, red).hear(cy, blue)
	w := newGroupWorld(t, m)
	r, bl := spawnOwned(w, red), spawnOwned(w, blue)

	a, b, c := w.connect(alice, nil), w.connect(bob, nil), w.connect(cy, nil)
	w.requireExact(a)
	w.requireExact(b)
	w.requireExact(c)

	_, ok := replica.Get[Own](c.mirror, r)
	assert.False(t, ok, "Cy hears blue only")

	frames := w.step(w.do(alice, Op{Kind: opSetOwn, Entity: r, N: 2}, Op{Kind: opSetOwn, Entity: bl, N: 2}))

	want := map[world.Entity]Own{r: {Mark: ownMark(red), N: 2}}
	assert.Equal(t, want, upserted[Own](w, w.tickFrame(frames, a)))
	assert.Equal(t, want, upserted[Own](w, w.tickFrame(frames, b)))
	assert.Equal(t, map[world.Entity]Own{bl: {Mark: ownMark(blue), N: 2}}, upserted[Own](w, w.tickFrame(frames, c)))

	w.deliver(frames, a, b, c)
	w.requireExact(a)
	w.requireExact(b)
	w.requireExact(c)
}

func TestJoiningAndLeavingAGroup(t *testing.T) {
	t.Parallel()

	m := make(groupsOf).hear(alice, red).hear(cy, blue)
	w := newGroupWorld(t, m)
	r := spawnOwned(w, red)

	a, c := w.connect(alice, nil), w.connect(cy, nil)

	m.hear(cy, blue, red)

	frames := w.step()
	assert.Equal(t, map[world.Entity]Own{r: {Mark: ownMark(red), N: 1}}, upserted[Own](w, w.tickFrame(frames, c)))
	assert.Empty(t, upserted[Own](w, w.tickFrame(frames, a)), "Alice already holds it")
	w.deliver(frames, a, c)
	w.requireExact(c)

	// While Cy hears red, red's changes reach Cy like any hearer.
	frames = w.step(w.do(alice, Op{Kind: opSetOwn, Entity: r, N: 3}))
	assert.Equal(t, map[world.Entity]Own{r: {Mark: ownMark(red), N: 3}}, upserted[Own](w, w.tickFrame(frames, c)))
	w.deliver(frames, a, c)

	m.hear(cy, blue)

	frames = w.step()
	assert.Equal(t, []world.Entity{r}, deleted[Own](w, w.tickFrame(frames, c)))
	assert.Empty(t, deleted[Own](w, w.tickFrame(frames, a)))
	w.deliver(frames, a, c)
	w.requireExact(a)
	w.requireExact(c)
}

// A joiner between two SyncEvery flushes gets the value last sent, not the shard's.
func TestAJoinerGetsTheValueLastSent(t *testing.T) {
	t.Parallel()

	m := make(groupsOf).hear(alice, red)
	w := newGroupWorld(t, m)

	// Tick 1 spawns the row. OwnSlow flushes on ticks 3, 6 and 9.
	result := w.tick(w.do(alice, Op{Kind: opSpawn, Who: string(red), Out: 1}, Op{Kind: opSetOwnSlow, Reg: 1, N: 1}))
	r := result.Changes.Spawned[0]

	a, c := w.connect(alice, nil), w.connect(cy, nil)
	w.deliver(w.step(), a, c)
	w.deliver(w.step(), a, c)

	// Tick 4 changes the row and Cy joins red; tick 5 changes it back, so the flush of tick 6
	// skips it.
	m.hear(cy, red)

	frames := w.step(w.do(alice, Op{Kind: opSetOwnSlow, Entity: r, N: 2}))
	want := OwnSlow{Mark: ownMark(red), N: 1}
	assert.Equal(t, map[world.Entity]OwnSlow{r: want}, upserted[OwnSlow](w, w.tickFrame(frames, c)))
	w.deliver(frames, a, c)
	w.deliver(w.step(w.do(alice, Op{Kind: opSetOwnSlow, Entity: r, N: 1})), a, c)
	w.deliver(w.step(), a, c)

	for _, viewer := range []*client{a, c} {
		got, ok := replica.Get[OwnSlow](viewer.mirror, r)
		require.True(t, ok)
		assert.Equal(t, want, got, "%s", viewer.identity)
	}
}

// An event To a group goes to its hearers as of the end of the tick.
func TestSwitchingGroupsInOneTick(t *testing.T) {
	t.Parallel()

	m := make(groupsOf).hear(alice, red).hear(bob, red).hear(cy, blue)
	w := newGroupWorld(t, m)
	r, bl := spawnOwned(w, red), spawnOwned(w, blue)

	a, b, c := w.connect(alice, nil), w.connect(bob, nil), w.connect(cy, nil)

	m.hear(bob, blue)

	frames := w.step(w.do(alice,
		Op{Kind: opWhisper, Who: string(red), N: 1},
		Op{Kind: opWhisper, Who: string(blue), N: 2},
	))

	fb := w.tickFrame(frames, b)
	assert.Equal(t, []world.Entity{r}, deleted[Own](w, fb))
	assert.Equal(t, map[world.Entity]Own{bl: {Mark: ownMark(blue), N: 1}}, upserted[Own](w, fb))

	w.deliver(frames, a, b, c)
	w.requireExact(b)

	whispers := func(c *client) []int64 {
		var out []int64
		for _, ev := range replica.EventsOf[Whisper](c.mirror) {
			out = append(out, ev.N)
		}

		return out
	}

	assert.Equal(t, []int64{1}, whispers(a))
	assert.Equal(t, []int64{2}, whispers(b))
	assert.Equal(t, []int64{2}, whispers(c))
}

func TestAGroupNobodyHears(t *testing.T) {
	t.Parallel()

	m := make(groupsOf).hear(alice, red)
	w := newGroupWorld(t, m)
	r := spawnOwned(w, red)

	a := w.connect(alice, nil)

	m.hear(alice)

	frames := w.step()
	assert.Equal(t, []world.Entity{r}, deleted[Own](w, w.tickFrame(frames, a)))
	w.deliver(frames, a)

	frames = w.step(w.do(alice, Op{Kind: opSetOwn, Entity: r, N: 4}))
	assert.Empty(t, upserted[Own](w, w.tickFrame(frames, a)))
	w.deliver(frames, a)

	m.hear(alice, red)

	frames = w.step()
	assert.Equal(t, map[world.Entity]Own{r: {Mark: ownMark(red), N: 4}}, upserted[Own](w, w.tickFrame(frames, a)))
	w.deliver(frames, a)
	w.requireExact(a)

	// Alice's last session leaves, red's rows change, and Alice comes back.
	require.NoError(t, w.builder.Disconnect(a.id))
	w.step(w.do(alice, Op{Kind: opSetOwn, Entity: r, N: 5}))

	a = w.connect(alice, nil)
	w.requireExact(a)
}

func TestResyncReadsGroupsAgain(t *testing.T) {
	t.Parallel()

	m := make(groupsOf)
	w := newGroupWorld(t, m)
	r := spawnOwned(w, red)

	a := w.connect(alice, nil)
	_, ok := replica.Get[Own](a.mirror, r)
	require.False(t, ok)

	m.hear(alice, red)

	w.builder.Resync()
	w.baseline(a)
	w.requireExact(a)

	frames := w.step(w.do(alice, Op{Kind: opSetOwn, Entity: r, N: 6}))
	w.deliver(frames, a)
	w.requireExact(a)
	assert.Equal(t, 1, replica.GroupRecords(w.builder))

	// Alice leaves red: the builder drops red's record.
	m.hear(alice)

	w.builder.Resync()
	w.baseline(a)
	w.requireExact(a)
	assert.Zero(t, replica.GroupRecords(w.builder))
}

func TestAGroupCannotConnect(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	_, err := w.builder.Connect(red, nil)
	require.ErrorIs(t, err, replica.ErrGroupIdentity)
	assert.Zero(t, w.builder.Sessions())
}

func TestAGroupGetsNoReplies(t *testing.T) {
	t.Parallel()

	w := newGroupWorld(t, make(groupsOf).hear(alice, red))
	a := w.connect(alice, nil)

	frames := w.step(w.do(red, Op{Kind: opShout}))
	w.deliver(frames, a)
	assert.Empty(t, a.mirror.Replies())
}
