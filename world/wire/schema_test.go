package wire_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/fixed"
	"github.com/argus-labs/world-engine/world/wire"
)

// The fixture types of the schema tests.
type (
	Stock uint32
	Heat  float64
	Level uint8

	Scalars struct {
		B     bool
		I     int
		I8    int8
		I16   int16
		I32   int32
		I64   int64
		U     uint
		U8    uint8
		U16   uint16
		U32   uint32
		U64   uint64
		F32   float32
		F64   float64
		S     string
		E     world.Entity
		X     fixed.Fixed
		Flag  Flag
		Score Score
		Ratio Ratio
		Heat  Heat
		Label Label
		Level Level
		Tick  world.TickNum
	}

	Vec struct{ X, Y float64 }

	Shapes struct {
		Vec     Vec
		Leaf    Leaf
		Stock   Stock
		Grid    Grid
		Blob    []byte
		Raw     [5]byte
		Levels  [3]Level
		Named   []Level
		Ints    []int32
		Targets []world.Entity
		Pairs   [][2]float32
		Deep    [][][]string
		Grids   [2][3]int16
		Lists   [2][]string
		Path    []Vec
		Corners [4]Vec
		ByID    map[int16]Leaf
		ByEnt   map[world.Entity]bool
		ByFixed map[fixed.Fixed]string
		OfMaps  map[string]map[int32]bool
		OfBlobs map[string][]byte
		Spots   map[string]Vec
	}
)

