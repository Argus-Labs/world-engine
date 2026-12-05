package replica_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// The seed system leaves four entities: an unowned root and its child, then a root owned by p:a
// and its child.
const (
	freeRoot  = cardinal.Entity(0<<32 | 1)
	freeChild = cardinal.Entity(1<<32 | 1)
	aliceRoot = cardinal.Entity(2<<32 | 1)
	aliceKid  = cardinal.Entity(3<<32 | 1)

	alice cardinal.Identity = "p:a"
	bob   cardinal.Identity = "p:b"
)

// tickFrame decodes the frame the builder made for a client, with the stock protobuf decoder.
func (w *world) tickFrame(frames []replica.Frame, c *client) *cardinalv2.TickFrame {
	w.t.Helper()

	return frameFor(w.t, w, frames, c.id)
}

// frameFor decodes the frame the builder made for a session.
func frameFor(t testing.TB, w *world, frames []replica.Frame, id replica.SessionID) *cardinalv2.TickFrame {
	t.Helper()

	for _, frame := range frames {
		if frame.Session != id {
			continue
		}

		var msg cardinalv2.ServerMessage
		require.NoError(t, proto.Unmarshal(frame.AppendTo(nil), &msg))
		require.NotNil(t, msg.GetTick(), "a frame is a ServerMessage holding a TickFrame")
		require.Equal(t, uint64(w.shard.TickNum()), msg.GetTick().GetTick())

		return msg.GetTick()
	}

	require.FailNow(t, "no frame for the session")

	return nil
}

// upserted returns the rows of table T a frame upserts.
func upserted[T any](w *world, frame *cardinalv2.TickFrame) map[cardinal.Entity]T {
	w.t.Helper()

	codec, err := wire.CodecFor[T](w.catalog)
	require.NoError(w.t, err)

	out := map[cardinal.Entity]T{}

	for _, up := range frame.GetUpserts() {
		if up.GetTypeId() != typeID[T](w) {
			continue
		}

		require.Len(w.t, up.GetGenerations(), len(up.GetIndexes()))
		require.Len(w.t, up.GetRows(), len(up.GetIndexes()))

		for i, row := range up.GetRows() {
			var v T
			require.NoError(w.t, codec.Decode(row, &v))

			e := cardinal.Entity(uint64(up.GetIndexes()[i])<<32 | uint64(up.GetGenerations()[i]))
			require.NotContains(w.t, out, e, "one row per entity in a frame")
			out[e] = v
		}
	}

	return out
}

// deleted returns the entities whose row of table T a frame deletes.
func deleted[T any](w *world, frame *cardinalv2.TickFrame) []cardinal.Entity {
	w.t.Helper()

	var out []cardinal.Entity

	for _, del := range frame.GetDeletes() {
		if del.GetTypeId() != typeID[T](w) {
			continue
		}

		require.Len(w.t, del.GetGenerations(), len(del.GetIndexes()))

		for i, idx := range del.GetIndexes() {
			out = append(out, cardinal.Entity(uint64(idx)<<32|uint64(del.GetGenerations()[i])))
		}
	}

	return out
}

