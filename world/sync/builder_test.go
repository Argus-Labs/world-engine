package sync_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// The seed helper leaves four entities: an unowned root and its child, then a root owned by p:a
// and its child.
const (
	freeRoot  = world.Entity(0<<32 | 1)
	freeChild = world.Entity(1<<32 | 1)
	aliceRoot = world.Entity(2<<32 | 1)
	aliceKid  = world.Entity(3<<32 | 1)

	alice   world.Identity = "p:a"
	bob     world.Identity = "p:b"
	charlie world.Identity = "p:c"
)

// tickFrame decodes the frame the builder made for a client, with the stock protobuf decoder.
func (w *testWorld) tickFrame(frames []sync.Frame, c *client) *worldv3.TickFrame {
	w.t.Helper()

	return frameFor(w.t, w, frames, c.id)
}

// frameFor decodes the frame the builder made for a session.
func frameFor(tb testing.TB, w *testWorld, frames []sync.Frame, id sync.SessionID) *worldv3.TickFrame {
	tb.Helper()

	for _, frame := range frames {
		if frame.Session != id {
			continue
		}

		var msg worldv3.ServerMessage
		require.NoError(tb, proto.Unmarshal(frame.AppendTo(nil), &msg))
		require.NotNil(tb, msg.GetTick(), "a frame is a ServerMessage holding a TickFrame")
		require.Equal(tb, uint64(w.shard.TickNum()), msg.GetTick().GetTick())

		return msg.GetTick()
	}

	require.FailNow(tb, "no frame for the session")

	return nil
}

// upserted returns the rows of table T a frame upserts.
func upserted[T any](w *testWorld, frame *worldv3.TickFrame) map[world.Entity]T {
	w.t.Helper()

	codec, err := wire.CodecFor[T](w.catalog)
	require.NoError(w.t, err)

	out := map[world.Entity]T{}

	for _, up := range frame.GetUpserts() {
		if up.GetTypeId() != typeID[T](w) {
			continue
		}

		require.Len(w.t, up.GetGenerations(), len(up.GetIndexes()))
		require.Len(w.t, up.GetRows(), len(up.GetIndexes()))

		for i, row := range up.GetRows() {
			var v T
			require.NoError(w.t, codec.Decode(row, &v))

			e := world.EntityFromSlot(up.GetIndexes()[i], up.GetGenerations()[i])
			require.NotContains(w.t, out, e, "one row per entity in a frame")
			out[e] = v
		}
	}

	return out
}

// deleted returns the entities whose row of table T a frame deletes.
func deleted[T any](w *testWorld, frame *worldv3.TickFrame) []world.Entity {
	w.t.Helper()

	var out []world.Entity

	for _, del := range frame.GetDeletes() {
		if del.GetTypeId() != typeID[T](w) {
			continue
		}

		require.Len(w.t, del.GetGenerations(), len(del.GetIndexes()))

		for i, idx := range del.GetIndexes() {
			out = append(out, world.EntityFromSlot(idx, del.GetGenerations()[i]))
		}
	}

	return out
}

// backingEnd returns the address of the final byte of b's backing array, used to verify that
// shared slices alias the same builder buffer.
func backingEnd(b []byte) *byte {
	full := b[:cap(b)]
	return &full[len(full)-1]
}

func TestBaselineThenTheNextTick(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	w.tick()
	w.tick(w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 7}))

	// A session that connects after tick 2 gets the state of tick 2, then tick 3.
	a := w.connect(alice, nil)
	assert.Equal(t, world.TickNum(2), a.mirror.Tick())
	w.requireExact(a)

	row, ok := sync.Get[Pub](a.mirror, freeRoot)
	require.True(t, ok)
	assert.Equal(t, Pub{N: 7, Tag: "pub"}, row)

	frames := w.step(w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 8}))
	frame := w.tickFrame(frames, a)
	assert.Equal(t, uint64(3), frame.GetTick())
	assert.Equal(t, map[world.Entity]Pub{freeRoot: {N: 8, Tag: "pub"}}, upserted[Pub](w, frame))

	w.deliver(frames, a)
	w.requireExact(a)
}