// TestReflectMapsGoTypes pins the mapping from Go types to wire types.
func TestReflectMapsGoTypes(t *testing.T) {
	t.Parallel()

	shard := []world.SchemaEntry{
		tableOf[Scalars]("kitchen.Scalars", world.Public),
		tableOf[Shapes]("kitchen.Shapes", world.Owner),
		tableOf[Leaf]("kitchen.Leaf", world.Private),
		varOf[Heat]("kitchen.Heat", world.Public),
		entryOf[Grid]("kitchen.Grid", world.KindTimers),
		entryOf[Stock]("pantry.Stock", world.KindOutbox),
		commandOf[Pair]("kitchen.Order"),
		entryOf[[]Vec]("kitchen.Route", world.KindInput),
		eventOf[map[string]Vec]("kitchen.Served"),
	}

	schema := reflectSchema(t, shard...)
	require.Equal(t, schema, reflectSchema(t, shard...), "deriving a schema twice gives the same schema")

	want := map[string]string{
		// Scalars: what each Go type is in the lock. An integer of 32 bits or fewer travels as a
		// sint32 or uint32; the lock records the width of a narrower one.
		"kitchen.Scalars.B": "bool", "kitchen.Scalars.I": "sint64", "kitchen.Scalars.I8": "sint8",
		"kitchen.Scalars.I16": "sint16", "kitchen.Scalars.I32": "sint32", "kitchen.Scalars.I64": "sint64",
		"kitchen.Scalars.U": "uint64", "kitchen.Scalars.U8": "uint8", "kitchen.Scalars.U16": "uint16",
		"kitchen.Scalars.U32": "uint32", "kitchen.Scalars.U64": "uint64", "kitchen.Scalars.F32": "float",
		"kitchen.Scalars.F64": "double", "kitchen.Scalars.S": "string", "kitchen.Scalars.E": "entity",
		"kitchen.Scalars.X": "fixed",
		// Named scalars travel as what they are underneath.
		"kitchen.Scalars.Flag": "bool", "kitchen.Scalars.Score": "sint64", "kitchen.Scalars.Ratio": "float",
		"kitchen.Scalars.Heat": "double", "kitchen.Scalars.Label": "string", "kitchen.Scalars.Level": "uint8",
		"kitchen.Scalars.Tick": "uint64",
		// A struct registered types hold is named by where it is held; a registered one keeps its
		// registered name.
		"kitchen.Shapes.Vec": "kitchen.Shapes.Vec", "kitchen.Shapes.Leaf": "kitchen.Leaf",
		"kitchen.Shapes.Path": "list<kitchen.Shapes.Path>", "kitchen.Shapes.Corners": "array<4,kitchen.Shapes.Corners>",
		"kitchen.Shapes.Spots": "map<string,kitchen.Shapes.Spots>",
		// A registered type that is not a struct is its value, when held as a field.
		"kitchen.Shapes.Stock": "uint32", "kitchen.Shapes.Grid": "array<3,sint32>",
		// Bytes are slices and arrays of the unnamed byte type only.
		"kitchen.Shapes.Blob": "bytes", "kitchen.Shapes.Raw": "bytes<5>", "kitchen.Shapes.Levels": "array<3,uint8>",
		"kitchen.Shapes.Named": "list<uint8>",
		// Collections, and collections of collections.
		"kitchen.Shapes.Ints": "list<sint32>", "kitchen.Shapes.Targets": "list<entity>",
		"kitchen.Shapes.Pairs": "list<array<2,float>>", "kitchen.Shapes.Deep": "list<list<list<string>>>",
		"kitchen.Shapes.Grids": "array<2,array<3,sint16>>", "kitchen.Shapes.Lists": "array<2,list<string>>",
		"kitchen.Shapes.ByID": "map<sint16,kitchen.Leaf>", "kitchen.Shapes.ByEnt": "map<entity,bool>",
		"kitchen.Shapes.ByFixed": "map<fixed,string>",
		"kitchen.Shapes.OfMaps":  "map<string,map<sint32,bool>>", "kitchen.Shapes.OfBlobs": "map<string,bytes>",
		// A registered type that is not a struct is a message with one field.
		"kitchen.Grid.Value": "array<3,sint32>", "kitchen.Heat.Value": "double", "pantry.Stock.Value": "uint32",
		"kitchen.Route.Value": "list<kitchen.Route.Value>", "kitchen.Served.Value": "map<string,kitchen.Served.Value>",
		// A struct that holds itself names the place it was first reached.
		"kitchen.Leaf.Kids": "list<kitchen.Leaf>", "kitchen.Leaf.ByID": "map<entity,kitchen.Leaf>",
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
		"kitchen.Scalars": wire.KindTable, "kitchen.Heat": wire.KindVar, "kitchen.Grid": wire.KindTimers,
		"pantry.Stock": wire.KindOutbox, "kitchen.Order": wire.KindCommand, "kitchen.Route": wire.KindInput,
		"kitchen.Served": wire.KindEvent, "kitchen.Shapes.Vec": wire.KindStruct, "kitchen.Route.Value": wire.KindStruct,
	}
	for name, kind := range kinds {
		typ, ok := schema.Type(name)
		require.True(t, ok, name)
		assert.Equal(t, kind, typ.Kind, name)
	}

	visibilities := map[string]wire.Visibility{
		"kitchen.Scalars": wire.VisibilityPublic, "kitchen.Shapes": wire.VisibilityOwner,
		"kitchen.Leaf": wire.VisibilityPrivate, "kitchen.Heat": wire.VisibilityPublic,
	}
	for name, visibility := range visibilities {
		typ, _ := schema.Type(name)
		assert.Equal(t, visibility, typ.Visibility, name)
	}

	// Every kind a world registers is spelled as the world spells it.
	for _, entry := range shard {
		typ, _ := schema.Type(entry.Name)
		assert.Equal(t, entry.Kind, world.Kind(typ.Kind), entry.Name)
	}

	// The descriptions name the Go type behind every struct message, for code generators.
	_, descs, err := wire.BuildDescs(declsOf(shard))
	require.NoError(t, err)
	assert.Equal(t, reflect.TypeFor[Vec](), descs["kitchen.Shapes.Vec"].Go)
	assert.Equal(t, reflect.TypeFor[Vec](), descs["kitchen.Shapes.Corners"].Go)
	assert.Equal(t, reflect.TypeFor[Leaf](), descs["kitchen.Leaf"].Go)
	assert.NotContains(t, descs, "kitchen.Heat")
}

