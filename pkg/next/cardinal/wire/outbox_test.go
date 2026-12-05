package wire_test

import (
	"encoding/hex"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/internal/kitchen"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/internal/kitchen/pantry"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

func newKitchen(t testing.TB) *cardinal.Shard {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, kitchen.Module(), pantry.Module())
	require.NoError(t, err)

	return shard
}

// kitchenStep is one tick of a kitchen: the messages the host acknowledges and the bells it
// rings. The cook posts one parcel for every bell.
type kitchenStep struct {
	acks  []cardinal.OutboxID
	rings []uint8
}

func kitchenBell(rings uint8) kitchen.Bell {
	return kitchen.Bell{Rings: rings, At: kitchen.Vec{X: float64(rings) / 4, Y: -1}}
}

func (s kitchenStep) input() cardinal.TickInput {
	var in cardinal.TickInput

	for _, id := range s.acks {
		in.Inputs = append(in.Inputs, cardinal.Input{Sender: cardinal.HostIdentity, Body: cardinal.OutboxAck{ID: id}})
	}

	for _, rings := range s.rings {
		in.Inputs = append(in.Inputs, cardinal.Input{Sender: cardinal.HostIdentity, Body: kitchenBell(rings)})
	}

	return in
}

// kitchenOutcome is what one tick of a kitchen did to its outbox, which a shard fed the same
// inputs must do too, whatever it was restored from.
type kitchenOutcome struct {
	digest uint64
	posted []cardinal.Posted[kitchen.Parcel]
	acked  []cardinal.OutboxID
	held   []cardinal.Posted[kitchen.Parcel]
}

func (s kitchenStep) run(t testing.TB, shard *cardinal.Shard) kitchenOutcome {
	t.Helper()

	res, err := shard.Tick(s.input())
	require.NoError(t, err)

	for _, reply := range res.Replies {
		require.Equal(t, cardinal.CodeOK, reply.Code)
	}

	return kitchenOutcome{
		digest: res.Digest,
		posted: cardinal.PostedOf[kitchen.Parcel](res.Changes),
		acked:  append([]cardinal.OutboxID(nil), res.Changes.OutboxAcked...),
		held:   cardinal.OutboxOf[kitchen.Parcel](shard),
	}
}

func obID(tick cardinal.TickNum, seq uint32) cardinal.OutboxID {
	return cardinal.OutboxID{Tick: tick, Seq: seq}
}

func parcelIDs(parcels []cardinal.Posted[kitchen.Parcel]) []cardinal.OutboxID {
	ids := make([]cardinal.OutboxID, len(parcels))
	for i, parcel := range parcels {
		ids[i] = parcel.ID
	}

	return ids
}

// kitchenScript is ten ticks that post and acknowledge in every way that matters to a snapshot:
// several messages in one tick, a tick with none, an empty message to the empty address, an
// acknowledgement that leaves a gap in the middle of a tick's messages, acknowledgements of a
// message already gone, of one never posted and of one posted in the same tick, and an outbox that
// runs empty and fills again.
func kitchenScript() []kitchenStep {
	return []kitchenStep{
		{rings: []uint8{1, 2}},
		{},
		{rings: []uint8{0}, acks: []cardinal.OutboxID{obID(1, 0)}},
		{rings: []uint8{3, 4, 5}, acks: []cardinal.OutboxID{obID(1, 0), obID(9, 9)}},
		{acks: []cardinal.OutboxID{obID(4, 1)}},
		{rings: []uint8{6}, acks: []cardinal.OutboxID{obID(6, 0)}},
		{acks: []cardinal.OutboxID{obID(6, 0), obID(1, 1), obID(3, 0)}},
		{rings: []uint8{7, 8}},
		{acks: []cardinal.OutboxID{obID(4, 0), obID(4, 2), obID(8, 0), obID(8, 1)}},
		{rings: []uint8{9}},
	}
}

