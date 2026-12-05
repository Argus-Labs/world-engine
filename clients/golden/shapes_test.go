package golden_test

import (
	"math"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/clients/golden/shapes"
	"github.com/argus-labs/world-engine/clients/golden/shapes/depot"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// The shapes fixture: a registered type of every kind and a field of every shape, so its
// scenarios are the ones that walk through the payload encoding of FRAME.md.

func shapesFixture(t *testing.T) fixture {
	t.Helper()

	codecs := slices.Concat(shapes.WireCodecs(), depot.WireCodecs())

	return newFixture(t, "shapes", shapes.WireLock(), codecs, shapes.Module(), depot.Module())
}

func shapesScenarios() []scenario {
	return []scenario{
		{name: "shapes-state", build: shapesState},
		{name: "shapes-collections", build: shapesCollections},
		{name: "shapes-large", build: shapesLarge},
		{name: "shapes-deep", build: shapesDeep},
		{name: "shapes-odd", build: shapesOdd},
		{name: "shapes-malformed", build: shapesMalformed},
	}
}

// shapesState is the state of every kind a client holds, with scalars at the edges of their
// types: rows, rows that are all zero, registered types that are not structs, and singletons
// that are set, set to zero, and left out of a baseline.
func shapesState(t *testing.T) *golden.Script {
	t.Helper()

	f := shapesFixture(t)
	s := f.script()
	a, b, c := ent(1, 1), ent(2, 3), ent(0x8000_0001, 7)

	s.Comment("A baseline in two parts. An all-zero row is an empty payload; a registered type that is")
	s.Comment("not a struct is a message with the one field Value.")
	s.Connect()
	s.Recv(f.hello(7, 60))
	s.Recv(f.baseline(&cardinalv2.Baseline{
		Tick: 1,
		More: true,
		Tables: f.upserts(
			row{a, shapes.Scalars{}}, row{b, highScalars()}, row{c, lowScalars()},
			row{a, shapes.Empty{}}, row{b, shapes.Empty{}},
			row{a, shapes.Grid{}}, row{b, shapes.Grid{math.MinInt32, 0, 0, math.MaxInt32}},
		),
		Singletons: f.singletons(shapes.Round{
			Number: 3,
			Best:   shapes.Vec{X: 1, Y: -1},
			Board:  mapOf(map[string]shapes.Score{"ann": 10, "bob": -3}),
			Grid:   shapes.Grid{0, 0, 0, 9},
		}),
	}))
	s.Recv(f.baseline(&cardinalv2.Baseline{
		Tick: 1,
		Tables: f.upserts(
			row{a, fullMeasures()}, row{b, shapes.Measures{}},
			row{a, someLeaf()}, row{b, shapes.Leaf{}},
			row{a, someJar()}, row{b, depot.Jar{}},
			row{a, fullWords()}, row{b, shapes.Words{}},
		),
		Singletons: f.singletons(shapes.Heat(36.6), depot.Stock(12)),
	}))

	s.Comment("A frame that sets rows and singletons to zero, and zero rows to something.")
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick: 2,
		Upserts: f.upserts(
			row{a, highScalars()}, row{b, shapes.Scalars{}},
			row{b, shapes.Grid{}}, row{a, shapes.Measures{}}, row{b, someLeaf()},
		),
		Singletons: f.singletons(shapes.Heat(0), shapes.Round{}, depot.Stock(math.MaxUint32)),
		Deletes:    f.deletes(row{a, shapes.Empty{}}, row{a, shapes.Words{}}, row{c, shapes.Scalars{}}),
	}))

	s.Comment("The same stream epoch again. A singleton the new baseline leaves out is zero, and nobody")
	s.Comment("is told: the baseline itself is the news.")
	s.Connect()
	s.Recv(f.hello(7, 60))
	s.Recv(f.baseline(&cardinalv2.Baseline{
		Tick:       9,
		Tables:     f.upserts(row{c, shapes.Grid{1, 2, 3, 4}}),
		Singletons: f.singletons(shapes.Heat(negZero())),
	}))

	return s
}