func TestBaselineThenTheNextTick(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	w.tick()
	w.tick(w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 7}))

	// A session that connects after tick 2 gets the state of tick 2, then tick 3.
	a := w.connect(alice, nil)
	assert.Equal(t, cardinal.TickNum(2), a.mirror.Tick())
	w.requireExact(a)

	row, ok := replica.Get[Pub](a.mirror, freeRoot)
	require.True(t, ok)
	assert.Equal(t, Pub{N: 7, Tag: "pub"}, row)

	frames := w.step(w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: 8}))
	frame := w.tickFrame(frames, a)
	assert.Equal(t, uint64(3), frame.GetTick())
	assert.Equal(t, map[cardinal.Entity]Pub{freeRoot: {N: 8, Tag: "pub"}}, upserted[Pub](w, frame))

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
	assert.Equal(t, 2, replica.Len[Own](a.mirror))
	assert.Equal(t, 0, replica.Len[Own](b.mirror))

	frames := w.step(w.do(bob,
		Op{Kind: opSetOwn, Entity: aliceKid, N: 5},
		Op{Kind: opSetOwn, Entity: freeRoot, N: 5},
		Op{Kind: opSpawn, Who: string(bob), Out: 1},
		Op{Kind: opSpawnChild, Reg: 1, Out: 2},
		Op{Kind: opSetOwn, Reg: 2, N: 6},
	))

	fa, fb := w.tickFrame(frames, a), w.tickFrame(frames, b)
	assert.Equal(t, map[cardinal.Entity]Own{aliceKid: {Mark: ownMark(alice), N: 5}}, upserted[Own](w, fa))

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

	assert.ElementsMatch(t, []cardinal.Entity{aliceRoot, aliceKid}, deleted[Own](w, w.tickFrame(frames, a)))
	assert.Empty(t, deleted[Own](w, w.tickFrame(frames, b)))
	assert.ElementsMatch(t, []cardinal.Entity{aliceRoot, aliceKid}, deleted[Pub](w, w.tickFrame(frames, b)))

	w.deliver(frames, a, b)
	w.requireExact(a)
	w.requireExact(b)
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
	// Of the three singletons only the Public one travels. An Owner singleton has no owner.
	require.Len(t, frame.GetSingletons(), 1)
	assert.Equal(t, typeID[Score](w), frame.GetSingletons()[0].GetTypeId())
	assert.NotContains(t, string(frames[0].AppendTo(nil)), markSecret)

	w.deliver(frames, a)

	score, ok := replica.GetSingleton[Score](a.mirror)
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

	// An event with neither option reaches everyone, and so does one about an entity when the
	// viewers see the whole shard.
	for _, c := range []*client{a, b} {
		assert.Equal(t, []Shout{{N: 1}}, replica.EventsOf[Shout](c.mirror))
		assert.Equal(t, []Seen{{Entity: freeRoot, N: 2}}, replica.EventsOf[Seen](c.mirror))
	}

	// An event with To reaches that identity alone, also when it names an entity.
	assert.Empty(t, replica.EventsOf[Whisper](a.mirror))
	assert.Equal(t, []Whisper{{To: string(bob), Mark: toMark(string(bob)), N: 3}}, replica.EventsOf[Whisper](b.mirror))
	assert.Equal(t,
		[]Note{{To: string(alice), Entity: freeRoot, Mark: toMark(string(alice)), N: 4}},
		replica.EventsOf[Note](a.mirror))
	assert.Empty(t, replica.EventsOf[Note](b.mirror))

	// Event.Value boxes an event for code that has no Go type for it.
	require.Len(t, b.mirror.Events(), 3)
	assert.Equal(t, Shout{N: 1}, b.mirror.Events()[0].Value())
}

func TestAnEventIsHandledBeforeItsEntityIsDeleted(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	var during []bool

	a.mirror.OnEvent(func(ev replica.Event) {
		if seen, ok := ev.Value().(Seen); ok {
			during = append(during, replica.Has[Pub](a.mirror, seen.Entity))
		}
	})

	// The entity is destroyed in the tick that emits an event about it.
	frames := w.step(w.do(alice, Op{Kind: opSeen, Entity: freeRoot, N: 1}, Op{Kind: opDestroy, Entity: freeRoot}))
	w.deliver(frames, a)

	assert.Equal(t, []bool{true}, during, "the event's handler still found the entity's row")
	assert.False(t, replica.Has[Pub](a.mirror, freeRoot), "and the row is gone once the frame is applied")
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

	events := replica.EventsOf[Seen](a.mirror)
	require.Len(t, events, 1)
	assert.Equal(t, int64(9), events[0].N)
	assert.False(t, replica.Has[Pub](a.mirror, events[0].Entity))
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
	assert.Equal(t, map[cardinal.Entity]Pub{freeRoot: {N: 42, Tag: "pub"}}, upserted[Pub](w, fa))
	require.Len(t, fa.GetReplies(), 2)
	assert.Empty(t, w.tickFrame(frames, b).GetReplies(), "a reply goes to its sender only")

	w.deliver(frames, a, b)
	assert.Equal(t, []replica.Reply{
		{Seq: accepted.Seq, Code: cardinalv2.ReplyCode_REPLY_CODE_OK},
		{Seq: rejected.Seq, Code: cardinalv2.ReplyCode_REPLY_CODE_REJECTED, Message: "no:p:a"},
	}, a.mirror.Replies())
	assert.True(t, a.mirror.Replies()[0].OK())
	assert.False(t, a.mirror.Replies()[1].OK())
}

