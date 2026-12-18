package intershard

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// parcel is a message one shard posts to another.
type parcel struct {
	N     uint64
	Nonce uint64
}

type parcelGame struct {
	out world.Outbox[parcel]
}

func (*parcelGame) Update(*world.Context) {}

// parcelCatalog returns the catalog of a shard that posts parcels, with the schema entry of parcel.
func parcelCatalog(t *testing.T) (*wire.Catalog, *world.SchemaEntry) {
	t.Helper()

	shard, err := world.New(func(reg *world.Registry) world.Game {
		return &parcelGame{out: world.NewOutbox[parcel](reg, "post.parcel")}
	})
	require.NoError(t, err)

	catalog, err := wire.ReflectCatalog(shard.Schema())
	require.NoError(t, err)
	require.NoError(t, shard.BindCodecs(catalog.Codecs()))

	entries := shard.Schema()
	for i := range entries {
		if entries[i].Type == reflect.TypeFor[parcel]() {
			return catalog, &entries[i]
		}
	}

	require.FailNow(t, "the shard has no parcel")

	return nil, nil
}

func TestEnvelopeRoundTrip(t *testing.T) {
	t.Parallel()

	catalog, entry := parcelCatalog(t)
	bound, ok := catalog.ByType(entry.Type)
	require.True(t, ok)

	hash := catalog.SchemaHash()

	for _, body := range []parcel{{N: 7, Nonce: 99}, {}} {
		payload := bound.Codec.Append(nil, unsafe.Pointer(&body))
		msg := world.OutboxMessage{
			ID:      world.OutboxID{Epoch: 2, Tick: 12, Seq: 3},
			To:      "world.west",
			Entry:   entry,
			Payload: payload,
		}

		data := appendEnvelope(nil, "world.east", 1<<63+5, &msg, 4, hash[:])

		env, err := DecodeEnvelope(data)
		require.NoError(t, err)

		require.Equal(t, world.Address("world.east"), env.From)
		require.Equal(t, world.Address("world.west"), env.To)
		require.False(t, env.Live)
		require.Equal(t, uint64(1<<63+5), env.History)
		require.Equal(t, world.OutboxID{Epoch: 2, Tick: 12, Seq: 3}, env.ID)
		require.Equal(t, "post.parcel", env.Type)
		require.Equal(t, uint32(4), env.Epoch)
		require.Equal(t, hash[:], env.Schema)
		require.Equal(t, "world.east/9223372036854775813/2/12/3", env.BrokerID())

		var back parcel
		require.NoError(t, bound.Codec.Decode(env.Body, unsafe.Pointer(&back)))
		require.Equal(t, body, back, "a body of zeros travels as no bytes and comes back as zeros")
	}
}

func TestLiveEnvelopeRoundTrip(t *testing.T) {
	t.Parallel()

	catalog, entry := parcelCatalog(t)
	bound, ok := catalog.ByType(entry.Type)
	require.True(t, ok)

	hash := catalog.SchemaHash()

	for _, body := range []parcel{{N: 11, Nonce: 42}, {}} {
		payload := bound.Codec.Append(nil, unsafe.Pointer(&body))
		msg := world.LiveMessage{
			To:      "world.west",
			Entry:   entry,
			Payload: payload,
		}

		data := appendLiveEnvelope(nil, "world.east", &msg, 4, hash[:])

		env, err := DecodeEnvelope(data)
		require.NoError(t, err)

		require.Equal(t, world.Address("world.east"), env.From)
		require.Equal(t, world.Address("world.west"), env.To)
		require.True(t, env.Live)
		require.Zero(t, env.History)
		require.Equal(t, world.OutboxID{}, env.ID)
		require.Equal(t, "post.parcel", env.Type)
		require.Equal(t, uint32(4), env.Epoch)
		require.Equal(t, hash[:], env.Schema)
		require.Empty(t, env.BrokerID())

		var back parcel
		require.NoError(t, bound.Codec.Decode(env.Body, unsafe.Pointer(&back)))
		require.Equal(t, body, back)
	}
}

