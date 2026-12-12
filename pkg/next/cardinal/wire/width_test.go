package wire_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// counterSchema is the schema of a shard whose one component, game.Counter, is public and holds a
// field N of the given Go type.
func counterSchema(t *testing.T, of reflect.Type) wire.Schema {
	t.Helper()

	return counterSchemaOf(t, of, cardinal.Public)
}

// counterSchemaOf is counterSchema with the component's visibility given.
func counterSchemaOf(t *testing.T, of reflect.Type, visibility cardinal.Visibility) wire.Schema {
	t.Helper()

	schema, err := wire.Reflect([]cardinal.SchemaEntry{{
		Name: "game.Counter", Kind: cardinal.KindComponent, Visibility: visibility,
		Type: reflect.StructOf([]reflect.StructField{{Name: "N", Type: of}}),
	}})
	require.NoError(t, err)

	return schema
}

// TestCheckSeesIntegerWidths: the wire carries every integer of 32 bits or fewer as a sint32 or a
// uint32, but a decoder refuses a value its Go type cannot hold. So the lock records the width.
// An integer made narrower is a breaking retype: the epoch goes up and the field takes a new
// number. On a private component the retype is as breaking, but no client receives the type, so
// the epoch stays. A change of sign, or to or from 64 bits, travels as another protobuf type and
// is a retype too, as is a list of bytes made a list of wider integers. An integer made wider
// within its sign, alone or in a collection, is compatible: every value written fits, so the
// field keeps its number and the epoch stays. Two integers of one width are one type, and the
// lock and its hash do not move.
func TestCheckSeesIntegerWidths(t *testing.T) {
	t.Parallel()

	var (
		i8, i16  = reflect.TypeFor[int8](), reflect.TypeFor[int16]()
		i32, i64 = reflect.TypeFor[int32](), reflect.TypeFor[int64]()
		u8, u16  = reflect.TypeFor[uint8](), reflect.TypeFor[uint16]()
		u32, u64 = reflect.TypeFor[uint32](), reflect.TypeFor[uint64]()
	)

	retyped := []struct {
		from, to reflect.Type
		was, now string
	}{
		// Narrower.
		{i32, i8, "sint32", "sint8"},
		{i32, i16, "sint32", "sint16"},
		{i16, i8, "sint16", "sint8"},
		{u32, u8, "uint32", "uint8"},
		{u32, u16, "uint32", "uint16"},
		{u16, u8, "uint16", "uint8"},
		{
			reflect.TypeFor[cardinal.List[int16]](),
			reflect.TypeFor[cardinal.List[int8]](),
			"list<sint16>",
			"list<sint8>",
		},
		// Another sign, or to or from 64 bits: another protobuf type, whatever the width.
		{i8, u16, "sint8", "uint16"},
		{u8, i32, "uint8", "sint32"},
		{i32, i64, "sint32", "sint64"},
		{u16, u64, "uint16", "uint64"},
		{i64, i32, "sint64", "sint32"},
		// A list of uint8 travels as bytes, not as a list of integers.
		{reflect.TypeFor[cardinal.List[uint8]](), reflect.TypeFor[cardinal.List[uint16]](), "bytes", "list<uint16>"},
	}
	for _, tc := range retyped {
		before := wire.NewLock(counterSchema(t, tc.from))
		schema := counterSchema(t, tc.to)

		findings := wire.Check(schema, before)
		require.Equal(t, []wire.Finding{{
			Change: wire.FieldRetyped, Type: "game.Counter", Field: "N", Was: tc.was, Now: tc.now, Breaking: true,
		}}, findings, "%s -> %s", tc.from, tc.to)

		after, _ := before.Update(schema)
		assert.Equal(t, before.Epoch+1, after.Epoch, "%s -> %s", tc.from, tc.to)
		assert.NotEqual(t, before.Hash(), after.Hash(), "%s -> %s", tc.from, tc.to)

		counter, ok := after.Type("game.Counter")
		require.True(t, ok)
		assert.Equal(t, []wire.Reserved{{Number: 1, Name: "N"}}, counter.Reserved, "%s -> %s", tc.from, tc.to)
		require.Len(t, counter.Fields, 1)
		assert.Equal(t, uint32(2), counter.Fields[0].Number, "%s -> %s", tc.from, tc.to)
		assert.Equal(t, tc.now, counter.Fields[0].Type.String())

		parsed, err := wire.ParseLock(string(after.Format()))
		require.NoError(t, err)
		assert.Equal(t, after, parsed, "the spelling survives the lock's text form")

		private := wire.NewLock(counterSchemaOf(t, tc.from, cardinal.Private))

		privateAfter, findings := private.Update(counterSchemaOf(t, tc.to, cardinal.Private))
		require.Equal(t, []wire.Finding{{
			Change: wire.FieldRetyped, Type: "game.Counter", Field: "N", Was: tc.was, Now: tc.now,
			Breaking: true, Private: true,
		}}, findings, "private %s -> %s", tc.from, tc.to)
		assert.Equal(t, private.Epoch, privateAfter.Epoch, "private %s -> %s", tc.from, tc.to)

		counter, ok = privateAfter.Type("game.Counter")
		require.True(t, ok)
		assert.Equal(t, []wire.Reserved{{Number: 1, Name: "N"}}, counter.Reserved, "private %s -> %s", tc.from, tc.to)
	}

	widened := []struct {
		from, to reflect.Type
		was, now string
	}{
		{i8, i32, "sint8", "sint32"},
		{i8, i16, "sint8", "sint16"},
		{i16, i32, "sint16", "sint32"},
		{u8, u32, "uint8", "uint32"},
		{u8, u16, "uint8", "uint16"},
		{u16, u32, "uint16", "uint32"},
		{reflect.TypeFor[score](), i32, "sint16", "sint32"},
		{
			reflect.TypeFor[cardinal.List[int8]](),
			reflect.TypeFor[cardinal.List[int16]](),
			"list<sint8>",
			"list<sint16>",
		},
		{reflect.TypeFor[[3]int8](), reflect.TypeFor[[3]int32](), "array<3,sint8>", "array<3,sint32>"},
		{
			reflect.TypeFor[cardinal.Map[uint8, string]](), reflect.TypeFor[cardinal.Map[uint16, string]](),
			"map<uint8,string>", "map<uint16,string>",
		},
	}
	for _, tc := range widened {
		before := wire.NewLock(counterSchema(t, tc.from))
		schema := counterSchema(t, tc.to)

		after, findings := before.Update(schema)
		require.Equal(t, []wire.Finding{{
			Change: wire.FieldWidened, Type: "game.Counter", Field: "N", Was: tc.was, Now: tc.now,
		}}, findings, "%s -> %s", tc.from, tc.to)
		assert.False(t, wire.Breaking(findings))
		assert.Equal(t, before.Epoch, after.Epoch, "%s -> %s", tc.from, tc.to)
		assert.NotEqual(t, before.Hash(), after.Hash(), "the lock pins the new width")
		assert.Empty(t, wire.Check(schema, after))

		counter, ok := after.Type("game.Counter")
		require.True(t, ok)
		assert.Empty(t, counter.Reserved, "%s -> %s", tc.from, tc.to)
		assert.Equal(t, []wire.Field{{Name: "N", Number: 1, Type: counter.Fields[0].Type}}, counter.Fields,
			"%s -> %s: the field keeps its number", tc.from, tc.to)
		assert.Equal(t, tc.now, counter.Fields[0].Type.String())

		require.NoError(t, after.DescendsFrom(before), "%s -> %s: a snapshot from before still loads", tc.from, tc.to)
		require.Error(t, before.DescendsFrom(after), "%s -> %s: and not the other way round", tc.from, tc.to)
	}

	unchanged := []struct {
		from, to reflect.Type
		spelling string
	}{
		{i32, i32, "sint32"},
		{u32, u32, "uint32"},
		{i8, i8, "sint8"},
		{u16, u16, "uint16"},
		{reflect.TypeFor[score](), i16, "sint16"},
		// Go's int and uint are 64 bits on every platform the engine runs on, amd64 and arm64.
		{reflect.TypeFor[int](), reflect.TypeFor[int64](), "sint64"},
		{reflect.TypeFor[uint](), reflect.TypeFor[uint64](), "uint64"},
	}
	for _, tc := range unchanged {
		before := wire.NewLock(counterSchema(t, tc.from))

		after, findings := before.Update(counterSchema(t, tc.to))
		require.Empty(t, findings, "%s -> %s", tc.from, tc.to)
		assert.Equal(t, string(before.Format()), string(after.Format()), "%s -> %s", tc.from, tc.to)
		assert.Equal(t, before.Hash(), after.Hash(), "%s -> %s", tc.from, tc.to)
		assert.Equal(t, "version 1\nepoch 1\n\npublic component game.Counter = 1 {\n  N "+tc.spelling+" = 1\n}\n",
			body(after), "%s -> %s", tc.from, tc.to)
	}

	// A lock that kept the number across a narrowing, which only an edit by hand makes, does not
	// descend from the lock before it: a snapshot written under that one is refused, rather than
	// read into an integer that cannot hold its values. (The edit drops the history, which would
	// no longer lead to what the lock pins: see TestParseLockRefusesAHistoryThatDoesNotLeadToIt.)
	wide := wire.NewLock(counterSchema(t, i32))
	narrow, err := wire.ParseLock(strings.Replace(body(wide), "N sint32 = 1", "N sint8 = 1", 1))
	require.NoError(t, err)
	require.ErrorContains(t, narrow.DescendsFrom(wide), "field 1 of game.Counter was N sint32 and is N sint8")
}

