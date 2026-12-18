package wire_test

import (
	"bytes"
	"maps"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/tests/testutil"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/fixed"
	"github.com/argus-labs/world-engine/world/wire"
)

// Inventory holds maps everywhere a map can be: in a field, in a struct that may be left out, in
// an array, in slice elements and map values, and as a map's value.
type (
	Bag struct {
		Counts map[string]int
		Tags   []string
	}
	Inventory struct {
		Gold   int
		Items  map[world.Entity]int
		Bag    Bag
		Slots  [2]Bag
		Bags   []Bag
		ByName map[string]Bag
		Nested map[int]map[string]bool
		Lists  []map[uint8]string
	}
)

// TestDecodeAllocatesMaps: an empty map is not written, so a decoder that met none must still
// leave every map allocated, at every depth: a game writes into decoded state after a restore,
// and a nil map would panic.
func TestDecodeAllocatesMaps(t *testing.T) {
	t.Parallel()

	catalog := reflectCatalog(t,
		tableOf[Inventory]("inv.Inventory", world.Public),
		varOf[map[string]Bag]("inv.Index", world.Private),
	)

	for name, value := range map[string]Inventory{
		"zero": {},
		"nil maps everywhere": {
			Gold: 7, Bags: []Bag{{}, {Tags: []string{"a"}}}, ByName: map[string]Bag{"empty": {}},
			Nested: map[int]map[string]bool{1: nil, 2: {}}, Lists: []map[uint8]string{nil, {}},
		},
		"empty maps everywhere": {
			Items: map[world.Entity]int{}, Bag: Bag{Counts: map[string]int{}},
			Slots: [2]Bag{{Counts: map[string]int{}}, {Counts: map[string]int{}}},
		},
	} {
		encoded := encode(t, catalog, value)
		decoded := decode[Inventory](t, catalog, encoded)
		requireNoNilMaps(t, reflect.ValueOf(decoded), name)

		decoded.Items[1] = 1
		decoded.Bag.Counts["x"] = 1
		decoded.Slots[1].Counts["y"] = 1

		for _, bag := range decoded.Bags {
			bag.Counts["z"] = 1
		}
	}

	index := decode[map[string]Bag](t, catalog, nil)
	require.NotNil(t, index)
	index["k"] = Bag{}

	// A map entry with no value field holds the zero value, with its maps allocated.
	inventory, ok := catalog.Lock().Type("inv.Inventory")
	require.True(t, ok)
	byName, ok := inventory.Field("ByName")
	require.True(t, ok)

	entry := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "bare")
	bare := protowire.AppendBytes(protowire.AppendTag(nil, protowire.Number(byName.Number), protowire.BytesType), entry)

	decoded := decode[Inventory](t, catalog, bare)
	require.Contains(t, decoded.ByName, "bare")
	requireNoNilMaps(t, reflect.ValueOf(decoded), "bare entry")

	// Decoding replaces what was there.
	dirty := Inventory{Gold: 3, Items: map[world.Entity]int{9: 9}}
	codec, err := wire.CodecFor[Inventory](catalog)
	require.NoError(t, err)
	require.NoError(t, codec.Decode(nil, &dirty))
	assert.Zero(t, dirty.Gold)
	assert.Empty(t, dirty.Items)
	assert.NotNil(t, dirty.Items)
}

// Keyed holds a map of every key kind.
type Keyed struct {
	Ints     map[int]bool
	Small    map[int8]bool
	Uints    map[uint64]bool
	Strings  map[string]bool
	Labels   map[Label]bool
	Entities map[world.Entity]bool
	Fixed    map[fixed.Fixed]bool
}

// TestMapEncodingIsCanonical: a map's entries are written in ascending key order, integers by
// value and strings by their bytes, so equal maps encode to equal bytes however they were built.
// Byte comparison at commit and snapshot hashes depend on it.
func TestMapEncodingIsCanonical(t *testing.T) {
	t.Parallel()

	catalog := reflectCatalog(t, tableOf[Keyed]("keys.Keyed", world.Public))
	r := testutil.NewRand(t)

	value := Keyed{
		Ints: map[int]bool{
			math.MinInt64: true,
			-300:          true,
			-1:            true,
			0:             true,
			1:             true,
			64:            true,
			math.MaxInt64: true,
		},
		Small:   map[int8]bool{-128: true, -2: true, 3: true, 127: true},
		Uints:   map[uint64]bool{0: true, 1: true, 200: true, 1 << 40: true, math.MaxUint64: true},
		Strings: map[string]bool{"": true, "B": true, "a": true, "aa": true, "é": true, "\x00": true},
		Labels:  map[Label]bool{"z": true, "y": true},
		Entities: map[world.Entity]bool{
			world.EntityFromSlot(1, 1): true,
			world.EntityFromSlot(0, 9): true,
			1 << 63:                    true,
		},
		Fixed: map[fixed.Fixed]bool{ //nolint:exhaustive // a few keys, not every constant
			fixed.FromInt(-5):     true,
			fixed.FromRatio(1, 2): true,
			0:                     true,
			fixed.FromInt(3):      true,
		},
	}
	want := encode(t, catalog, value)

	for range 50 {
		var shuffled Keyed

		shuffledValue := reflect.ValueOf(&shuffled).Elem()
		for i := range shuffledValue.NumField() {
			shuffledValue.Field(i).Set(shuffleMap(r, reflect.ValueOf(value).Field(i)))
		}

		sameBytesf(t, want, encode(t, catalog, shuffled), "a map built in another order")
	}

	// The keys on the wire are in the order SortedKeys gives, which is what generated encoders use.
	lock := catalog.Lock()
	keyed, _ := lock.Type("keys.Keyed")
	got := entryKeys(t, want)

	ints, _ := keyed.Field("Ints")
	assert.Equal(t, wire.SortedKeys(value.Ints), decodeKeys(got[ints.Number], func(b []byte) int {
		v, _ := protowire.ConsumeVarint(b)
		return int(protowire.DecodeZigZag(v))
	}))

	uints, _ := keyed.Field("Uints")
	assert.Equal(t, wire.SortedKeys(value.Uints), decodeKeys(got[uints.Number], func(b []byte) uint64 {
		v, _ := protowire.ConsumeVarint(b)
		return v
	}))

	strs, _ := keyed.Field("Strings")
	assert.Equal(t, wire.SortedKeys(value.Strings), decodeKeys(got[strs.Number], func(b []byte) string {
		v, _ := protowire.ConsumeBytes(b)
		return string(v)
	}))

	entities, _ := keyed.Field("Entities")
	assert.Equal(t, wire.SortedKeys(value.Entities), decodeKeys(got[entities.Number], func(b []byte) world.Entity {
		v, _ := protowire.ConsumeFixed64(b)
		return world.Entity(v)
	}))

	fixeds, _ := keyed.Field("Fixed")
	assert.Equal(t, wire.SortedKeys(value.Fixed), decodeKeys(got[fixeds.Number], func(b []byte) fixed.Fixed {
		v, _ := protowire.ConsumeFixed64(b)
		return fixed.Fixed(v)
	}))

	assert.True(t, slices.IsSorted(wire.SortedKeys(value.Ints)))
	assert.Equal(t, []string{"", "\x00", "B", "a", "aa", "é"}, wire.SortedKeys(value.Strings))
}