func TestEveryTickHasAFrame(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	// Nothing happens in these ticks, and each still has a frame: a few bytes that carry the tick.
	for want := uint64(1); want <= 3; want++ {
		frames := w.step()
		require.Len(t, frames, 1)
		assert.LessOrEqual(t, frames[0].Len(), 4)
		assert.Equal(t, want, w.tickFrame(frames, a).GetTick())
		w.deliver(frames, a)
	}
}

func TestOwnerRowsFollowTheIdentity(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a, b := w.connect(alice, nil), w.connect(bob, nil)

	// Alice holds the Owner rows of her root and of its child; Bob holds none.
	assert.Equal(t, 2, sync.Len[Own](a.mirror))
	assert.Equal(t, 0, sync.Len[Own](b.mirror))

	frames := w.step(w.do(bob,
		Op{Kind: opSetOwn, Entity: aliceKid, N: 5},
		Op{Kind: opSetOwn, Entity: freeRoot, N: 5},
		Op{Kind: opSpawn, Who: string(bob), Out: 1},
		Op{Kind: opSpawnChild, Reg: 1, Out: 2},
		Op{Kind: opSetOwn, Reg: 2, N: 6},
	))

	fa, fb := w.tickFrame(frames, a), w.tickFrame(frames, b)
	assert.Equal(t, map[world.Entity]Own{aliceKid: {Mark: ownMark(alice), N: 5}}, upserted[Own](w, fa))

	// The child Bob's command spawned has Bob's owner, so its row is Bob's. The row of the entity
	// nobody owns goes to no one.
	bobs := upserted[Own](w, fb)
	require.Len(t, bobs, 1)

	for _, row := range bobs {
		assert.Equal(t, Own{Mark: ownMark(bob), N: 6}, row)
	}

	w.deliver(frames, a, b)
	w.requireExact(a)
	w.requireExact(b)
}

func TestOwnerDeleteOfADestroyedEntity(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a, b := w.connect(alice, nil), w.connect(bob, nil)

	// After the tick the shard no longer knows who owned the entity: the delete is routed from
	// what the builder kept.
	frames := w.step(w.do(bob, Op{Kind: opDestroy, Entity: aliceRoot}))

	assert.ElementsMatch(t, []world.Entity{aliceRoot, aliceKid}, deleted[Own](w, w.tickFrame(frames, a)))
	assert.Empty(t, deleted[Own](w, w.tickFrame(frames, b)))
	assert.ElementsMatch(t, []world.Entity{aliceRoot, aliceKid}, deleted[Pub](w, w.tickFrame(frames, b)))

	w.deliver(frames, a, b)
	w.requireExact(a)
	w.requireExact(b)
}

func TestOwnerUpdatesAcrossReconnects(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	first, other, second := w.connect(alice, nil), w.connect(bob, nil), w.connect(alice, nil)

	update := func(n int64) []sync.Frame {
		return w.step(w.do(alice, Op{Kind: opSetOwn, Entity: aliceRoot, N: n}))
	}

	w.deliver(update(10), first, other, second)
	require.NoError(t, w.builder.Disconnect(first.id))
	w.deliver(update(20), other, second)

	row, ok := sync.Get[Own](second.mirror, aliceRoot)
	require.True(t, ok)
	assert.Equal(t, int64(20), row.N)
	require.NoError(t, w.builder.Disconnect(second.id))

	w.deliver(update(30), other)
	w.deliver(update(40), other)
	w.requireExact(other)

	back := w.connect(alice, nil)
	row, ok = sync.Get[Own](back.mirror, aliceRoot)
	require.True(t, ok)
	assert.Equal(t, int64(40), row.N)

	w.deliver(update(50), other, back)
	w.requireExact(other)
	w.requireExact(back)
}

func TestPrivateStateNeverLeaves(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	frames := w.step(w.do(alice,
		Op{Kind: opSetSecret, Entity: aliceRoot, N: 3},
		Op{Kind: opVault, N: 3},
		Op{Kind: opPurse, N: 3},
		Op{Kind: opScore, N: 3},
	))

	frame := w.tickFrame(frames, a)
	assert.Empty(t, frame.GetUpserts())
	// Of the three vars only the Public one travels.
	require.Len(t, frame.GetSingletons(), 1)
	assert.Equal(t, typeID[Score](w), frame.GetSingletons()[0].GetTypeId())
	assert.NotContains(t, string(frames[0].AppendTo(nil)), markSecret)

	w.deliver(frames, a)

	score, ok := sync.GetVar[Score](a.mirror)
	require.True(t, ok)
	assert.Equal(t, Score{N: 3}, score)
}

