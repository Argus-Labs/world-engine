package isc

import (
	"bytes"
	"reflect"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// parcel is a message one shard posts to another.
type parcel struct {
	N     uint64
	Nonce uint64
}

// parcelCatalog returns the catalog of a shard that posts parcels, with the schema entry of parcel.
func parcelCatalog(t *testing.T) (*wire.Catalog, *cardinal.SchemaEntry) {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("post", cardinal.Outbox[parcel]()))
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	catalog, err := wire.Bind(shard.Schema(), wire.NewLock(schema))
	require.NoError(t, err)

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
		msg := cardinal.OutboxMessage{
			ID: cardinal.OutboxID{Tick: 12, Seq: 3}, To: "world.west", Entry: entry, Body: unsafe.Pointer(&body),
		}

		data := appendEnvelope(nil, "world.east", 1<<63+5, &msg, bound.Codec, 4, hash[:])

		env, err := DecodeEnvelope(data)
		require.NoError(t, err)

		require.Equal(t, cardinal.Address("world.east"), env.From)
		require.Equal(t, cardinal.Address("world.west"), env.To)
		require.Equal(t, uint64(1<<63+5), env.History)
		require.Equal(t, cardinal.OutboxID{Tick: 12, Seq: 3}, env.ID)
		require.Equal(t, "post.parcel", env.Type)
		require.Equal(t, uint32(4), env.Epoch)
		require.Equal(t, hash[:], env.Schema)
		require.Equal(t, "world.east/9223372036854775813/12/3", env.BrokerID())

		var back parcel
		require.NoError(t, bound.Codec.Decode(env.Body, unsafe.Pointer(&back)))
		require.Equal(t, body, back, "a body of zeros travels as no bytes and comes back as zeros")
	}
}

func TestEnvelopeRefuses(t *testing.T) {
	t.Parallel()

	field := func(b []byte, from, typ string, tick uint64) []byte {
		b = wire.AppendString(b, envFrom, from)
		b = wire.AppendString(b, envType, typ)

		return wire.AppendUint(b, envTick, tick)
	}

	_, err := DecodeEnvelope(field(nil, "a.b", "m.T", 1))
	require.NoError(t, err)

	// A field from a later version of the envelope is passed over.
	_, err = DecodeEnvelope(wire.AppendString(field(nil, "a.b", "m.T", 1), 40, "later"))
	require.NoError(t, err)

	for name, data := range map[string][]byte{
		"empty":     nil,
		"no sender": field(nil, "", "m.T", 1),
		"no type":   field(nil, "a.b", "", 1),
		"no tick":   field(nil, "a.b", "m.T", 0),
		"cut short": field(nil, "a.b", "m.T", 1)[:4],
		"not UTF-8": field(nil, "a.b", "m.\xff", 1),
	} {
		_, err := DecodeEnvelope(data)
		require.ErrorIs(t, err, ErrEnvelope, name)
	}
}

// FuzzDecodeEnvelope checks that no bytes make the decoder panic, and that what it accepts
// names a sender, a type and a tick.
func FuzzDecodeEnvelope(f *testing.F) {
	whole := wire.AppendString(wire.AppendString(nil, envFrom, "a.b"), envType, "m.T")

	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0xff})
	f.Add(wire.AppendUint(whole, envTick, uint64(3)))
	f.Add(bytes.Repeat([]byte{0x3a, 0x02}, 600))

	f.Fuzz(func(t *testing.T, data []byte) {
		env, err := DecodeEnvelope(data)
		if err != nil {
			require.ErrorIs(t, err, ErrEnvelope)

			return
		}

		require.NotEmpty(t, env.From)
		require.NotEmpty(t, env.Type)
		require.NotZero(t, env.ID.Tick)
		require.NotEmpty(t, env.BrokerID())
	})
}

func TestAddresses(t *testing.T) {
	t.Parallel()

	to, err := parseAddress("rampage.gameplay-usw1_3")
	require.NoError(t, err)

	require.Equal(t, "ISC_rampage_gameplay-usw1_3", to.stream)
	require.Equal(t, "ISC_DEAD_rampage_gameplay-usw1_3", to.deadStream)
	require.Equal(t, "rampage.gameplay-usw1_3.inbox.rampage.platform", inboxSubject(to, "rampage.platform"))
	require.Equal(t, "rampage.gameplay-usw1_3.inbox.>", inboxSubject(to, ">"))
	require.Equal(t, "rampage.gameplay-usw1_3.dead.rampage.platform", deadSubject(to, "rampage.platform"))

	from, ok := senderOf(to, "rampage.gameplay-usw1_3.inbox.rampage.platform")
	require.True(t, ok)
	require.Equal(t, cardinal.Address("rampage.platform"), from)

	for _, subject := range []string{
		"rampage.gameplay-usw1_3.inbox.", "rampage.gameplay-usw1_3.inbox", "rampage.other.inbox.rampage.platform",
		"rampage.gameplay-usw1_3.dead.rampage.platform",
	} {
		_, found := senderOf(to, subject)
		require.False(t, found, subject)
	}

	// What pkg/micro allows in an address, and nothing a subject or a stream name cannot hold.
	for _, bad := range []cardinal.Address{
		"", "rampage", "rampage.", ".shard", "a.b.c", "Rampage.shard", "ram page.shard", "rampage.sh*rd", "rampage.>",
		"ram_page.shard",
	} {
		_, err := parseAddress(bad)
		require.ErrorIs(t, err, ErrAddress, string(bad))
	}
}

func TestMarkKeys(t *testing.T) {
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
}