// shapesCollections is every shape that is not a scalar: in a row, in an event and in a command.
func shapesCollections(t *testing.T) *golden.Script {
	t.Helper()

	f := shapesFixture(t)
	s := f.script()
	a, b := ent(1, 1), ent(0x8000_0001, 7)

	s.Comment("A row of every shape, and the same row with nothing in it: every array is then its zeros.")
	s.Connect()
	s.Recv(f.hello(7, 60))
	s.Recv(f.baseline(&cardinalv2.Baseline{
		Tick:   1,
		Tables: f.upserts(row{a, shapes.Shapes{}}, row{b, fullShapes()}),
	}))

	s.Comment("An event that carries every shape, the same event with nothing in it, and events of two")
	s.Comment("modules. The full row goes.")
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick: 2,
		Events: f.events(
			shapes.Echo{All: fullEverything(), From: b},
			shapes.Echo{},
			shapes.Served{Dish: "soup", To: a, Heat: 71.5, Jar: someJar()},
			depot.Restocked{Stock: 5, Shelf: depot.Shelf{Jars: [2]depot.Jar{someJar(), {}}, Level: -1}},
			depot.Restocked{},
		),
		Deletes: f.deletes(row{b, shapes.Shapes{}}),
	}))

	s.Comment("Commands: the client must write the very bytes the shard's own encoder writes.")
	f.command(s, shapes.Submit{All: fullEverything(), Seq: math.MaxUint32})
	f.command(s, shapes.Submit{})
	f.command(s, shapes.Submit{All: shapes.Everything{Scalars: lowScalars(), Grid: shapes.Grid{-1, 0, 0, 0}}})
	f.command(s, shapes.Order{Dish: "soup", Count: math.MaxUint16, Notes: cardinal.ListOf("hot", ""), For: b})
	f.command(s, shapes.Order{})
	f.command(s, depot.Restock{Jar: someJar(), Count: 3, At: depot.Vec{X: 1, Y: 2, Z: 3}})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 3, Replies: []*cardinalv2.Reply{
		reply(1, cardinalv2.ReplyCode_REPLY_CODE_OK, ""),
		reply(2, cardinalv2.ReplyCode_REPLY_CODE_OK, ""),
		reply(3, cardinalv2.ReplyCode_REPLY_CODE_OK, ""),
		reply(4, cardinalv2.ReplyCode_REPLY_CODE_REJECTED, "the kitchen is closed"),
		reply(5, cardinalv2.ReplyCode_REPLY_CODE_OK, ""),
		reply(6, cardinalv2.ReplyCode_REPLY_CODE_FORBIDDEN, ""),
	}}))

	return s
}

// shapesLarge is lists and maps of thousands of elements: in a row, in an event and in a
// command. Its expectations are digests.
func shapesLarge(t *testing.T) *golden.Script {
	t.Helper()

	f := shapesFixture(t)
	s := f.script()
	s.Digest = true
	a := ent(1, 1)
	large := largeShapes()

	s.Comment("A row with a list of 1500 integers, one of 300 strings, 3000 bytes, and two maps of 600")
	s.Comment("entries; then the same in a command.")
	s.Connect()
	s.Recv(f.hello(7, 60))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 1, Tables: f.upserts(row{a, large})}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 2, Deletes: f.deletes(row{a, shapes.Shapes{}})}))
	f.command(s, shapes.Submit{All: shapes.Everything{Shapes: large}})

	return s
}