// sameParcelsf compares two lists of posted parcels: IDs, destinations and bodies, the bodies as
// the codec compares them, since a decoded List is not laid out as the one a system built.
func sameParcelsf(t *testing.T, fx *fixture, want, got []cardinal.Posted[kitchen.Parcel], format string, args ...any) {
	t.Helper()

	entry, ok := fx.generated.ByName("kitchen.Parcel")
	require.True(t, ok)

	require.Equalf(t, parcelIDs(want), parcelIDs(got), format, args...)

	for i := range want {
		require.Equalf(t, want[i].To, got[i].To, format, args...)
		require.Truef(t,
			entry.Codec.Equal(unsafe.Pointer(&want[i].Body), unsafe.Pointer(&got[i].Body)), format, args...)
	}
}

func sameOutcomef(t *testing.T, fx *fixture, want, got kitchenOutcome, format string, args ...any) {
	t.Helper()

	require.Equalf(t, want.digest, got.digest, format, args...)
	require.Equalf(t, want.acked, got.acked, format, args...)
	sameParcelsf(t, fx, want.posted, got.posted, format, args...)
	sameParcelsf(t, fx, want.held, got.held, format, args...)
}

// TestSnapshotRestoresTheOutbox: a shard snapshotted between any two ticks of a run that posts
// and acknowledges, and loaded into a new shard, goes on exactly as the shard that was never
// snapshotted: every later message gets the same ID, every acknowledgement removes the same
// message, and the digest is the same after every tick. It is so with the generated codecs and
// with the ones built from reflection, which write the same snapshot.
func TestSnapshotRestoresTheOutbox(t *testing.T) {
	t.Parallel()

	fx := kitchenFixture(t)
	script := kitchenScript()

	straight := newKitchen(t)
	want := make([]kitchenOutcome, len(script))

	for i, step := range script {
		want[i] = step.run(t, straight)
	}

	// The script does what its comment says.
	assert.Equal(t, []cardinal.OutboxID{obID(1, 0), obID(1, 1)}, parcelIDs(want[0].posted))
	assert.Equal(t, []cardinal.OutboxID{obID(1, 0)}, want[2].acked)
	assert.Empty(t, want[3].acked, "an acknowledgement of a message already gone, and of one never posted")
	assert.Equal(t, []cardinal.OutboxID{obID(4, 0), obID(4, 1), obID(4, 2)}, parcelIDs(want[3].posted))
	assert.Equal(t, []cardinal.OutboxID{obID(1, 1), obID(3, 0), obID(4, 0), obID(4, 2)}, parcelIDs(want[4].held))
	assert.Empty(t, want[5].acked, "an acknowledgement of a message of the same tick")
	assert.Equal(t, []cardinal.OutboxID{obID(1, 1), obID(3, 0), obID(6, 0)}, want[6].acked)
	assert.Empty(t, want[8].held)
	assert.Equal(t, []cardinal.OutboxID{obID(10, 0)}, parcelIDs(want[9].held))

	for cut := range len(script) + 1 {
		source := newKitchen(t)
		for i := range cut {
			sameOutcomef(t, fx, want[i], script[i].run(t, source), "a second shard, tick %d", i+1)
		}

		encoded, err := wire.EncodeState(fx.generated, source.View())
		require.NoError(t, err)

		viaReflection, err := wire.EncodeState(fx.catalog, source.View())
		require.NoError(t, err)
		sameBytesf(t, encoded, viaReflection, "after %d ticks: reflection and generated code", cut)

		for _, catalog := range []*wire.Catalog{fx.generated, fx.catalog} {
			snapshot, err := wire.DecodeState(catalog, encoded)
			require.NoError(t, err)

			restored := newKitchen(t)
			require.NoError(t, restored.Load(snapshot))
			require.Equal(t, source.Digest(), restored.Digest(), "restored after %d ticks", cut)
			require.Equal(t, restored.Digest(), restored.RecomputeDigest())
			sameParcelsf(t, fx, cardinal.OutboxOf[kitchen.Parcel](source), cardinal.OutboxOf[kitchen.Parcel](restored),
				"restored after %d ticks", cut)

			again, err := wire.EncodeState(catalog, restored.View())
			require.NoError(t, err)
			sameBytesf(t, encoded, again, "restored after %d ticks: the restored state", cut)

			for i := cut; i < len(script); i++ {
				sameOutcomef(t, fx, want[i], script[i].run(t, restored), "restored after %d ticks, tick %d", cut, i+1)
			}

			require.Equal(t, straight.Digest(), restored.Digest())
		}
	}
}