// score is a named integer: on the wire it is what it is underneath.
type score int16

// TestBootRefusesAChangedIntegerWidth: a binary whose integer field changed width does not start
// on its old lock, so a shard is never fed a snapshot under a lock that is not its own. Once
// `world gen` has updated the lock, a snapshot written before the change loads. A narrowed field
// has a new number and loads as zero: a value is never read into an integer that cannot hold it.
// A widened field keeps its number and its values, at the same epoch, also inside a struct.
func TestBootRefusesAChangedIntegerWidth(t *testing.T) {
	t.Parallel()

	t.Run("narrower", func(t *testing.T) {
		t.Parallel()

		var (
			written *wire.Lock
			data    []byte
		)

		{
			type Counter struct{ N int32 }

			written, data = counterSnapshot(t, Counter{N: 500})
		}

		type Counter struct{ N int8 }

		got := reloadCounter[Counter](t, written, data, "BREAKING: field retyped: game.Counter.N (sint32 -> sint8)")
		assert.Zero(t, got.N)
	})

	t.Run("wider", func(t *testing.T) {
		t.Parallel()

		var (
			written *wire.Lock
			data    []byte
		)

		{
			type Counter struct{ N uint8 }

			written, data = counterSnapshot(t, Counter{N: 200})
		}

		type Counter struct{ N uint32 }

		got := reloadCounter[Counter](t, written, data, "compatible: field widened: game.Counter.N (uint8 -> uint32)")
		assert.Equal(t, uint32(200), got.N)
	})

	t.Run("wider and signed", func(t *testing.T) {
		t.Parallel()

		var (
			written *wire.Lock
			data    []byte
		)

		{
			type Counter struct{ N cardinal.List[int8] }

			written, data = counterSnapshot(t, Counter{N: immutable.SliceOf[int8](-128, -1, 0, 127)})
		}

		type Counter struct{ N cardinal.List[int16] }

		got := reloadCounter[Counter](
			t,
			written,
			data,
			"compatible: field widened: game.Counter.N (list<sint8> -> list<sint16>)",
		)
		assert.Equal(t, []int16{-128, -1, 0, 127}, slices.Collect(got.N.Values()))
	})

	t.Run("wider inside a struct", func(t *testing.T) {
		t.Parallel()

		var (
			written *wire.Lock
			data    []byte
		)

		{
			type Hit struct{ Kind uint8 }

			type Counter struct {
				Last Hit
				Hits cardinal.List[Hit]
			}

			written, data = counterSnapshot(t, Counter{Last: Hit{Kind: 200}, Hits: immutable.SliceOf(Hit{7}, Hit{255})})
		}

		type Hit struct{ Kind uint16 }

		type Counter struct {
			Last Hit
			Hits cardinal.List[Hit]
		}

		got := reloadCounter[Counter](
			t,
			written,
			data,
			"compatible: field widened: wire_test.Hit.Kind (uint8 -> uint16)",
		)
		assert.Equal(t, Hit{Kind: 200}, got.Last)
		assert.Equal(t, []Hit{{7}, {255}}, slices.Collect(got.Hits.Values()))
	})
}