func TestEventRouting(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a, b := w.connect(alice, nil), w.connect(bob, nil)

	frames := w.step(w.do(alice,
		Op{Kind: opShout, N: 1},
		Op{Kind: opSeen, Entity: freeRoot, N: 2},
		Op{Kind: opWhisper, Who: string(bob), N: 3},
		Op{Kind: opNote, Who: string(alice), Entity: freeRoot, N: 4},
		Op{Kind: opWhisper, Who: "p:nobody", N: 5},
		Op{Kind: opWhisper, Who: "", N: 6},
	))
	w.deliver(frames, a, b)

	// Broadcast and About events reach every Everything session.
	for _, c := range []*client{a, b} {
		assert.Equal(t, []Shout{{N: 1}}, sync.EventsOf[Shout](c.mirror))
		assert.Equal(t, []Seen{{Entity: freeRoot, N: 2}}, sync.EventsOf[Seen](c.mirror))
	}

	// To events reach their target identity alone.
	assert.Empty(t, sync.EventsOf[Whisper](a.mirror))
	assert.Equal(t, []Whisper{{To: string(bob), Mark: toMark(string(bob)), N: 3}}, sync.EventsOf[Whisper](b.mirror))
	assert.Equal(t,
		[]Note{{To: string(alice), Entity: freeRoot, Mark: toMark(string(alice)), N: 4}},
		sync.EventsOf[Note](a.mirror))
	assert.Empty(t, sync.EventsOf[Note](b.mirror))

	// Event.Value boxes an event for code that has no Go type for it.
	require.Len(t, b.mirror.Events(), 3)
	assert.Equal(t, Shout{N: 1}, b.mirror.Events()[0].Value())
}

// TestInterleavedEventOrderingEverything verifies that Broadcast, About and To events arrive in
// exact emission order for Everything sessions while broadcast spans are encoded once and shared
// across sessions via Frame.Parts().
func TestInterleavedEventOrderingEverything(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a, b, c := w.connect(alice, nil), w.connect(bob, nil), w.connect(charlie, nil)

	frames := w.step(w.do(alice,
		Op{Kind: opShout, N: 1},
		Op{Kind: opWhisper, Who: string(alice), N: 2},
		Op{Kind: opWhisper, Who: string(alice), N: 3},
		Op{Kind: opWhisper, Who: string(bob), N: 4},
		Op{Kind: opShout, N: 5},
		Op{Kind: opSeen, Entity: freeRoot, N: 6},
		Op{Kind: opWhisper, Who: string(alice), N: 7},
		Op{Kind: opWhisper, Who: string(bob), N: 8},
		Op{Kind: opShout, N: 9},
		Op{Kind: opWhisper, Who: string(alice), N: 10},
		Op{Kind: opShout, N: 0}, // zero-value event payload
	))

	// Charlie received no To events, Owner rows or replies: one shared part covering the shared
	// tick buffer.
	pc := frames[2].Parts()
	require.Len(t, pc, 1)
	require.True(t, pc[0].Shared)
	sharedEnd := backingEnd(pc[0].Bytes)

	// Every Shared part in Alice's and Bob's frames must alias that exact same shared backing
	// buffer (encoded once, never re-encoded per session).
	var aliceShared, bobShared int

	for _, part := range frames[0].Parts() {
		if part.Shared {
			aliceShared++

			assert.Same(t, sharedEnd, backingEnd(part.Bytes))
		}
	}

	for _, part := range frames[1].Parts() {
		if part.Shared {
			bobShared++

			assert.Same(t, sharedEnd, backingEnd(part.Bytes))
		}
	}

	// Alice has 3 cut points (after Shout(1) coalescing Whisper(2)&Whisper(3), after Seen(6),
	// after Shout(9)), producing 4 shared spans around her 3 private event runs.
	assert.Equal(t, 4, aliceShared)
	// Bob has 2 cut points (after Shout(1) and after Seen(6)), producing 3 shared spans.
	assert.Equal(t, 3, bobShared)

	w.deliver(frames, a, b, c)

	assert.Equal(t, []any{
		Shout{N: 1},
		Whisper{To: string(alice), Mark: toMark(string(alice)), N: 2},
		Whisper{To: string(alice), Mark: toMark(string(alice)), N: 3},
		Shout{N: 5},
		Seen{Entity: freeRoot, N: 6},
		Whisper{To: string(alice), Mark: toMark(string(alice)), N: 7},
		Shout{N: 9},
		Whisper{To: string(alice), Mark: toMark(string(alice)), N: 10},
		Shout{N: 0},
	}, gotEvents(a.mirror))

	assert.Equal(t, []any{
		Shout{N: 1},
		Whisper{To: string(bob), Mark: toMark(string(bob)), N: 4},
		Shout{N: 5},
		Seen{Entity: freeRoot, N: 6},
		Whisper{To: string(bob), Mark: toMark(string(bob)), N: 8},
		Shout{N: 9},
		Shout{N: 0},
	}, gotEvents(b.mirror))

	assert.Equal(t, []any{
		Shout{N: 1},
		Shout{N: 5},
		Seen{Entity: freeRoot, N: 6},
		Shout{N: 9},
		Shout{N: 0},
	}, gotEvents(c.mirror))
}