func TestEnvelopeRefuses(t *testing.T) {
	t.Parallel()

	field := func(b []byte, from, typ string, tick uint64) []byte {
		b = wire.AppendString(b, envFrom, from)
		b = wire.AppendString(b, envType, typ)

		return wire.AppendUint(b, envTick, tick)
	}

	liveField := func(from, typ string) []byte {
		b := wire.AppendString(nil, envFrom, from)
		b = wire.AppendString(b, envType, typ)

		return wire.AppendBool(b, envLive, true)
	}

	_, err := DecodeEnvelope(field(nil, "a.b", "m.T", 1))
	require.NoError(t, err)

	_, err = DecodeEnvelope(liveField("a.b", "m.T"))
	require.NoError(t, err)

	// A field from a later version of the envelope is passed over.
	_, err = DecodeEnvelope(wire.AppendString(field(nil, "a.b", "m.T", 1), 40, "later"))
	require.NoError(t, err)

	for name, data := range map[string][]byte{
		"empty":             nil,
		"no sender":         field(nil, "", "m.T", 1),
		"no type":           field(nil, "a.b", "", 1),
		"no tick":           field(nil, "a.b", "m.T", 0),
		"cut short":         field(nil, "a.b", "m.T", 1)[:4],
		"not UTF-8":         field(nil, "a.b", "m.\xff", 1),
		"live with history": wire.AppendFixed64(liveField("a.b", "m.T"), envHistory, uint64(7)),
		"live with epoch":   wire.AppendUint(liveField("a.b", "m.T"), envStreamEpoch, uint64(1)),
		"live with tick":    wire.AppendUint(liveField("a.b", "m.T"), envTick, uint64(1)),
		"live with seq":     wire.AppendUint(liveField("a.b", "m.T"), envSeq, uint32(1)),
	} {
		_, err := DecodeEnvelope(data)
		require.ErrorIs(t, err, ErrEnvelope, name)
	}
}

// FuzzDecodeEnvelope checks that no bytes make the decoder panic, and that what it accepts
// satisfies the durable or live invariants.
func FuzzDecodeEnvelope(f *testing.F) {
	whole := wire.AppendString(wire.AppendString(nil, envFrom, "a.b"), envType, "m.T")

	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0xff})
	f.Add(wire.AppendUint(whole, envTick, uint64(3)))
	f.Add(wire.AppendBool(whole, envLive, true))
	f.Add(bytes.Repeat([]byte{0x3a, 0x02}, 600))

	f.Fuzz(func(t *testing.T, data []byte) {
		env, err := DecodeEnvelope(data)
		if err != nil {
			require.ErrorIs(t, err, ErrEnvelope)

			return
		}

		require.NotEmpty(t, env.From)
		require.NotEmpty(t, env.Type)

		if env.Live {
			require.Zero(t, env.History)
			require.Equal(t, world.OutboxID{}, env.ID)
			require.Empty(t, env.BrokerID())
		} else {
			require.NotZero(t, env.ID.Tick)
			require.NotEmpty(t, env.BrokerID())
		}
	})
}