// declsOf describes entries as Reflect does, through the exported building blocks.
func declsOf(entries []world.SchemaEntry) []wire.Decl {
	decls := make([]wire.Decl, 0, len(entries))
	seen := map[reflect.Type]*wire.TypeDesc{}

	var describe func(t reflect.Type) *wire.TypeDesc

	describe = func(t reflect.Type) *wire.TypeDesc {
		if d, ok := seen[t]; ok {
			return d
		}

		d := &wire.TypeDesc{Kind: t.Kind(), PkgPath: t.PkgPath(), Go: t}
		if d.PkgPath != "" {
			d.Name = t.Name()
		}

		seen[t] = d

		switch {
		case t == reflect.TypeFor[world.Entity]():
			d.Special = wire.SpecialEntity
		case t == reflect.TypeFor[fixed.Fixed]():
			d.Special = wire.SpecialFixed
		case t.Kind() == reflect.Array:
			d.Len, d.Elem = t.Len(), describe(t.Elem())
		case t.Kind() == reflect.Slice:
			d.Elem = describe(t.Elem())
		case t.Kind() == reflect.Map:
			d.Key, d.Elem = describe(t.Key()), describe(t.Elem())
		case t.Kind() == reflect.Struct:
			for f := range t.Fields() {
				d.Fields = append(d.Fields, wire.FieldDesc{
					Name: f.Name, Exported: f.IsExported(), Type: describe(f.Type), Offset: f.Offset,
				})
			}
		}

		return d
	}

	for _, e := range entries {
		decls = append(decls, wire.Decl{Name: e.Name, Kind: wire.Kind(e.Kind), Type: describe(e.Type)})
	}

	return decls
}

type hidden struct {
	Shown int
	kept  int
}