// kitchenSnapshot returns a kitchen that has run the first ticks of the script, with a ticket in
// its queue and a row in a table, and its snapshot as protobuf-go reads it. After six ticks the
// outbox holds five messages: 1/1, 3/0, 4/0, 4/2 and 6/0.
func kitchenSnapshot(t *testing.T, fx *fixture, ticks int) (*cardinal.Shard, []byte, *cardinalv2.Snapshot) {
	t.Helper()

	shard := newKitchen(t)

	_, err := shard.Spawn("p:alice", kitchen.Empty{})
	require.NoError(t, err)
	require.NoError(t, cardinal.PushQueue(shard, kitchen.Ticket{Dish: "soup", Due: 3}))

	for _, step := range kitchenScript()[:ticks] {
		step.run(t, shard)
	}

	encoded, err := wire.EncodeState(fx.generated, shard.View())
	require.NoError(t, err)

	var msg cardinalv2.Snapshot

	require.NoError(t, proto.Unmarshal(encoded, &msg))

	return shard, encoded, &msg
}

// TestSnapshotOutboxIsAQueueWithIDs pins how a snapshot holds an outbox: in the section the
// queues are in, in type-ID order with them, as the message bodies plus three columns with one
// entry per message. A queue has no such columns, and an outbox that holds nothing is not written.
func TestSnapshotOutboxIsAQueueWithIDs(t *testing.T) {
	t.Parallel()

	fx := kitchenFixture(t)
	shard, encoded, msg := kitchenSnapshot(t, fx, 6)

	require.Empty(t, msg.ProtoReflect().GetUnknown())

	again, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	require.NoError(t, err)
	sameBytesf(t, encoded, again, "protobuf-go writes the snapshot differently")

	tickets, ok := fx.generated.ByName("kitchen.Ticket")
	require.True(t, ok)
	require.Equal(t, wire.KindQueue, tickets.Kind)

	parcels, ok := fx.generated.ByName("kitchen.Parcel")
	require.True(t, ok)
	require.Equal(t, wire.KindOutbox, parcels.Kind)
	require.Less(t, tickets.ID, parcels.ID)

	require.Len(t, msg.GetQueues(), 2)
	queue, outbox := msg.GetQueues()[0], msg.GetQueues()[1]

	assert.Equal(t, tickets.ID, queue.GetTypeId())
	assert.Len(t, queue.GetItems(), 1)
	assert.Empty(t, queue.GetPostTicks())
	assert.Empty(t, queue.GetPostSeqs())
	assert.Empty(t, queue.GetAddresses())

	assert.Equal(t, parcels.ID, outbox.GetTypeId())
	assert.Equal(t, []uint64{1, 3, 4, 4, 6}, outbox.GetPostTicks())
	assert.Equal(t, []uint32{1, 0, 0, 2, 0}, outbox.GetPostSeqs())
	assert.Equal(t, []string{"kitchen.table-2", "", "kitchen.table-0", "kitchen.table-2", "kitchen.table-0"},
		outbox.GetAddresses())

	view, ok := shard.View().OutboxByName("kitchen.Parcel")
	require.True(t, ok)
	require.Len(t, outbox.GetItems(), view.Len())

	for i, item := range outbox.GetItems() {
		assert.Equal(t, parcels.Codec.Append(nil, view.Message(i).Body), item, "message %d", i)
	}

	assert.Empty(t, outbox.GetItems()[1], "the empty parcel is an empty message")

	// Three ticks later every message is acknowledged, and the snapshot holds the queue alone.
	_, _, msg = kitchenSnapshot(t, fx, 9)
	require.Len(t, msg.GetQueues(), 1)
	assert.Equal(t, tickets.ID, msg.GetQueues()[0].GetTypeId())
}