// shapesDeep is messages nested as deep as a payload may nest them, and one level deeper. Its
// expectations are digests.
func shapesDeep(t *testing.T) *golden.Script {
	t.Helper()

	f := shapesFixture(t)
	s := f.script()
	s.Digest = true
	a, b, c := ent(1, 1), ent(2, 1), ent(3, 1)

	const deepest = 999

	s.Comment("Messages nest 999 levels below the row: through a list, through map entries, and through")
	s.Comment("lists of lists. An entry and its value are two levels, and so are a wrapper and its element.")
	s.Connect()
	s.Recv(f.hello(7, 60))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 1, Tables: f.upserts(
		row{a, chain(deepest, viaKids)}, row{b, chain(deepest, viaMem)}, row{c, chain(deepest, viaRows)},
	)}))

	for _, hop := range []func(shapes.Leaf) (shapes.Leaf, int){viaKids, viaMem, viaRows} {
		s.Comment("One level deeper is malformed.")
		s.Session()
		s.Connect()
		s.Recv(f.hello(7, 60))
		s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 1, Tables: f.upserts(row{a, chain(deepest+1, hop)})}))
	}

	return s
}

// shapesOdd is rows written in every way FRAME.md lets a writer write them and the shard's own
// encoder never does.
func shapesOdd(t *testing.T) *golden.Script {
	t.Helper()

	f := shapesFixture(t)
	s := f.script()
	a, b := ent(1, 1), ent(0x8000_0001, 7)

	s.Comment("Scalars: fields nobody knows, of every wire type; a field twice, where the last one counts;")
	s.Comment("explicit zeros; varints longer than they need be; a bool that is neither 0 nor 1; NaNs that")
	s.Comment("are not the one NaN the shard writes.")
	s.Connect()
	s.Recv(f.hello(7, 60))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 1, Tables: f.rawUpserts(shapes.Scalars{}, a, oddScalars(f, b))}))

	s.Comment("Collections: lists unpacked, in pieces and with other fields between the pieces; arrays the")
	s.Comment("same; bytes twice; map entries backwards, without a key, without a value, twice, and out of")
	s.Comment("order; wrappers with fields nobody knows.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 2, Upserts: f.rawUpserts(shapes.Shapes{}, a, oddShapes(f, a, b))}))

	s.Comment("A queue's item type and a signal have type IDs, and a client has no table for them: rows of")
	s.Comment("theirs are skipped like those of a type nobody knows.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 3, Upserts: []*cardinalv2.TableUpserts{
		{TypeId: f.typeID(shapes.Ticket{}), Indexes: []uint32{1}, Generations: []uint32{1}, Rows: [][]byte{{0xff}}},
		{TypeId: f.typeID(shapes.Bell{}), Indexes: []uint32{1}, Generations: []uint32{1}, Rows: [][]byte{{0xff}}},
	}}))

	return s
}

func oddScalars(f fixture, e cardinal.Entity) []byte {
	n := f.nums("shapes.Scalars")
	overlong := func(b []byte, num protowire.Number, sevens ...byte) []byte {
		return append(protowire.AppendTag(b, num, protowire.VarintType), sevens...)
	}

	row := unknowns(nil, 100)
	row = varint(row, n["I32"], zz(5))
	row = field(row, n["S"], []byte("first"))
	row = varint(row, n["I32"], zz(-6))
	row = field(row, n["S"], []byte("second"))
	row = varint(row, n["B"], 2)
	row = varint(row, n["Flag"], 1<<40)
	row = varint(row, n["U8"], 0)
	row = varint(row, n["I"], 0)
	row = field(row, n["Label"], nil)
	row = fixed64(row, n["Heat"], 0)
	row = overlong(row, n["U16"], 0x81, 0x80, 0x80, 0x00)
	row = overlong(row, n["U32"], 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00)
	row = overlong(row, n["U64"], 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01)
	row = fixed32(row, n["F32"], 0x7fa0_0001)
	row = fixed32(row, n["Ratio"], 0xffc0_0000)
	row = fixed64(row, n["F64"], 0xfff0_0000_0000_0001)
	row = varint(row, n["I64"], math.MaxUint64)
	row = varint(row, n["Score"], math.MaxUint64-1)
	row = fixed64(row, n["E"], uint64(e))
	row = fixed64(row, n["Fix"], uint64(1)<<63)

	return unknowns(row, 200)
}