// TestReflectRefuses: a type the wire cannot carry is an error that names the field, and never a
// schema with the field left out.
func TestReflectRefuses(t *testing.T) {
	t.Parallel()

	entry := func(name string, typ reflect.Type) []world.SchemaEntry {
		return []world.SchemaEntry{{Name: name, Kind: world.KindTable, Type: typ}}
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
		"pointer":           {entry("t.T", holding(typeOf[*int]())), "t.T.F is a ptr"},
		"interface":         {entry("t.T", holding(typeOf[any]())), "t.T.F is a interface"},
		"func":              {entry("t.T", holding(typeOf[func()]())), "t.T.F is a func"},
		"chan":              {entry("t.T", holding(typeOf[chan int]())), "t.T.F is a chan"},
		"complex":           {entry("t.T", holding(typeOf[complex128]())), "t.T.F is a complex128"},
		"uintptr":           {entry("t.T", holding(typeOf[uintptr]())), "t.T.F is a uintptr"},
		"slice of pointers": {entry("t.T", holding(typeOf[[]*int]())), "t.T.F is a ptr"},
		"map of funcs":      {entry("t.T", holding(typeOf[map[string]func()]())), "t.T.F is a func"},
		"nested unexported": {
			entry("t.T", holding(typeOf[[]hidden]())), "t.T.F.kept is unexported",
		},
		"wire name": {entry("no dots", typeOf[Pair]()), "wire name"},
		"no type":   {entry("t.T", nil), "no Go type"},
		"declared twice": {
			append(entry("t.Pair", typeOf[Pair]()), entry("t.Pair", typeOf[Leaf]())...), "declared twice",
		},
		"one type, two names": {
			append(entry("t.Pair", typeOf[Pair]()), entry("u.Pair", typeOf[Pair]())...), "declared as both",
		},
		"owner var": {
			[]world.SchemaEntry{{Name: "t.V", Kind: world.KindVar, Type: typeOf[Pair](), Visibility: world.Owner}},
			"visibility owner",
		},
		"unknown kind": {
			[]world.SchemaEntry{{Name: "t.V", Kind: "component", Type: typeOf[Pair]()}}, `kind "component"`,
		},
		"a registered name is a nested one": {
			append(entry("t.Shapes", typeOf[Shapes]()), entry("t.Shapes.Vec", typeOf[Pair]())...),
			"t.Shapes.Vec names both a registered type and the struct held there",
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

// TestMapKeysAreRestricted: a map is keyed by an integer, a string, an Entity or a Fixed, which
// protobuf can key a map by and which sort the same way everywhere. Any other key is refused with
// the field named.
func TestMapKeysAreRestricted(t *testing.T) {
	t.Parallel()

	type keyed struct{ A, B int }

	for name, typ := range map[string]reflect.Type{
		"bool":   typeOf[map[bool]int](),
		"float":  typeOf[map[float64]int](),
		"struct": typeOf[map[keyed]int](),
		"array":  typeOf[map[[2]int]int](),
		"bytes":  typeOf[map[[4]byte]int](),
		"nested": typeOf[[]map[Flag]string](),
	} {
		holder := reflect.StructOf([]reflect.StructField{{Name: "M", Type: typ}})

		_, err := wire.Reflect([]world.SchemaEntry{{Name: "t.T", Kind: world.KindTable, Type: holder}})
		require.ErrorIs(t, err, wire.ErrSchema, name)
		require.ErrorContains(t, err, "t.T.M is keyed by", name)
		require.ErrorContains(t, err, "a map key is an integer, a string, a world.Entity or a fixed.Fixed", name)
	}

	for name, typ := range map[string]reflect.Type{
		"int8": typeOf[map[int8]int](), "uint64": typeOf[map[uint64]int](), "string": typeOf[map[string]int](),
		"named": typeOf[map[Label]int](), "entity": typeOf[map[world.Entity]int](),
		"fixed": typeOf[map[fixed.Fixed]int](),
	} {
		holder := reflect.StructOf([]reflect.StructField{{Name: "M", Type: typ}})

		_, err := wire.Reflect([]world.SchemaEntry{{Name: "t.T", Kind: world.KindTable, Type: holder}})
		require.NoError(t, err, name)
	}
}

// TestNestedStructNamesAreStructural: a nested struct is named by the registered type that holds
// it and the field it is in, never by its Go package or type name. Moving or renaming the Go type
// leaves the schema, and so the lock and every snapshot, as they were.
func TestNestedStructNamesAreStructural(t *testing.T) {
	t.Parallel()

	row := func(pkgPath, pointName string) *wire.TypeDesc {
		point := &wire.TypeDesc{
			Kind: reflect.Struct, PkgPath: pkgPath, Name: pointName,
			Fields: []wire.FieldDesc{{Name: "X", Exported: true, Type: &wire.TypeDesc{Kind: reflect.Int32}}},
		}
		points := &wire.TypeDesc{Kind: reflect.Slice, Elem: point}

		return &wire.TypeDesc{
			Kind: reflect.Struct, PkgPath: pkgPath, Name: "Row",
			Fields: []wire.FieldDesc{
				{Name: "At", Exported: true, Type: point},
				{Name: "Trail", Exported: true, Type: points},
			},
		}
	}

	build := func(d *wire.TypeDesc) wire.Schema {
		schema, err := wire.Build([]wire.Decl{{Name: "game.Row", Kind: wire.KindTable, Type: d}})
		require.NoError(t, err)

		return schema
	}

	before := build(row("example.org/game/physics", "Point"))

	names := make([]string, 0, len(before.Types))
	for _, typ := range before.Types {
		names = append(names, typ.Name)
	}

	// One Go type held in two places is two messages, each numbered on its own.
	assert.Equal(t, []string{"game.Row", "game.Row.At", "game.Row.Trail"}, names)

	for _, moved := range [][2]string{
		{"example.org/game/geometry", "Point"},
		{"example.org/game/physics", "Vec2"},
		{wire.CorePkgPath() + "/physics", "Point"},
	} {
		assert.Equal(t, before, build(row(moved[0], moved[1])), "moved to %s.%s", moved[0], moved[1])
	}

	// An anonymous struct is named the same way.
	type anonymousRow struct {
		At struct{ X int32 }
	}

	schema := reflectSchema(t, tableOf[anonymousRow]("game.Anon", world.Private))
	at, ok := schema.Type("game.Anon.At")
	require.True(t, ok)
	assert.Equal(t, wire.KindStruct, at.Kind)

	// A struct reached again below itself names the place it was first reached.
	type node struct {
		Value int
		Kids  []node
		Named map[string]node
	}

	type tree struct {
		Root node
		Arr  [2]node
	}

	schema = reflectSchema(t, varOf[tree]("game.Tree", world.Private))

	for path, wireType := range map[string]string{
		"game.Tree.Root": "game.Tree.Root", "game.Tree.Arr": "array<2,game.Tree.Arr>",
		"game.Tree.Root.Kids": "list<game.Tree.Root>", "game.Tree.Root.Named": "map<string,game.Tree.Root>",
		"game.Tree.Arr.Kids": "list<game.Tree.Arr>",
	} {
		typeName, fieldName := wire.SplitName(path)
		typ, found := schema.Type(typeName)
		require.True(t, found, typeName)
		field, found := typ.Field(fieldName)
		require.True(t, found, path)
		assert.Equal(t, wireType, field.Type.String(), path)
	}

	// The codecs follow the same names: a tree round-trips.
	catalog := reflectCatalog(t, varOf[tree]("game.Tree", world.Private))
	value := tree{Root: node{Value: 1, Kids: []node{{Value: 2, Kids: []node{{Value: 3}}}}, Named: map[string]node{
		"x": {Value: 4},
	}}, Arr: [2]node{{Value: 5}, {Kids: []node{{Value: 6}}}}}
	codec, err := wire.CodecFor[tree](catalog)
	require.NoError(t, err)

	decoded := decode[tree](t, catalog, encode(t, catalog, value))
	assert.True(t, codec.Equal(&value, &decoded))
}

// TestSnapshottersArePinned: a snapshotter is a registered name with a type ID and nothing else.
// Bind refuses a shard whose snapshotters are not the lock's.
func TestSnapshottersArePinned(t *testing.T) {
	t.Parallel()

	shard := []world.SchemaEntry{tableOf[Pair]("game.Pair", world.Public)}

	schema, err := wire.Reflect(shard, "game.Lua")
	require.NoError(t, err)

	lock := wire.NewLock(schema)
	assert.Contains(t, body(lock), "\nsnapshotter game.Lua = 1 {\n}\n")

	parsed, err := wire.ParseLock(string(lock.Format()))
	require.NoError(t, err)
	assert.Equal(t, lock, parsed)

	catalog, err := wire.Bind(shard, lock, wire.WithSnapshotters("game.Lua"), wire.WithReflection())
	require.NoError(t, err)

	lua, ok := catalog.ByName("game.Lua")
	require.True(t, ok)
	assert.Equal(t, wire.Entry{ID: 1, Name: "game.Lua", Kind: wire.KindSnapshotter}, lua)
	assert.Len(t, catalog.Codecs(), 1, "a snapshotter has no codec")

	_, err = wire.Bind(shard, lock, wire.WithReflection())
	require.ErrorIs(t, err, wire.ErrLockMismatch)
	require.ErrorContains(t, err, "BREAKING (private): type removed: game.Lua (was snapshotter)")

	// Removing one is breaking, and private: no client sees a snapshot.
	after, findings := lock.Update(reflectSchema(t, shard...))
	require.True(t, wire.Breaking(findings))
	require.False(t, wire.RaisesEpoch(findings))
	assert.Equal(t, []wire.Retired{{ID: 1, Name: "game.Lua"}}, after.Retired)

	_, err = wire.Reflect(shard, "nodots")
	require.ErrorIs(t, err, wire.ErrSchema)
}