// TestSnapshotRejectsMalformedOutbox: a snapshot whose outbox is not one gives an error from
// DecodeState when the bytes cannot describe an outbox, and from Load, which then leaves the
// shard as it was, when they describe one no shard could hold.
func TestSnapshotRejectsMalformedOutbox(t *testing.T) {
	t.Parallel()

	fx := kitchenFixture(t)
	source, _, good := kitchenSnapshot(t, fx, 6)

	const (
		queueAt, outboxAt = 0, 1
		noSuchType        = 9999
	)

	require.Len(t, good.GetQueues(), 2)
	require.Len(t, good.GetQueues()[outboxAt].GetItems(), 5)
	require.NotEmpty(t, good.GetTables())

	mutate := func(change func(queue, outbox *cardinalv2.QueueState, msg *cardinalv2.Snapshot)) []byte {
		msg, ok := proto.Clone(good).(*cardinalv2.Snapshot)
		require.True(t, ok)
		change(msg.GetQueues()[queueAt], msg.GetQueues()[outboxAt], msg)

		out, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
		require.NoError(t, err)

		return out
	}

	decodeErrors := map[string][]byte{
		"outbox without message IDs": mutate(func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.PostTicks, o.PostSeqs, o.Addresses = nil, nil, nil
		}),
		"short tick column": mutate(func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.PostTicks = o.GetPostTicks()[1:]
		}),
		"short sequence column": mutate(func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.PostSeqs = o.GetPostSeqs()[1:]
		}),
		"short address column": mutate(func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.Addresses = o.GetAddresses()[1:]
		}),
		"more message IDs than messages": mutate(func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.Items = o.GetItems()[1:]
		}),
		"queue with message IDs": mutate(func(q, _ *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			q.PostTicks, q.PostSeqs, q.Addresses = []uint64{1}, []uint32{0}, []string{"kitchen.table-0"}
		}),
		"outbox under a queue's type ID": mutate(func(q, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.TypeId = q.GetTypeId()
		}),
		"queue under an outbox's type ID": mutate(func(q, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			q.TypeId = o.GetTypeId()
		}),
		"outbox of an unknown type": mutate(func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.TypeId = noSuchType
		}),
		"outbox with a table's ID": mutate(func(_, o *cardinalv2.QueueState, m *cardinalv2.Snapshot) {
			o.TypeId = m.GetTables()[0].GetTypeId()
		}),
		"table with an outbox's ID": mutate(func(_, o *cardinalv2.QueueState, m *cardinalv2.Snapshot) {
			m.Tables[0].TypeId = o.GetTypeId()
		}),
	}
	for name, input := range decodeErrors {
		for _, catalog := range []*wire.Catalog{fx.generated, fx.catalog} {
			_, err := wire.DecodeState(catalog, input)
			require.ErrorIs(t, err, wire.ErrSnapshot, name)
		}
	}

	type loadError struct {
		input []byte
		want  error
		says  string
	}

	loadErrors := map[string]loadError{
		"message from tick zero": {input: mutate(func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.PostTicks[0] = 0
		}), want: cardinal.ErrInvalidState, says: "message 0/1"},
		"message from a tick after the snapshot's": {input: mutate(
			func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) { o.PostTicks[4] = 7 },
		), want: cardinal.ErrInvalidState, says: "message 7/0"},
		"messages out of order": {input: mutate(func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.PostTicks[0], o.PostTicks[1] = o.GetPostTicks()[1], o.GetPostTicks()[0]
		}), want: cardinal.ErrInvalidState, says: "after message"},
		"one message ID twice": {input: mutate(func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.PostSeqs[3] = o.GetPostSeqs()[2]
		}), want: cardinal.ErrInvalidState, says: "message 4/0 after message 4/0"},
		"message that is not protobuf": {input: mutate(func(_, o *cardinalv2.QueueState, _ *cardinalv2.Snapshot) {
			o.Items[1] = []byte{0xff}
		}), want: wire.ErrSnapshot, says: "outbox kitchen.Parcel, message 1 (3/0)"},
	}

	// The shard a bad snapshot is offered to holds messages of its own, which it must keep.
	target, _, _ := kitchenSnapshot(t, fx, 4)
	before, held := target.Digest(), cardinal.OutboxOf[kitchen.Parcel](target)

	for name, c := range loadErrors {
		snapshot, err := wire.DecodeState(fx.generated, c.input)
		require.NoError(t, err, name)

		err = target.Load(snapshot)
		require.ErrorIs(t, err, c.want, name)
		require.ErrorContains(t, err, c.says, name)
		assert.NotContains(t, err.Error(), "panicked", name)
		assert.Equal(t, before, target.Digest(), "%s: a failed Load must leave the shard unchanged", name)
		assert.Equal(t, before, target.RecomputeDigest(), name)
		sameParcelsf(t, fx, held, cardinal.OutboxOf[kitchen.Parcel](target), "%s", name)
	}

	// An outbox written in two pieces is one outbox, in order.
	pieces := mutate(func(_, o *cardinalv2.QueueState, m *cardinalv2.Snapshot) {
		m.Queues = append(m.Queues, &cardinalv2.QueueState{
			TypeId:    o.GetTypeId(),
			Items:     o.GetItems()[2:],
			PostTicks: o.GetPostTicks()[2:],
			PostSeqs:  o.GetPostSeqs()[2:],
			Addresses: o.GetAddresses()[2:],
		})
		o.Items, o.PostTicks, o.PostSeqs, o.Addresses = o.GetItems()[:2], o.GetPostTicks()[:2], o.GetPostSeqs()[:2],
			o.GetAddresses()[:2]
	})

	snapshot, err := wire.DecodeState(fx.generated, pieces)
	require.NoError(t, err)
	require.NoError(t, target.Load(snapshot))
	assert.Equal(t, source.Digest(), target.Digest())
	sameParcelsf(
		t,
		fx,
		cardinal.OutboxOf[kitchen.Parcel](source),
		cardinal.OutboxOf[kitchen.Parcel](target),
		"in pieces",
	)

	// A piece without IDs among pieces that have them is damage like any other.
	_, err = wire.DecodeState(fx.generated, mutate(func(_, o *cardinalv2.QueueState, m *cardinalv2.Snapshot) {
		m.Queues = append(m.Queues, &cardinalv2.QueueState{TypeId: o.GetTypeId(), Items: o.GetItems()[:1]})
	}))
	require.ErrorIs(t, err, wire.ErrSnapshot)
	require.ErrorContains(t, err, "6 messages and the IDs of 5")
}