// shuffleMap copies the map m by inserting its keys in a random order.
func shuffleMap(r *rand.Rand, m reflect.Value) reflect.Value {
	keys := m.MapKeys()
	r.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })

	out := reflect.MakeMap(m.Type())
	for _, k := range keys {
		out.SetMapIndex(k, m.MapIndex(k))
	}

	return out
}

// entryKeys returns, for each field number of the encoded message b, the raw key of each map
// entry in the order they were written: the bytes after the key's tag.
func entryKeys(t *testing.T, b []byte) map[uint32][][]byte {
	t.Helper()

	out := map[uint32][][]byte{}

	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		require.Positive(t, n)
		b = b[n:]

		require.Equal(t, protowire.BytesType, typ)

		entry, n := protowire.ConsumeBytes(b)
		require.Positive(t, n)
		b = b[n:]

		keyNum, _, n := protowire.ConsumeTag(entry)
		require.Equal(t, protowire.Number(1), keyNum, "the key comes first")

		out[uint32(num)] = append(out[uint32(num)], entry[n:])
	}

	return out
}

func decodeKeys[K any](raw [][]byte, read func([]byte) K) []K {
	out := make([]K, 0, len(raw))
	for _, b := range raw {
		out = append(out, read(b))
	}

	return out
}

// Ledger is a replicated row that holds a map, to see the catalog's codecs at work in a world.
type Ledger struct {
	Owner    string
	Balances map[string]int
}

// Paid is the event a ledger's payment emits.
type Paid Ledger

type ledgerGame struct {
	ledgers world.Table[Ledger]
	paid    world.Event[Paid]
	entity  world.Entity
}

func (g *ledgerGame) Update(ctx *world.Context) {
	switch ctx.Tick {
	case 1:
		g.entity = ctx.Entities.Spawn(world.HostIdentity)
		g.ledgers.Set(g.entity, Ledger{Owner: "alice", Balances: map[string]int{"gold": 1}})
	case 2:
		// A write through the map a read returned: no Set, no dirty flag.
		ledger, _ := g.ledgers.Get(g.entity)
		ledger.Balances["gold"] = 2
		g.paid.Broadcast(ctx, Paid(ledger))
	}
}

// TestCatalogCodecsBindIntoAWorld: the catalog's codecs are world.Codecs. Bound to a world, they
// encode its events, and a replicated row whose map was written through an alias is seen to
// change because the world compares rows by these encodings.
func TestCatalogCodecsBindIntoAWorld(t *testing.T) {
	t.Parallel()

	game := &ledgerGame{}
	w, err := world.New(world.MakeFactory(func(reg *world.Registry) *ledgerGame {
		game.ledgers = world.NewTable[Ledger](reg, "bank.Ledger", world.Public)
		game.paid = world.NewEvent[Paid](reg, "bank.Paid")

		return game
	}))
	require.NoError(t, err)

	catalog, err := wire.ReflectCatalog(w.Schema())
	require.NoError(t, err)
	require.NoError(t, w.BindCodecs(catalog.Codecs()))

	for _, entry := range w.Schema() {
		catalogEntry, ok := catalog.ByName(entry.Name)
		require.True(t, ok)
		assert.Same(t, catalogEntry.Codec, entry.Codec(), entry.Name)
		assert.Equal(t, entry.Kind, world.Kind(catalogEntry.Kind))
	}

	_, err = w.Tick()
	require.NoError(t, err)

	result, err := w.Tick()
	require.NoError(t, err)

	require.Len(t, result.Changes.Tables, 1)
	require.Len(t, result.Changes.Tables[0].Updated, 1, "the aliased write is seen")

	require.Len(t, result.Changes.Events, 1)
	event := result.Changes.Events[0]
	assert.Nil(t, event.Value, "a bound codec encodes the event")

	paid := decode[Paid](t, catalog, event.Payload)
	assert.Equal(t, Paid{Owner: "alice", Balances: map[string]int{"gold": 2}}, paid)
	assert.True(t, bytes.Equal(encode(t, catalog, paid), event.Payload))
	assert.Equal(t, []string{"gold"}, slices.Collect(maps.Keys(paid.Balances)))
}