func oddShapes(f fixture, near, far cardinal.Entity) []byte {
	n := f.nums("shapes.Shapes")
	f32, f64 := math.Float32bits, math.Float64bits
	fixed64s := func(values ...uint64) []byte {
		var b []byte
		for _, v := range values {
			b = protowire.AppendFixed64(b, v)
		}

		return b
	}
	// named is an entry of a map from a string to a float.
	named := func(key string, value float32) []byte {
		return fixed32(field(nil, 1, []byte(key)), 2, f32(value))
	}

	// Lists: one element at a time, packed, in pieces, with another field and an empty piece
	// between them.
	row := varint(nil, n["Ints"], zz(1))
	row = field(row, n["Ints"], packed(zz(2), zz(3)))
	row = field(row, n["Strs"], []byte("between"))
	row = field(row, n["Ints"], nil)
	row = varint(row, n["Ints"], zz(-4))
	row = varint(row, n["Bools"], 1)
	row = varint(row, n["Bools"], 0)
	row = field(row, n["Bools"], packed(7, 0))
	row = fixed32(row, n["Ratios"], f32(1.5))
	row = field(row, n["Ratios"], protowire.AppendFixed32(protowire.AppendFixed32(nil, 0x7fa0_0001), f32(-2)))
	row = fixed64(row, n["Doubles"], f64(2.5))
	row = field(row, n["Doubles"], fixed64s(f64(-1), 0xfff8_0000_0000_0000))
	row = fixed64(row, n["Targets"], uint64(near))
	row = field(row, n["Targets"], fixed64s(0, uint64(far)))
	row = varint(row, n["Wide"], math.MaxUint64)
	row = varint(row, n["Longs"], zz(-1))
	row = varint(row, n["Narrow"], math.MaxUint16)
	row = field(row, n["Strs"], nil)
	row = unknowns(row, 1000)

	// Arrays: the same freedom, as long as the elements add up.
	row = varint(row, n["Grid"], zz(-1))
	row = field(row, n["Grid"], packed(zz(2), zz(3), zz(4)))
	row = fixed64(row, n["Heats"], f64(1))
	row = fixed64(row, n["Heats"], 0)
	row = fixed64(row, n["Heats"], f64(3))
	row = field(row, n["Flags"], packed(1))
	row = varint(row, n["Flags"], 0)
	row = varint(row, n["Flags"], 9)
	row = field(row, n["Levels"], packed(1, 2, 3))
	row = fixed64(row, n["Ents"], uint64(near))
	row = fixed64(row, n["Ents"], uint64(far))
	row = field(row, n["Vecs"], unknowns(fixed64(nil, 2, f64(4)), 7))
	row = field(row, n["Vecs"], nil)

	// Bytes twice: the last one counts, and for a byte array no bytes are its zeros.
	row = field(row, n["Blob"], []byte("first"))
	row = field(row, n["Blob"], []byte{9})
	row = field(row, n["Hash"], []byte{1, 2, 3, 4, 5, 6, 7, 8})
	row = field(row, n["Hash"], nil)
	row = field(row, n["Raw"], nil)
	row = field(row, n["Raw"], []byte{1, 2, 3, 4, 5})

	// A struct with fields nobody knows, and its own fields in reverse.
	row = field(row, n["Vec"], fixed64(unknowns(fixed64(nil, 2, f64(-0.5)), 9), 1, f64(2.5)))

	// Map entries: the value before the key, no value, no key, nothing, a key twice, descending
	// keys, and fields nobody knows.
	row = field(row, n["ByName"], field(fixed32(nil, 2, f32(1)), 1, []byte("backwards")))
	row = field(row, n["ByName"], field(nil, 1, []byte("no value")))
	row = field(row, n["ByName"], fixed32(nil, 2, f32(5)))
	row = field(row, n["ByName"], named("twice", 1))
	row = field(row, n["ByName"], named("z", 2))
	row = field(row, n["ByName"], unknowns(named("a", 3), 5))
	row = field(row, n["ByName"], named("twice", 4))
	row = field(row, n["ByLong"], varint(varint(nil, 1, zz(5)), 2, 50))
	row = field(row, n["ByLong"], varint(nil, 2, 7))
	row = field(row, n["ByLong"], varint(varint(nil, 2, 1), 1, zz(-5)))
	row = field(row, n["ByLong"], nil)
	row = field(row, n["ByEnt"], varint(fixed64(nil, 1, uint64(far)), 2, 1))
	row = field(row, n["ByEnt"], varint(fixed64(nil, 1, uint64(near)), 2, 3))

	// Collections inside collections: the wrapper may hold its one field in pieces, and fields
	// nobody knows.
	wrapped := field(varint(nil, 1, zz(1)), 1, packed(zz(2), zz(3)))
	row = field(row, n["Nested"], unknowns(varint(wrapped, 1, zz(4)), 2))
	row = field(row, n["Nested"], nil)
	row = field(row, n["Pairs"], fixed32(fixed32(nil, 1, f32(1)), 1, f32(2)))
	row = field(row, n["ByKey"], field(varint(nil, 1, 3), 2, varint(field(nil, 1, packed(zz(5))), 1, zz(6))))
	row = field(row, n["OfMaps"], field(field(nil, 1, []byte("m")), 2,
		unknowns(field(nil, 1, varint(varint(nil, 2, 1), 1, zz(-1))), 2)))
	row = field(row, n["Lists"], nil)
	row = field(row, n["Lists"], field(field(nil, 1, []byte("x")), 1, nil))
	row = field(row, n["Grids"], nil)
	row = field(row, n["Grids"], varint(field(nil, 1, packed(zz(1), zz(2))), 1, zz(3)))

	return row
}