// TestHostEncodesAPostedMessage: what a ChangeSet says about a posted message is all a host
// needs to put it on the wire. The schema entry finds the type's codec in the catalog and the
// body pointer is what the codec encodes; the bytes are a message of the game's .proto file and
// decode to the parcel the cook posted.
func TestHostEncodesAPostedMessage(t *testing.T) {
	t.Parallel()

	fx := kitchenFixture(t)
	shard := newKitchen(t)
	rings := []uint8{3, 0, 8}

	res, err := shard.Tick(kitchenStep{rings: rings}.input())
	require.NoError(t, err)
	require.Len(t, res.Changes.Outbox, len(rings))

	for i, msg := range res.Changes.Outbox {
		entry, ok := fx.generated.ByType(msg.Entry.Type)
		require.True(t, ok)
		assert.Equal(t, wire.KindOutbox, entry.Kind)
		assert.Equal(t, msg.Entry.Name, entry.Name)
		assert.True(t, entry.Codec.Generated())

		encoded := entry.Codec.Append(nil, msg.Body)

		reflected, ok := fx.catalog.ByType(msg.Entry.Type)
		require.True(t, ok)
		sameBytesf(t, encoded, reflected.Codec.Append(nil, msg.Body), "message %d: reflection and generated code", i)
		fx.stockRoundTrip(t, entry.Name, encoded)

		to, want := kitchen.ParcelOf(kitchenBell(rings[i]))
		assert.Equal(t, to, msg.To)
		assert.Equal(t, obID(1, uint32(i)), msg.ID)

		var got kitchen.Parcel

		require.NoError(t, entry.Codec.Decode(encoded, unsafe.Pointer(&got)))
		assert.True(t, entry.Codec.Equal(unsafe.Pointer(&want), unsafe.Pointer(&got)), "message %d", i)
	}

	// The typed codec gives the same bytes.
	codec, err := wire.CodecFor[kitchen.Parcel](fx.generated)
	require.NoError(t, err)

	_, parcel := kitchen.ParcelOf(kitchenBell(3))
	assert.Equal(t, codec.Row().Append(nil, res.Changes.Outbox[0].Body), codec.Append(nil, &parcel))
}