// counterSnapshot writes a snapshot of a shard whose one singleton, game.Counter, is public and
// is v, under the lock of its own types.
func counterSnapshot[T any](t *testing.T, v T) (*wire.Lock, []byte) {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{},
		cardinal.Module("game", cardinal.Singleton[T](cardinal.Public)))
	require.NoError(t, err)
	require.NoError(t, cardinal.SetSingleton(shard, v))

	lock, catalog := bindShard(t, shard)

	data, err := wire.EncodeState(catalog, shard.View())
	require.NoError(t, err)

	return lock, data
}

// reloadCounter boots a shard of T on the lock a snapshot was written under, which must fail with
// the finding given, then on that lock updated, and loads the snapshot. It returns the singleton.
// A breaking finding raises the epoch and a compatible one does not.
func reloadCounter[T any](t *testing.T, written *wire.Lock, data []byte, finding string) T {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{},
		cardinal.Module("game", cardinal.Singleton[T](cardinal.Public)))
	require.NoError(t, err)

	_, err = wire.Bind(shard.Schema(), written)
	require.ErrorIs(t, err, wire.ErrLockMismatch)
	require.ErrorContains(t, err, finding)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	lock, findings := written.Update(schema)

	wantEpoch := written.Epoch
	if strings.HasPrefix(finding, "BREAKING") {
		wantEpoch++
	}

	require.Equal(t, strings.HasPrefix(finding, "BREAKING"), wire.Breaking(findings))
	require.Equal(t, wantEpoch, lock.Epoch)

	catalog, err := wire.Bind(shard.Schema(), lock)
	require.NoError(t, err)
	require.NotEqual(t, written.Hash(), catalog.SchemaHash())

	snapshot, err := wire.DecodeStateFrom(catalog, data, written)
	require.NoError(t, err)
	require.NoError(t, shard.Load(snapshot))

	got, ok := cardinal.GetSingleton[T](shard)
	require.True(t, ok)

	return got
}