func TestAnEventIsHandledBeforeItsEntityIsDeleted(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	var during []bool

	a.mirror.OnEvent(func(ev sync.Event) {
		if seen, ok := ev.Value().(Seen); ok {
			during = append(during, sync.Has[Pub](a.mirror, seen.Entity))
		}
	})

	// The entity is destroyed in the tick that emits an event about it.
	frames := w.step(w.do(alice, Op{Kind: opSeen, Entity: freeRoot, N: 1}, Op{Kind: opDestroy, Entity: freeRoot}))
	w.deliver(frames, a)

	assert.Equal(t, []bool{true}, during, "the event's handler still found the entity's row")
	assert.False(t, sync.Has[Pub](a.mirror, freeRoot), "and the row is gone once the frame is applied")
}

func TestAnEventAboutAnEntityNoClientEverSaw(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	// Spawned and destroyed inside one tick: no ChangeSet lists the entity, no frame carries a
	// row of it, and the event about it still goes out.
	frames := w.step(w.do(alice,
		Op{Kind: opSpawn, Who: string(bob), Out: 1},
		Op{Kind: opSetPub, Reg: 1, N: 1},
		Op{Kind: opSeen, Reg: 1, N: 9},
		Op{Kind: opDestroy, Reg: 1},
	))

	frame := w.tickFrame(frames, a)
	assert.Empty(t, frame.GetUpserts())
	assert.Empty(t, frame.GetDeletes())

	w.deliver(frames, a)

	events := sync.EventsOf[Seen](a.mirror)
	require.Len(t, events, 1)
	assert.Equal(t, int64(9), events[0].N)
	assert.False(t, sync.Has[Pub](a.mirror, events[0].Entity))
	w.requireExact(a)
}

func TestARepliesTravelWithItsEffects(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a, b := w.connect(alice, nil), w.connect(bob, nil)

	accepted := w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 42})
	rejected := w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 99})
	body, _ := rejected.Body.(Do)
	body.Reject = true
	rejected.Body = body

	frames := w.step(accepted, rejected)
	fa := w.tickFrame(frames, a)

	// The reply and the row the command wrote are in one frame; the rejected command left nothing.
	assert.Equal(t, map[world.Entity]Pub{freeRoot: {N: 42, Tag: "pub"}}, upserted[Pub](w, fa))
	require.Len(t, fa.GetReplies(), 2)
	assert.Empty(t, w.tickFrame(frames, b).GetReplies(), "a reply goes to its sender only")

	w.deliver(frames, a, b)
	assert.Equal(t, []sync.Reply{
		{Seq: accepted.Seq, Code: worldv3.ReplyCode_REPLY_CODE_OK},
		{Seq: rejected.Seq, Code: worldv3.ReplyCode_REPLY_CODE_REJECTED, Message: "no:p:a"},
	}, a.mirror.Replies())
	assert.True(t, a.mirror.Replies()[0].OK())
	assert.False(t, a.mirror.Replies()[1].OK())
}