// shapesMalformed is one client after another, each of which gets a row, a singleton or an event
// that is not a valid payload, and closes the stream.
func shapesMalformed(t *testing.T) *golden.Script {
	t.Helper()

	f := shapesFixture(t)
	s := f.script()
	a := ent(1, 1)
	sc, sh := f.nums("shapes.Scalars"), f.nums("shapes.Shapes")
	tag := protowire.AppendTag

	first := true
	start := func(why string) {
		s.Comment(why)

		if !first {
			s.Session()
		}

		first = false

		s.Connect()
		s.Recv(f.hello(7, 60))
	}
	bad := func(why string, of any, payload []byte) {
		start(why)
		s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 1, Tables: f.rawUpserts(of, a, payload)}))
	}

	scalars, all := shapes.Scalars{}, shapes.Shapes{}

	bad("A sint32 in 32 fixed bits.", scalars, fixed32(nil, sc["I32"], 1))
	bad("A sint32 that does not fit 32 bits.", scalars, varint(nil, sc["I32"], zz(1<<31)))
	bad("A uint32 that does not fit 32 bits.", scalars, varint(nil, sc["U32"], 1<<32))
	bad("A float in 64 bits.", scalars, fixed64(nil, sc["F32"], 0))
	bad("A double in 32 bits.", scalars, fixed32(nil, sc["F64"], 0))
	bad("A string in a varint.", scalars, varint(nil, sc["S"], 1))
	bad("An entity in a varint.", scalars, varint(nil, sc["E"], 1))
	bad("A fixed-point number in 32 bits.", scalars, fixed32(nil, sc["Fix"], 1))
	bad("A bool in 32 bits.", scalars, fixed32(nil, sc["B"], 1))
	bad(
		"A bool in a group.",
		scalars,
		tag(tag(nil, sc["B"], protowire.StartGroupType), sc["B"], protowire.EndGroupType),
	)
	bad("Field number zero.", scalars, []byte{0x00, 0x00})
	bad("Wire type 7.", scalars, tag(nil, 100, 7))
	bad("The end of a group that never started.", scalars, tag(nil, 100, protowire.EndGroupType))
	bad("A group that does not end.", scalars, varint(tag(nil, 100, protowire.StartGroupType), 1, 1))
	bad("A group that ends with another number.", scalars,
		tag(tag(nil, 100, protowire.StartGroupType), 101, protowire.EndGroupType))
	bad("A varint of ten bytes that does not fit 64 bits.", scalars,
		append(tag(nil, sc["I64"], protowire.VarintType), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f))
	bad("A varint that does not end.", scalars, append(tag(nil, sc["I64"], protowire.VarintType), 0x80))
	bad("A length that reaches past the end.", scalars, append(tag(nil, sc["S"], protowire.BytesType), 10, 'a', 'b'))

	bad("An array one element short.", all, field(nil, sh["Grid"], packed(zz(1), zz(2), zz(3))))
	bad("An array with one element too many.", all, field(nil, sh["Grid"], packed(1, 2, 3, 4, 5)))
	bad("An array of structs one element short.", all, field(nil, sh["Vecs"], nil))
	bad("An array of collections one element short.", all, field(nil, sh["Lists"], nil))
	bad("A byte array one byte short.", all, field(nil, sh["Hash"], []byte{1, 2, 3, 4, 5, 6, 7}))
	bad("A byte array with one byte too many.", all, field(nil, sh["Hash"], []byte{1, 2, 3, 4, 5, 6, 7, 8, 9}))
	bad("A packed list that ends inside a varint.", all, field(nil, sh["Ints"], []byte{0x02, 0x80}))
	bad("A packed list of sint32 with an element that does not fit.", all, field(nil, sh["Ints"], packed(zz(1<<31))))
	bad("Packed floats that are not a whole number of floats.", all, field(nil, sh["Ratios"], []byte{1, 2, 3, 4, 5}))
	bad("Packed doubles that are not a whole number of doubles.", all, field(nil, sh["Doubles"], make([]byte, 9)))
	bad("A list of strings with a varint for an element.", all, varint(nil, sh["Strs"], 1))
	bad("A list of doubles with 32 bits for an element.", all, fixed32(nil, sh["Doubles"], 1))
	bad("A struct in a varint.", all, varint(nil, sh["Vec"], 1))
	bad("A struct whose own field is cut short.", all, field(nil, sh["Vec"], []byte{0x09, 0x01}))
	bad("A struct in a list, with a field of the wrong wire type.", all, field(nil, sh["Cells2"], fixed32(nil, 1, 1)))
	bad("A map key of the wrong wire type.", all, field(nil, sh["ByLong"], fixed64(nil, 1, 0)))
	bad("A map value that does not fit 32 bits.", all, field(nil, sh["ByLong"], varint(nil, 2, 1<<32)))
	bad("A map entry that is not a message.", all, varint(nil, sh["ByLong"], 1))
	bad("A list in a list, with 64 bits for an element of the inner one.", all,
		field(nil, sh["Nested"], fixed64(nil, 1, 1)))
	bad("A registered array one element short.", shapes.Grid{}, field(nil, 1, packed(1, 2, 3)))

	start("A singleton whose field has the wrong wire type.")
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 1, Singletons: []*cardinalv2.SingletonUpsert{
		{TypeId: f.typeID(shapes.Round{}), Value: fixed32(nil, 1, 1)},
	}}))

	start("An event whose field has the wrong wire type.")
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 1}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 2, Events: []*cardinalv2.EventBatch{
		{TypeId: f.typeID(shapes.Served{}), Payloads: [][]byte{varint(nil, 1, 1)}},
	}}))

	return s
}