func TestAddresses(t *testing.T) {
	t.Parallel()

	to, err := parseAddress("example.gameplay-usw1_3")
	require.NoError(t, err)

	require.Equal(t, "ISC_example_gameplay-usw1_3", to.stream)
	require.Equal(t, "ISC_DEAD_example_gameplay-usw1_3", to.deadStream)
	require.Equal(t, "example.gameplay-usw1_3.inbox.example.platform", inboxSubject(to, "example.platform"))
	require.Equal(t, "example.gameplay-usw1_3.inbox.>", inboxSubject(to, ">"))
	require.Equal(t, "example.gameplay-usw1_3.live.example.platform", liveSubject(to, "example.platform"))
	require.Equal(t, "example.gameplay-usw1_3.live.>", liveSubject(to, ">"))
	require.Equal(t, "example.gameplay-usw1_3.dead.example.platform", deadSubject(to, "example.platform"))

	from, ok := senderOf(to, "example.gameplay-usw1_3.inbox.example.platform")
	require.True(t, ok)
	require.Equal(t, world.Address("example.platform"), from)

	liveFrom, ok := liveSenderOf(to, "example.gameplay-usw1_3.live.example.platform")
	require.True(t, ok)
	require.Equal(t, world.Address("example.platform"), liveFrom)

	for _, subject := range []string{
		"example.gameplay-usw1_3.inbox.", "example.gameplay-usw1_3.inbox", "example.other.inbox.example.platform",
		"example.gameplay-usw1_3.dead.example.platform", "example.gameplay-usw1_3.live.example.platform",
	} {
		_, found := senderOf(to, subject)
		require.False(t, found, subject)
	}

	for _, subject := range []string{
		"example.gameplay-usw1_3.live.", "example.gameplay-usw1_3.live", "example.other.live.example.platform",
		"example.gameplay-usw1_3.inbox.example.platform",
	} {
		_, found := liveSenderOf(to, subject)
		require.False(t, found, subject)
	}

	// What internal/micro allows in an address, and nothing a subject or a stream name cannot hold.
	for _, bad := range []world.Address{
		"", "example", "example.", ".shard", "a.b.c", "Example.shard", "exa mple.shard", "example.sh*rd", "example.>",
		"exa_mple.shard",
	} {
		_, err := parseAddress(bad)
		require.ErrorIs(t, err, ErrAddress, string(bad))
	}
}

func TestMarkAndOwedKeys(t *testing.T) {
	t.Parallel()

	key := markKey{sender: "world.east", history: 18446744073709551615}
	require.Equal(t, "world.east/18446744073709551615", key.String())

	back, ok := parseMarkKey(key.String())
	require.True(t, ok)
	require.Equal(t, key, back)

	// A sender too long for the key's room on the stack.
	long := markKey{sender: string(bytes.Repeat([]byte("a"), 200)) + ".b", history: 7}

	back, ok = parseMarkKey(long.String())
	require.True(t, ok)
	require.Equal(t, long, back)

	for _, bad := range []string{"", "world.east", "/7", "world.east/", "world.east/x", "world.east/-1"} {
		_, found := parseMarkKey(bad)
		require.False(t, found, bad)
	}

	id := world.OutboxID{Epoch: 3, Tick: 42, Seq: 7}
	text := owedKey(key, id)
	require.Equal(t, "world.east/18446744073709551615/3/42/7", text)

	gotKey, gotID, ok := parseOwedKey(text)
	require.True(t, ok)
	require.Equal(t, key, gotKey)
	require.Equal(t, id, gotID)

	for _, bad := range []string{
		"", "world.east/1/2/3", "world.east/x/1/2/3", "world.east/1/x/2/3", "world.east/1/1/x/3", "world.east/1/1/2/x",
	} {
		_, _, found := parseOwedKey(bad)
		require.False(t, found, bad)
	}
}

func TestDeadFromAndTruncateHeader(t *testing.T) {
	t.Parallel()

	to, err := parseAddress("example.west")
	require.NoError(t, err)

	require.Equal(t, "example.east", deadFrom(to, "example.west.inbox.example.east"))
	require.Equal(t, "unknown", deadFrom(to, "example.west.inbox."))
	require.Equal(t, "unknown", deadFrom(to, "example.other.inbox.example.east"))
	require.Equal(t, "unknown", deadFrom(to, "example.west.inbox.bad..sender"))
	require.Equal(t, "unknown", deadFrom(to, "example.west.inbox.bad.*"))
	require.Equal(t, "unknown", deadFrom(to, "example.west.inbox.bad.>"))
	require.Equal(t, "unknown", deadFrom(to, "example.west.inbox.bad sender"))

	// Multi-byte UTF-8 truncation must land on a rune boundary.
	text := strings.Repeat("é", 20) // 40 bytes (2 bytes per rune)
	trimmed := truncateHeader(text, 7)
	require.Len(t, trimmed, 6)
	require.True(t, utf8.ValidString(trimmed))
	require.Equal(t, "abc", truncateHeader("abc", 10))
}