func TestATransportReplyGoesToItsSession(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	first, second := w.connect(alice, nil), w.connect(alice, nil)

	// The transport refused a command before any tick saw it.
	require.NoError(t, w.builder.Reply(second.id, 7, worldv3.ReplyCode_REPLY_CODE_MALFORMED, "bad"))
	require.ErrorIs(t,
		w.builder.Reply(9999, 7, worldv3.ReplyCode_REPLY_CODE_MALFORMED, ""), sync.ErrUnknownSession)

	frames := w.step()
	w.deliver(frames, first, second)
	assert.Empty(t, first.mirror.Replies())
	assert.Equal(t,
		[]sync.Reply{{Seq: 7, Code: worldv3.ReplyCode_REPLY_CODE_MALFORMED, Message: "bad"}},
		second.mirror.Replies())

	// It is sent once.
	frames = w.step()
	w.deliver(frames, first, second)
	assert.Empty(t, second.mirror.Replies())
}

func TestTwoSessionsOfOneIdentity(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	first, second, other := w.connect(alice, nil), w.connect(alice, nil), w.connect(bob, nil)

	cmd := w.do(alice, Op{Kind: opSetOwn, Entity: aliceRoot, N: 4}, Op{Kind: opWhisper, Who: string(alice), N: 1})
	frames := w.step(cmd)
	w.deliver(frames, first, second, other)

	// Both of Alice's sessions get her row, her event and her reply.
	for _, c := range []*client{first, second} {
		w.requireExact(c)
		assert.Len(t, sync.EventsOf[Whisper](c.mirror), 1)
		assert.Len(t, c.mirror.Replies(), 1)
	}

	assert.Empty(t, other.mirror.Replies())
	w.requireExact(other)
}

func TestAnIdentityReplacedAtOneBoundary(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	// Alice leaves and Bob joins between the same two ticks. Nothing of Alice's may reach Bob.
	require.NoError(t, w.builder.Disconnect(a.id))
	b := w.connect(bob, nil)
	assert.Zero(t, sync.Len[Own](b.mirror))

	frames := w.step(w.do(alice,
		Op{Kind: opSetOwn, Entity: aliceRoot, N: 11},
		Op{Kind: opWhisper, Who: string(alice), N: 1},
		Op{Kind: opDelOwn, Entity: aliceKid},
	))

	frame := w.tickFrame(frames, b)
	assert.Empty(t, frame.GetUpserts())
	assert.Empty(t, frame.GetDeletes())
	assert.Empty(t, frame.GetEvents())
	assert.Empty(t, frame.GetReplies())

	// Alice comes back and holds her rows as they are now.
	back := w.connect(alice, nil)
	w.requireExact(back)
	assert.Equal(t, 1, sync.Len[Own](back.mirror))
}

func TestReset(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	frames := w.step(w.do(alice, Op{Kind: opScore, N: 5}, Op{Kind: opSeason, N: 5}))
	w.deliver(frames, a)

	frames = w.step(w.do(alice, Op{Kind: opShout, N: 1}, Op{Kind: opReset}))
	frame := w.tickFrame(frames, a)

	// The reset frame deletes every row the session held, zeroes the run's vars, and still carries
	// the tick's events and replies.
	assert.True(t, frame.GetReset_())
	assert.Len(t, deleted[Pub](w, frame), 4)
	assert.Len(t, deleted[Own](w, frame), 2)
	assert.Len(t, frame.GetEvents(), 1)
	assert.Len(t, frame.GetReplies(), 1)

	// A var set back to zero is an upsert with an empty value. The PerWorld one is untouched.
	require.Len(t, frame.GetSingletons(), 1)
	assert.Equal(t, typeID[Score](w), frame.GetSingletons()[0].GetTypeId())
	assert.Empty(t, frame.GetSingletons()[0].GetValue())

	w.deliver(frames, a)
	assert.True(t, a.mirror.WasReset())
	assert.Zero(t, sync.Len[Pub](a.mirror))
	assert.Zero(t, sync.Len[Own](a.mirror))
	w.requireExact(a)

	season, _ := sync.GetVar[Season](a.mirror)
	assert.Equal(t, Season{N: 5}, season)

	// The next tick runs Init: the same entity IDs come back as new entities.
	frames = w.step()
	w.deliver(frames, a)
	assert.False(t, a.mirror.WasReset())
	assert.Equal(t, 4, sync.Len[Pub](a.mirror))
	assert.Equal(t, 2, sync.Len[Own](a.mirror))
	w.requireExact(a)
}

