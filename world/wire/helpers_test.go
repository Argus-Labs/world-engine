package wire_test

import (
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// The helpers below build schema entries as world.World.Schema lists them, without a world: the
// wire layer reads nothing else of an entry.

func entryOf[T any](name string, kind world.Kind) world.SchemaEntry {
	return world.SchemaEntry{Name: name, Kind: kind, Type: reflect.TypeFor[T]()}
}

func tableOf[T any](name string, visibility world.Visibility) world.SchemaEntry {
	e := entryOf[T](name, world.KindTable)
	e.Visibility = visibility

	return e
}

func varOf[T any](name string, visibility world.Visibility) world.SchemaEntry {
	e := entryOf[T](name, world.KindVar)
	e.Visibility = visibility

	return e
}

func commandOf[T any](name string) world.SchemaEntry {
	return entryOf[T](name, world.KindCommand)
}

func eventOf[T any](name string) world.SchemaEntry {
	return entryOf[T](name, world.KindEvent)
}

// reflectSchema derives the schema of entries.
func reflectSchema(tb testing.TB, entries ...world.SchemaEntry) wire.Schema {
	tb.Helper()

	schema, err := wire.Reflect(entries)
	require.NoError(tb, err)

	return schema
}

// reflectCatalog binds entries to a first lock with reflection codecs.
func reflectCatalog(tb testing.TB, entries ...world.SchemaEntry) *wire.Catalog {
	tb.Helper()

	catalog, err := wire.ReflectCatalog(entries)
	require.NoError(tb, err)

	return catalog
}

// rowCodec returns the catalog's codec of the registered type T.
func rowCodec[T any](tb testing.TB, catalog *wire.Catalog) *wire.RowCodec {
	tb.Helper()

	entry, ok := catalog.ByType(reflect.TypeFor[T]())
	require.True(tb, ok, "%s is not registered", reflect.TypeFor[T]())

	return entry.Codec
}

// encode encodes v with the catalog's codec of T.
func encode[T any](tb testing.TB, catalog *wire.Catalog, v T) []byte {
	tb.Helper()

	codec, err := wire.CodecFor[T](catalog)
	require.NoError(tb, err)

	return codec.Append(nil, &v)
}

// decode decodes b with the catalog's codec of T.
func decode[T any](tb testing.TB, catalog *wire.Catalog, b []byte) T {
	tb.Helper()

	codec, err := wire.CodecFor[T](catalog)
	require.NoError(tb, err)

	var v T
	require.NoError(tb, codec.Decode(b, &v))

	return v
}

func pick[T any](r *rand.Rand, from []T) T {
	return from[r.IntN(len(from))]
}