// TestOutboxAckBytes pins the encoding of an acknowledgement, which a journal records among a
// tick's inputs: two varints, with zeros left out.
func TestOutboxAckBytes(t *testing.T) {
	t.Parallel()

	ack := cardinal.OutboxAck{ID: obID(300, 2)}

	encoded := wire.AppendOutboxAck(nil, ack)
	assert.Equal(t, "08ac021002", hex.EncodeToString(encoded))
	assert.Equal(t, "ff08ac021002", hex.EncodeToString(wire.AppendOutboxAck([]byte{0xff}, ack)), "it appends")

	for _, ack := range []cardinal.OutboxAck{
		ack, {}, {ID: obID(1, 0)}, {ID: obID(0, 7)}, {ID: obID(1<<64-1, 1<<32-1)},
	} {
		decoded, err := wire.DecodeOutboxAck(wire.AppendOutboxAck(nil, ack))
		require.NoError(t, err)
		assert.Equal(t, ack, decoded)
	}

	assert.Empty(t, wire.AppendOutboxAck(nil, cardinal.OutboxAck{}))
	assert.Equal(t, "0801", hex.EncodeToString(wire.AppendOutboxAck(nil, cardinal.OutboxAck{ID: obID(1, 0)})))

	// Fields in another order, and a field a later version added, read the same.
	decoded, err := wire.DecodeOutboxAck([]byte{0x10, 0x02, 0x18, 0x09, 0x08, 0xac, 0x02})
	require.NoError(t, err)
	assert.Equal(t, ack, decoded)

	for name, bad := range map[string][]byte{
		"not protobuf":                {0xff},
		"cut short":                   encoded[:2],
		"a sequence number too large": {0x10, 0x80, 0x80, 0x80, 0x80, 0x10},
		"a tick that is not a varint": {0x0a, 0x01, 0x05},
	} {
		_, err := wire.DecodeOutboxAck(bad)
		require.ErrorIs(t, err, wire.ErrMalformed, name)
	}
}

// The types of a small game that posts, at two points in its history: see gameV1 in boot_test.go.
// The two versions' types have different Go names here, so the second lock is told of the rename.

type mailRing struct {
	To cardinal.Address
}

type mailLetterV1 struct {
	Text string
}

type mailFlyer struct {
	Copies uint32
}