func TestATransportReplyGoesToItsSession(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	first, second := w.connect(alice, nil), w.connect(alice, nil)

	// The transport refused a command before any tick saw it.
	require.NoError(t, w.builder.Reply(second.id, 7, cardinalv2.ReplyCode_REPLY_CODE_MALFORMED, "bad"))
	require.ErrorIs(t,
		w.builder.Reply(9999, 7, cardinalv2.ReplyCode_REPLY_CODE_MALFORMED, ""), replica.ErrUnknownSession)

	frames := w.step()
	w.deliver(frames, first, second)
	assert.Empty(t, first.mirror.Replies())
	assert.Equal(t,
		[]replica.Reply{{Seq: 7, Code: cardinalv2.ReplyCode_REPLY_CODE_MALFORMED, Message: "bad"}},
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
		assert.Len(t, replica.EventsOf[Whisper](c.mirror), 1)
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
	assert.Zero(t, replica.Len[Own](b.mirror))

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
	assert.Equal(t, 1, replica.Len[Own](back.mirror))
}

func TestReset(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a := w.connect(alice, nil)

	frames := w.step(w.do(alice, Op{Kind: opScore, N: 5}, Op{Kind: opSeason, N: 5}))
	w.deliver(frames, a)

	frames = w.step(w.do(alice, Op{Kind: opShout, N: 1}, Op{Kind: opReset}))
	frame := w.tickFrame(frames, a)

	// The reset frame deletes every row the session held, zeroes the run's singletons, and still
	// carries the tick's events and replies.
	assert.True(t, frame.GetReset_())
	assert.Len(t, deleted[Pub](w, frame), 4)
	assert.Len(t, deleted[Own](w, frame), 2)
	assert.Len(t, frame.GetEvents(), 1)
	assert.Len(t, frame.GetReplies(), 1)

	// A singleton set back to zero is an upsert with an empty value. The PerShard one is untouched.
	require.Len(t, frame.GetSingletons(), 1)
	assert.Equal(t, typeID[Score](w), frame.GetSingletons()[0].GetTypeId())
	assert.Empty(t, frame.GetSingletons()[0].GetValue())

	w.deliver(frames, a)
	assert.True(t, a.mirror.WasReset())
	assert.Zero(t, replica.Len[Pub](a.mirror))
	assert.Zero(t, replica.Len[Own](a.mirror))
	w.requireExact(a)

	season, _ := replica.GetSingleton[Season](a.mirror)
	assert.Equal(t, Season{N: 5}, season)

	// The next tick runs the Init systems: the same entity IDs come back as new entities.
	frames = w.step()
	w.deliver(frames, a)
	assert.False(t, a.mirror.WasReset())
	assert.Equal(t, 4, replica.Len[Pub](a.mirror))
	assert.Equal(t, 2, replica.Len[Own](a.mirror))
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
	require.ErrorIs(t, err, replica.ErrBuildPending)

	_, err = w.builder.Baseline(a.id)
	require.ErrorIs(t, err, replica.ErrBuildPending)

	frames, err := w.builder.Build(result)
	require.NoError(t, err)
	w.deliver(frames, a)

	// The same tick twice, and a tick out of order, are refused.
	_, err = w.builder.Build(result)
	require.ErrorIs(t, err, replica.ErrTickOrder)

	w.tick()

	_, err = w.builder.Build(w.tick())
	require.ErrorIs(t, err, replica.ErrTickOrder)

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
	assert.Equal(t, cardinal.TickNum(1), a.mirror.Tick())

	_, err := w.builder.Build(result)
	require.ErrorIs(t, err, replica.ErrTickOrder)
}

func TestSessionErrors(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	// An entity with no owner has the empty identity as its owner: a session that held it would
	// be sent every unowned Owner row.
	_, err := w.builder.Connect("", nil)
	require.ErrorIs(t, err, replica.ErrNoIdentity)

	_, err = w.builder.Baseline(12)
	require.ErrorIs(t, err, replica.ErrUnknownSession)
	require.ErrorIs(t, w.builder.Disconnect(12), replica.ErrUnknownSession)

	a := w.connect(alice, nil)
	assert.Equal(t, 1, w.builder.Sessions())
	require.NoError(t, w.builder.Disconnect(a.id))
	require.ErrorIs(t, w.builder.Disconnect(a.id), replica.ErrUnknownSession)
	assert.Zero(t, w.builder.Sessions())
}

func TestEditsOutsideATickNeedAResync(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	// Before anyone connects the shard can be set up freely: the first Connect reads it whole.
	extra, err := w.shard.Spawn(alice, Pub{N: 1}, Slow{X: 3}, Own{Mark: ownMark(alice), N: 3})
	require.NoError(t, err)

	a := w.connect(alice, nil)
	w.requireExact(a)

	// With a session connected an edit outside a tick is invisible to Build.
	require.NoError(t, cardinal.Set(w.shard, extra, Pub{N: 2}))
	w.builder.Resync()
	w.baseline(a)
	w.requireExact(a)
	assert.Equal(t, w.shard.TickNum(), w.builder.Tick())
}

func TestSharedBytesAreNotCopied(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	a, b, c := w.connect(alice, nil), w.connect(bob, nil), w.connect("p:c", nil)

	frames := w.step(w.do(alice,
		Op{Kind: opSetPub, Entity: freeRoot, N: 1}, Op{Kind: opSetOwn, Entity: aliceRoot, N: 1}))
	require.Len(t, frames, 3)

	// Bob and the third session have nothing of their own this tick: each frame is the one shared
	// message, the same memory.
	pb, pc := frames[1].Parts(), frames[2].Parts()
	require.NotEmpty(t, pb[0])
	assert.Same(t, &pb[0][0], &pc[0][0])
	assert.Empty(t, pb[1])
	assert.Empty(t, pb[2])

	// Alice has a reply and an Owner row: her frame is a head of her own, the shared body, and
	// her own fields. The body is still the shared memory.
	pa := frames[0].Parts()
	assert.True(t, bytes.HasSuffix(pb[0], pa[1]))
	assert.Same(t, &pb[0][len(pb[0])-1], &pa[1][len(pa[1])-1])
	assert.NotEmpty(t, pa[2])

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

	// Slow{} encodes to no bytes at all. Its row is still an element of the rows column, so the
	// three columns of the table stay the same length.
	frames := w.step(w.do(alice,
		Op{Kind: opSpawn, Who: string(alice), Out: 1},
		Op{Kind: opSetSlow, Reg: 1, N: 0},
		Op{Kind: opSpawn, Who: string(alice), Out: 2},
		Op{Kind: opSetSlow, Reg: 2, N: 4},
	))

	rows := upserted[Slow](w, w.tickFrame(frames, a))
	require.Len(t, rows, 2)
	assert.Contains(t, rows, cardinal.Entity(4<<32|1))
	assert.Equal(t, Slow{}, rows[cardinal.Entity(4<<32|1)])

	w.deliver(frames, a)
	w.requireExact(a)
}

func TestABaselineInParts(t *testing.T) {
	t.Parallel()

	w := newWorld(t, replica.WithBaselineBytes(40))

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

	mirror := replica.NewMirror(w.catalog)

	for i, part := range parts {
		var msg cardinalv2.ServerMessage
		require.NoError(t, proto.Unmarshal(part, &msg))
		require.NotNil(t, msg.GetBaseline())
		assert.Equal(t, uint64(3), msg.GetBaseline().GetTick())
		assert.Equal(t, i < len(parts)-1, msg.GetBaseline().GetMore(), "every part but the last says more follow")

		require.NoError(t, mirror.Apply(part))
	}

	w.requireExact(&client{id: id, identity: alice, mirror: mirror})
}

func TestBuilderNeedsTheShardsCatalog(t *testing.T) {
	t.Parallel()

	w := newWorld(t)

	other, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("other",
		cardinal.Component[struct{ N int64 }](cardinal.Public),
	))
	require.Error(t, err, "an unnamed type cannot be registered")
	assert.Nil(t, other)

	type Extra struct{ N int64 }

	other, err = cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("other",
		cardinal.Component[Extra](cardinal.Public),
	))
	require.NoError(t, err)

	_, err = replica.NewBuilder(other, w.catalog)
	require.ErrorIs(t, err, replica.ErrNotBound)
}
