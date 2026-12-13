package wire_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/internal/kitchen"
	"github.com/argus-labs/world-engine/pkg/world/internal/kitchen/pantry"
	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// Generic is a generic struct: the wire needs a concrete, named type.
type Generic[T any] struct {
	V T
}

type hidden struct {
	Shown int
	kept  int
}

// TestReflectMapsGoTypes pins the mapping from Go types to wire types, on the fixture that has a
// field of every kind. The lock is the one that is checked in, so this is also what `world gen`
// wrote for it.
func TestReflectMapsGoTypes(t *testing.T) {
	t.Parallel()

	shard, err := world.NewWithOptions(world.Options{}, kitchen.Module(), pantry.Module())
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	lock, err := wire.ParseLock(kitchen.WireLock())
	require.NoError(t, err)
	require.Empty(t, wire.Check(schema, lock), "the checked-in lock is the shard's")

	again, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)
	require.Equal(t, schema, again, "deriving a schema twice gives the same schema")

	want := map[string]string{
		// Scalars: what each Go type is in the lock. An integer of 32 bits or fewer travels as a
		// sint32 or uint32; the lock records the width of a narrower one.
		"kitchen.Scalars.B": "bool", "kitchen.Scalars.I": "sint64", "kitchen.Scalars.I8": "sint8",
		"kitchen.Scalars.I16": "sint16", "kitchen.Scalars.I32": "sint32", "kitchen.Scalars.I64": "sint64",
		"kitchen.Scalars.U": "uint64", "kitchen.Scalars.U8": "uint8", "kitchen.Scalars.U16": "uint16",
		"kitchen.Scalars.U32": "uint32", "kitchen.Scalars.U64": "uint64", "kitchen.Scalars.F32": "float",
		"kitchen.Scalars.F64": "double", "kitchen.Scalars.S": "string", "kitchen.Scalars.E": "entity",
		// Named scalars travel as what they are underneath.
		"kitchen.Scalars.Flag": "bool", "kitchen.Scalars.Score": "sint64", "kitchen.Scalars.Ratio": "float",
		"kitchen.Scalars.Heat": "double", "kitchen.Scalars.Label": "string", "kitchen.Scalars.Level": "uint8",
		"kitchen.Scalars.Tick": "uint64",
		// Structs by wire name: registered ones by the name they are registered under, others by
		// their Go package and type.
		"kitchen.Shapes.Vec": "kitchen.Vec", "kitchen.Shapes.Leaf": "kitchen.Leaf",
		"kitchen.Shapes.Jar": "pantry.Jar", "kitchen.Shapes.Shelf": "pantry.Shelf",
		// A registered type that is not a struct is its value, when held as a field.
		"kitchen.Shapes.Stock": "uint32", "kitchen.Shapes.Grid": "array<4,sint32>",
		// Bytes are lists and arrays of the unnamed byte type only.
		"kitchen.Shapes.Blob": "bytes", "kitchen.Shapes.Raw": "bytes<5>", "kitchen.Shapes.Hash": "bytes<8>",
		"kitchen.Shapes.Levels": "array<3,uint8>",
		// Collections, and collections of collections.
		"kitchen.Shapes.Ints": "list<sint32>", "kitchen.Shapes.Targets": "list<entity>",
		"kitchen.Shapes.Pairs": "list<array<2,float>>", "kitchen.Shapes.Deep": "list<list<list<string>>>",
		"kitchen.Shapes.Grids": "array<2,array<3,sint16>>", "kitchen.Shapes.Lists": "array<2,list<string>>",
		"kitchen.Shapes.ByID": "map<sint16,kitchen.Leaf>", "kitchen.Shapes.ByEnt": "map<entity,bool>",
		"kitchen.Shapes.OfMaps": "map<string,map<sint32,bool>>", "kitchen.Shapes.OfBlobs": "map<string,bytes>",
		// A registered type that is not a struct is a message with one field.
		"kitchen.Grid.Value": "array<4,sint32>", "kitchen.Heat.Value": "double", "pantry.Stock.Value": "uint32",
	}
	for path, wireType := range want {
		typeName, fieldName := wire.SplitName(path)

		typ, ok := schema.Type(typeName)
		require.True(t, ok, typeName)

		field, ok := typ.Field(fieldName)
		require.True(t, ok, path)
		assert.Equal(t, wireType, field.Type.String(), path)
	}

	kinds := map[string]wire.Kind{
		"kitchen.Scalars": wire.KindComponent, "kitchen.Round": wire.KindSingleton, "kitchen.Order": wire.KindCommand,
		"kitchen.Served": wire.KindEvent, "kitchen.Bell": wire.KindSignal, "kitchen.Vec": wire.KindStruct,
		"pantry.Shelf": wire.KindStruct, "pantry.Jar": wire.KindComponent,
		"kitchen.Ticket": wire.KindQueue, "kitchen.Parcel": wire.KindOutbox,
	}
	for name, kind := range kinds {
		typ, ok := schema.Type(name)
		require.True(t, ok, name)
		assert.Equal(t, kind, typ.Kind, name)
	}

	// A signal that never leaves a tick is not in the schema.
	_, ok := schema.Type("kitchen.Whisper")
	assert.False(t, ok)
}