type mailPosterV1 struct {
	Rings   cardinal.Recv[mailRing]
	Letters cardinal.Post[mailLetterV1]
	Flyers  cardinal.Post[mailFlyer]
}

func (s mailPosterV1) Run(tick cardinal.Tick) {
	for ring := range s.Rings.All() {
		s.Letters.To(ring.To, mailLetterV1{Text: "dear " + string(ring.To)})
		s.Flyers.To(ring.To, mailFlyer{Copies: uint32(tick.Number)})
	}
}

type mailLetterV2 struct {
	Urgent bool
	Text   string
}

type mailReceipt struct {
	Paid int64
}

type mailPosterV2 struct {
	Rings    cardinal.Recv[mailRing]
	Letters  cardinal.Post[mailLetterV2]
	Receipts cardinal.Post[mailReceipt]
}

func (s mailPosterV2) Run(cardinal.Tick) {
	for ring := range s.Rings.All() {
		s.Receipts.To(ring.To, mailReceipt{Paid: 5})
		s.Letters.To(ring.To, mailLetterV2{Urgent: true, Text: "again " + string(ring.To)})
	}
}

// TestSnapshotOutboxAcrossSchemaChanges: a snapshot written by an earlier version of a shard
// that posts loads under the lock updated from it. A message type that gained a field keeps its
// messages, with their IDs and destinations and the new field zero; an outbox added since is
// empty; and an outbox removed since is dropped with the messages it held, as a removed queue is.
func TestSnapshotOutboxAcrossSchemaChanges(t *testing.T) {
	t.Parallel()

	ring := func(shard *cardinal.Shard, to cardinal.Address) cardinal.TickResult {
		res, err := shard.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
			{Sender: cardinal.HostIdentity, Body: mailRing{To: to}},
		}})
		require.NoError(t, err)

		return res
	}

	v1, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("mail",
		cardinal.Outbox[mailLetterV1](),
		cardinal.Outbox[mailFlyer](),
		cardinal.Signal[mailRing](cardinal.External),
		cardinal.System[mailPosterV1](),
	))
	require.NoError(t, err)

	ring(v1, "mail.north")
	ring(v1, "mail.south")
	require.Len(t, cardinal.OutboxOf[mailFlyer](v1), 2)

	lockV1, catalogV1 := bindShard(t, v1)

	old, err := wire.EncodeState(catalogV1, v1.View())
	require.NoError(t, err)

	v2, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("mail",
		cardinal.Outbox[mailReceipt](),
		cardinal.Outbox[mailLetterV2](),
		cardinal.Signal[mailRing](cardinal.External),
		cardinal.System[mailPosterV2](),
	))
	require.NoError(t, err)

	schemaV2, err := wire.Reflect(v2.Schema())
	require.NoError(t, err)

	lockV2, findings := lockV1.Update(schemaV2, wire.Rename{From: "mail.mailLetterV1", To: "mail.mailLetterV2"})
	require.True(t, wire.Breaking(findings), "removing an outbox is a breaking change")

	catalogV2, err := wire.Bind(v2.Schema(), lockV2)
	require.NoError(t, err)

	_, err = wire.DecodeState(catalogV2, old)
	require.ErrorIs(t, err, wire.ErrSchemaMismatch)

	snapshot, err := wire.DecodeStateFrom(catalogV2, old, lockV1)
	require.NoError(t, err)
	require.NoError(t, v2.Load(snapshot))
	require.Equal(t, v2.Digest(), v2.RecomputeDigest())

	assert.Equal(t, []cardinal.Posted[mailLetterV2]{
		{ID: obID(1, 0), To: "mail.north", Body: mailLetterV2{Text: "dear mail.north"}},
		{ID: obID(2, 0), To: "mail.south", Body: mailLetterV2{Text: "dear mail.south"}},
	}, cardinal.OutboxOf[mailLetterV2](v2))
	assert.Empty(t, cardinal.OutboxOf[mailReceipt](v2))

	// The loaded shard posts on from the tick the snapshot was taken at, and its messages can be
	// acknowledged under the IDs the earlier version gave them.
	res := ring(v2, "mail.east")
	assert.Equal(t, []cardinal.Posted[mailReceipt]{{ID: obID(3, 0), To: "mail.east", Body: mailReceipt{Paid: 5}}},
		cardinal.PostedOf[mailReceipt](res.Changes))
	assert.Equal(t, []cardinal.OutboxID{obID(3, 1)}, parcelIDsOf(cardinal.PostedOf[mailLetterV2](res.Changes)))

	res, err = v2.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: cardinal.HostIdentity, Body: cardinal.OutboxAck{ID: obID(1, 0)}},
		{Sender: cardinal.HostIdentity, Body: cardinal.OutboxAck{ID: obID(1, 1)}},
	}})
	require.NoError(t, err)
	assert.Equal(t, []cardinal.OutboxID{obID(1, 0)}, res.Changes.OutboxAcked,
		"the flyer 1/1 went with its outbox: acknowledging it now does nothing")

	// The new version's own snapshot holds what it took over.
	newer, err := wire.EncodeState(catalogV2, v2.View())
	require.NoError(t, err)

	snapshot, err = wire.DecodeState(catalogV2, newer)
	require.NoError(t, err)

	fresh, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("mail",
		cardinal.Outbox[mailReceipt](),
		cardinal.Outbox[mailLetterV2](),
		cardinal.Signal[mailRing](cardinal.External),
		cardinal.System[mailPosterV2](),
	))
	require.NoError(t, err)
	require.NoError(t, fresh.Load(snapshot))
	assert.Equal(t, v2.Digest(), fresh.Digest())
	assert.Equal(t, cardinal.OutboxOf[mailLetterV2](v2), cardinal.OutboxOf[mailLetterV2](fresh))
}