func TestCallsMustComeBetweenTicks(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	// The shard has run tick 1 and Build has not seen it: a baseline taken now would hold the
	// tick whose frame comes next.
	result := w.tick()

	_, err := w.builder.Connect(bob, nil)
	require.ErrorIs(t, err, sync.ErrBuildPending)

	_, err = w.builder.Baseline(a.id)
	require.ErrorIs(t, err, sync.ErrBuildPending)

	frames, err := w.builder.Build(result)
	require.NoError(t, err)
	w.deliver(frames, a)

	// The same tick twice, and a tick out of order, are refused.
	_, err = w.builder.Build(result)
	require.ErrorIs(t, err, sync.ErrTickOrder)

	w.tick()

	_, err = w.builder.Build(w.tick())
	require.ErrorIs(t, err, sync.ErrTickOrder)

	// Resync and a fresh baseline put the session right again.
	w.builder.Resync()
	w.baseline(a)
	w.requireExact(a)
	w.deliver(w.step(), a)
	w.requireExact(a)
}

func TestBuildAfterConnectInOneBoundaryIsRefused(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	// Tick, connect, then build that tick: the baseline already holds the tick, so its frame
	// would be a repeat.
	result := w.tick(w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 1}))
	a := w.connect(alice, nil)
	assert.Equal(t, world.TickNum(1), a.mirror.Tick())

	_, err := w.builder.Build(result)
	require.ErrorIs(t, err, sync.ErrTickOrder)
}

func TestSessionErrors(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	// An entity with no owner has the empty identity as its owner: a session that held it would
	// be sent every unowned Owner row.
	_, err := w.builder.Connect("", nil)
	require.ErrorIs(t, err, sync.ErrNoIdentity)

	_, err = w.builder.Baseline(12)
	require.ErrorIs(t, err, sync.ErrUnknownSession)
	require.ErrorIs(t, w.builder.Disconnect(12), sync.ErrUnknownSession)

	a := w.connect(alice, nil)
	assert.Equal(t, 1, w.builder.Sessions())
	require.NoError(t, w.builder.Disconnect(a.id))
	require.ErrorIs(t, w.builder.Disconnect(a.id), sync.ErrUnknownSession)
	assert.Zero(t, w.builder.Sessions())
}

func TestEditsOutsideATickNeedAResync(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	// Before anyone connects the shard can be set up freely: the first Connect reads it whole.
	var extra world.Entity

	require.NoError(t, w.shard.Do(func(ctx *world.Context) {
		extra = ctx.Entities.Spawn(alice)
		w.game.Pub.Set(extra, Pub{N: 1})
		w.game.Pos.Set(extra, Pos{X: 3})
		w.game.Own.Set(extra, Own{Mark: ownMark(alice), N: 3})
	}))

	a := w.connect(alice, nil)
	w.requireExact(a)

	// With a session connected an edit outside a tick is invisible to Build.
	require.NoError(t, w.shard.Do(func(*world.Context) {
		w.game.Pub.Set(extra, Pub{N: 2})
	}))
	w.builder.Resync()
	w.baseline(a)
	w.requireExact(a)
	assert.Equal(t, w.shard.TickNum(), w.builder.Tick())
}