func TestCarryResetAndGiveBackRestoresVerdict(t *testing.T) {
	t.Parallel()

	l := &Link{
		pending: make(map[markKey]world.OutboxID),
		queue:   make(chan *delivery, 4),
	}

	d1 := &delivery{verdict: verdictTake, inputs: 2}
	d2 := &delivery{
		verdict: verdictRepeat, priorVerdict: verdictTake, owed: true, owedTick: 9, dead: DeadPanicked, detail: "owed",
	}
	d3 := &delivery{verdict: verdictMark}

	l.batch.items = []*delivery{d1, d2}
	l.carry = []*delivery{d3}
	l.giveBack()

	require.Equal(t, 0, l.carryHead)
	require.Equal(t, []*delivery{d1, d2, d3}, l.carry)
	require.Equal(t, 0, d1.inputs)
	require.Equal(t, verdictTake, d2.verdict)
	require.Equal(t, verdict(0), d2.priorVerdict)
	require.False(t, d2.owed)
	require.Zero(t, d2.owedTick)
	require.Empty(t, d2.dead)
	require.Empty(t, d2.detail)

	// Popping all items resets carry to len 0 while preserving its backing capacity.
	capBefore := cap(l.carry)
	require.Same(t, d1, l.next())
	require.Same(t, d2, l.next())
	require.Same(t, d3, l.next())
	require.Nil(t, l.next())
	require.Equal(t, 0, l.carryHead)
	require.Empty(t, l.carry)
	require.Equal(t, capBefore, cap(l.carry))
}

func TestGiveBackDoesNotUnburyReturnedDelivery(t *testing.T) {
	t.Parallel()

	l := &Link{
		pending:  map[markKey]world.OutboxID{},
		marks:    map[markKey]world.OutboxID{},
		markTick: map[markKey]world.TickNum{},
		owed:     map[owedID]Debt{},
		queue:    make(chan *delivery, 4),
	}
	l.opts.MaxInboundPerTick = 8

	key := markKey{sender: "world.east", history: 7}
	id := world.OutboxID{Epoch: 1, Tick: 5, Seq: 1}

	// An earlier tick raised the mark and recorded the dead letter as owed.
	l.marks[key] = id
	l.markTick[key] = 9
	l.owed[owedID{key: key, id: id}] = Debt{Tick: 9, Reason: string(DeadPanicked)}

	// A repeat copy arrives with verdictTake (examined before the mark committed).
	d := &delivery{verdict: verdictTake, key: key, id: id, signal: &Arrived{}, body: &struct{}{}}
	l.queue <- d

	out, ids := l.admitDeliveries(nil)
	require.Empty(t, out)
	require.Empty(t, ids)
	require.Equal(t, verdictRepeat, d.verdict)
	require.True(t, d.owed)

	// That tick commits, Durable hands d to the acknowledger, and after publishing the owed dead
	// letter the acknowledger returns d as verdictBuried.
	l.settle(10, nil)
	l.returned.push(d)
	l.carry = l.returned.take(l.carry)

	out, _ = l.admitDeliveries(nil)
	require.Len(t, out, 1, "Buried signal should be admitted")
	require.True(t, out[0].Durable)
	require.Equal(t, verdictBuried, d.verdict)

	// If the tick carrying the Buried signal halts, giveBack must keep verdictBuried rather than
	// restoring the stale priorVerdict from the earlier committed tick.
	l.giveBack()
	require.Equal(t, verdictBuried, d.verdict)

	again, _ := l.admitDeliveries(nil)

	require.Equal(t, verdictBuried, d.verdict)
	require.Len(t, again, 1, "Buried signal must be offered again on retry")

	// Also verify direct returned.push clears any stale priorVerdict even if settle was bypassed.
	d2 := &delivery{
		verdict: verdictRepeat, priorVerdict: verdictTake, owed: true,
		key: key, id: id, signal: &Arrived{}, body: &struct{}{},
	}
	l.returned.push(d2)
	l.carry = l.returned.take(l.carry)
	l.batch = admitted{}

	out, _ = l.admitDeliveries(nil)
	require.Len(t, out, 1)
	l.giveBack()
	require.Equal(t, verdictBuried, d2.verdict)

	out, _ = l.admitDeliveries(nil)
	require.Len(t, out, 1)
}