func parcelIDsOf[T any](posted []cardinal.Posted[T]) []cardinal.OutboxID {
	ids := make([]cardinal.OutboxID, len(posted))
	for i, p := range posted {
		ids[i] = p.ID
	}

	return ids
}

// TestLoadOutboxNeedsItsOwnCatalog: a snapshot decoded with a catalog in which a type is a queue
// does not load into a shard in which that type is an outbox.
func TestLoadOutboxNeedsItsOwnCatalog(t *testing.T) {
	t.Parallel()

	queued, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("mail",
		cardinal.Queue[mailFlyer](),
		cardinal.System[mailQueuer](),
	))
	require.NoError(t, err)
	require.NoError(t, cardinal.PushQueue(queued, mailFlyer{Copies: 3}))

	_, catalog := bindShard(t, queued)

	encoded, err := wire.EncodeState(catalog, queued.View())
	require.NoError(t, err)

	snapshot, err := wire.DecodeState(catalog, encoded)
	require.NoError(t, err)

	posting, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("mail",
		cardinal.Outbox[mailFlyer](),
		cardinal.Outbox[mailLetterV1](),
		cardinal.Signal[mailRing](cardinal.External),
		cardinal.System[mailPosterV1](),
	))
	require.NoError(t, err)

	before := posting.Digest()

	require.ErrorIs(t, posting.Load(snapshot), wire.ErrNotBound)
	assert.Equal(t, before, posting.Digest())

	// Nor does that catalog encode the shard's state: the type it has as a queue is the first
	// thing it is asked about as an outbox.
	_, err = wire.EncodeState(catalog, posting.View())
	require.ErrorIs(t, err, wire.ErrNotBound)
	require.ErrorContains(t, err, "outbox mail.mailFlyer")
}

type mailQueuer struct {
	Flyers cardinal.Drain[mailFlyer]
}

func (mailQueuer) Run(cardinal.Tick) {}