func TestSharedBytesAreNotCopied(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a, b, c := w.connect(alice, nil), w.connect(bob, nil), w.connect(charlie, nil)

	frames := w.step(w.do(alice,
		Op{Kind: opSetPub, Entity: freeRoot, N: 1}, Op{Kind: opSetOwn, Entity: aliceRoot, N: 1}))
	require.Len(t, frames, 3)

	// Bob and the third session have nothing of their own this tick: each frame is the one shared
	// message, the same memory.
	pb, pc := frames[1].Parts(), frames[2].Parts()
	require.Len(t, pb, 1)
	require.Len(t, pc, 1)
	assert.True(t, pb[0].Shared)
	assert.True(t, pc[0].Shared)
	assert.Same(t, &pb[0].Bytes[0], &pc[0].Bytes[0])

	// Alice has a reply and an Owner row: her frame is a head of her own, the shared body, and
	// her own fields. The body is still the shared memory.
	pa := frames[0].Parts()
	require.Len(t, pa, 3)
	assert.False(t, pa[0].Shared)
	assert.True(t, pa[1].Shared)
	assert.False(t, pa[2].Shared)
	assert.True(t, bytes.HasSuffix(pb[0].Bytes, pa[1].Bytes))
	assert.Same(t, &pb[0].Bytes[len(pb[0].Bytes)-1], &pa[1].Bytes[len(pa[1].Bytes)-1])

	var buf bytes.Buffer

	n, err := frames[0].WriteTo(&buf)
	require.NoError(t, err)
	assert.Equal(t, int64(frames[0].Len()), n)
	assert.Equal(t, frames[0].AppendTo(nil), buf.Bytes())

	w.deliver(frames, a, b, c)

	for _, cl := range []*client{a, b, c} {
		w.requireExact(cl)
	}
}

func TestAZeroRowKeepsItsPlace(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	// Pos{} encodes to no bytes at all. Its row is still an element of the rows column, so the
	// three columns of the table stay the same length.
	frames := w.step(w.do(alice,
		Op{Kind: opSpawn, Who: string(alice), Out: 1},
		Op{Kind: opSetPos, Reg: 1, N: 0},
		Op{Kind: opSpawn, Who: string(alice), Out: 2},
		Op{Kind: opSetPos, Reg: 2, N: 4},
	))

	rows := upserted[Pos](w, w.tickFrame(frames, a))
	require.Len(t, rows, 2)
	assert.Contains(t, rows, world.EntityFromSlot(4, 1))
	assert.Equal(t, Pos{}, rows[world.EntityFromSlot(4, 1)])

	w.deliver(frames, a)
	w.requireExact(a)
}

func TestABaselineInParts(t *testing.T) {
	t.Parallel()

	w := newWorld(t, sync.WithBaselineBytes(40))

	for range 3 {
		w.tick(w.do(alice,
			Op{Kind: opSpawn, Who: string(alice), Out: 1},
			Op{Kind: opSetPub, Reg: 1, N: 1},
			Op{Kind: opSetOwn, Reg: 1, N: 1},
			Op{Kind: opScore, N: 9},
		))
	}

	id, err := w.builder.Connect(alice, nil)
	require.NoError(t, err)

	parts, err := w.builder.Baseline(id)
	require.NoError(t, err)
	require.Greater(t, len(parts), 2)

	// Another session can join before the first writer sends any part.
	// It must not overwrite the first session's baseline or its Owner rows.
	other := w.connect(bob, nil)
	w.requireExact(other)

	mirror := sync.NewMirror(w.catalog)

	for i, part := range parts {
		var msg worldv3.ServerMessage
		require.NoError(t, proto.Unmarshal(part, &msg))
		require.NotNil(t, msg.GetBaseline())
		assert.Equal(t, uint64(3), msg.GetBaseline().GetTick())
		assert.Equal(t, i < len(parts)-1, msg.GetBaseline().GetMore(), "every part but the last says more follow")

		require.NoError(t, mirror.Apply(part))
	}

	w.requireExact(&client{id: id, identity: alice, mirror: mirror})
}

func TestBuilderNeedsTheShardsCatalogAndBoundEventCodecs(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	type Extra struct{ N int64 }

	other, err := world.New(func(reg *world.Registry) world.Game {
		_ = world.NewTable[Extra](reg, "other.Extra", world.Public)
		return noopGame{}
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })

	_, err = sync.NewBuilder(other, w.catalog)
	require.ErrorIs(t, err, sync.ErrNotBound)

	// A world whose event codecs were not bound via BindCodecs is refused so private reflectCodec
	// bytes can never leak onto the wire.
	unbound, err := world.New(func(reg *world.Registry) world.Game {
		return newTestGame(reg)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = unbound.Close() })

	cat, err := wire.ReflectCatalog(unbound.Schema())
	require.NoError(t, err)

	_, err = sync.NewBuilder(unbound, cat)
	require.ErrorIs(t, err, sync.ErrNotBound)
}

type noopGame struct{}

func (noopGame) Update(*world.Context) {}