// TestReflectRefuses: a type the wire cannot carry is an error that names the field, and never a
// schema with the field left out.
func TestReflectRefuses(t *testing.T) {
	t.Parallel()

	entry := func(name string, typ reflect.Type) []world.SchemaEntry {
		return []world.SchemaEntry{{Name: name, Kind: world.KindComponent, Type: typ}}
	}

	holding := func(field reflect.Type) reflect.Type {
		return reflect.StructOf([]reflect.StructField{{Name: "F", Type: field}})
	}

	cases := map[string]struct {
		entries []world.SchemaEntry
		says    string
	}{
		"unexported field": {
			entry("t.Hidden", reflect.TypeOf(hidden{Shown: 1, kept: 2})),
			"t.Hidden.kept is unexported",
		},
		"anonymous struct": {entry("t.T", holding(holding(typeOf[int]()))), "anonymous struct"},
		"generic struct":   {entry("t.T", holding(typeOf[Generic[int]]())), "generic type"},
		"generic type":     {entry("t.Generic", typeOf[Generic[int]]()), "generic type"},
		"pointer":          {entry("t.T", holding(typeOf[*int]())), "t.T.F is a ptr"},
		"slice":            {entry("t.T", holding(typeOf[[]int]())), "t.T.F is a slice"},
		"go map":           {entry("t.T", holding(typeOf[map[string]int]())), "t.T.F is a map"},
		"interface":        {entry("t.T", holding(typeOf[any]())), "t.T.F is a interface"},
		"func":             {entry("t.T", holding(typeOf[func()]())), "t.T.F is a func"},
		"chan":             {entry("t.T", holding(typeOf[chan int]())), "t.T.F is a chan"},
		"complex":          {entry("t.T", holding(typeOf[complex128]())), "t.T.F is a complex128"},
		"uintptr":          {entry("t.T", holding(typeOf[uintptr]())), "t.T.F is a uintptr"},
		"list of pointers": {entry("t.T", holding(typeOf[world.List[*int]]())), "t.T.F[] is a ptr"},
		"map of slices":    {entry("t.T", holding(typeOf[world.Map[string, []int]]())), "t.T.F[] is a slice"},
		"wire name":        {entry("no dots", typeOf[Pair]()), "wire name"},
		"no type":          {entry("t.T", nil), "no Go type"},
		"declared twice": {
			append(entry("t.Pair", typeOf[Pair]()), entry("t.Pair", typeOf[Leaf]())...), "declared twice",
		},
		"one type, two names": {
			append(entry("t.Pair", typeOf[Pair]()), entry("u.Pair", typeOf[Pair]())...), "declared as both",
		},
	}
	for name, tc := range cases {
		_, err := wire.Reflect(tc.entries)
		require.ErrorIs(t, err, wire.ErrSchema, name)
		require.ErrorContains(t, err, tc.says, name)
	}

	// What is not there to carry is left out without complaint: a blank field, an empty array.
	blank := reflect.StructOf([]reflect.StructField{
		{Name: "A", Type: typeOf[int32]()},
		{Name: "_", Type: typeOf[int32](), PkgPath: "t"},
		{Name: "Nothing", Type: typeOf[[0]func()]()},
		{Name: "B", Type: typeOf[int32]()},
	})

	schema, err := wire.Reflect(entry("t.Blank", blank))
	require.NoError(t, err)
	require.Len(t, schema.Types, 1)

	names := []string{}
	for _, f := range schema.Types[0].Fields {
		names = append(names, f.Name)
	}

	assert.Equal(t, "A B", strings.Join(names, " "))
}

func TestNestedStructNamespaces(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		path, pkg, want string
	}{
		{wire.CorePkgPath() + "/physics", "physics", "physics2d.Point"},
		{wire.CorePkgPath() + "/intershard", "intershard", "isc.Point"},
		{"example.org/game/physics", "physics", "physics.Point"},
		{"example.org/game/intershard", "intershard", "intershard.Point"},
	} {
		point := &wire.TypeDesc{Kind: reflect.Struct, PkgPath: tc.path, PkgName: tc.pkg, Name: "Point"}
		row := &wire.TypeDesc{
			Kind:   reflect.Struct,
			Name:   "Row",
			Fields: []wire.FieldDesc{{Name: "Point", Exported: true, Type: point}},
		}
		schema, err := wire.Build([]wire.Decl{{Name: "game.Row", Kind: wire.KindComponent, Type: row}})
		require.NoError(t, err)

		_, ok := schema.Type(tc.want)
		assert.True(t, ok, tc.path)
	}
}
