package journal_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// The types below are the shapes the journal has to tell apart: the ones a value of which can
// nest without limit, and the ones whose depth their declaration fixes.

// NestList holds itself through a List.
type NestList struct {
	V    uint64
	Kids immutable.Slice[NestList]
}

// NestPing and NestPong hold each other, one through a List and one through a Map's values.
type NestPing struct {
	Pongs immutable.Slice[NestPong]
}

// NestPong is the other half of NestPing.
type NestPong struct {
	Pings immutable.Map[uint32, NestPing]
}

// NestHolder holds itself nowhere, and has a field that does.
type NestHolder struct {
	Name string
	Root NestList
}

// NestArray reaches a type that holds itself through an array, and a struct in between.
type NestArray struct {
	Pairs [2]NestPair
}

// NestPair is a plain struct with a NestPing in it.
type NestPair struct {
	Left NestPing
	N    uint32
}

// NestLeaf is plain data.
type NestLeaf struct {
	A uint64
	B string
}

// NestPlain has Lists, Maps and arrays, of things that do not lead back to it.
type NestPlain struct {
	Items immutable.Slice[NestLeaf]
	ByID  immutable.Map[uint32, NestLeaf]
	Grid  [3][2]uint8
}

// NestLayers nests a few levels deep and no deeper, whatever is put in it.
type NestLayers struct {
	Layers immutable.Slice[immutable.Slice[NestPlain]]
	Lookup immutable.Map[uint32, immutable.Slice[NestLeaf]]
}

// TestUnboundedTypes: the journal's writer decodes a record before writing it only when the
// record carries a body of a type whose values can nest without limit. Which types those are is
// read off the schema: the ones from which a type that holds itself can be reached.
func TestUnboundedTypes(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("nest",
		cardinal.Event[NestList](),
		cardinal.Event[NestPing](),
		cardinal.Event[NestHolder](),
		cardinal.Event[NestArray](),
		cardinal.Event[NestPlain](),
		cardinal.Event[NestLayers](),
		cardinal.Event[NestLeaf](),
	))
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	// The lock is what a journal reads the types from. Its text is parsed back, as a journal's is.
	lock, err := wire.ParseLock(string(wire.NewLock(schema).Format()))
	require.NoError(t, err)

	names := make([]string, len(lock.Types))
	for i := range lock.Types {
		names[i] = lock.Types[i].Name
	}

	// Registered types are named after their module, and the structs they hold after the package.
	require.ElementsMatch(t, []string{
		"nest.NestList", "nest.NestPing", "nest.NestHolder", "nest.NestArray", "nest.NestPlain", "nest.NestLayers",
		"nest.NestLeaf", "journal_test.NestPong", "journal_test.NestPair",
	}, names)

	require.Equal(t, []string{
		"journal_test.NestPair", "journal_test.NestPong",
		"nest.NestArray", "nest.NestHolder", "nest.NestList", "nest.NestPing",
	}, journal.UnboundedAmong(lock.Types))
}

// TestUnboundedTypesOfAGraph: the same on schemas written out by hand, where the shapes are
// easier to see: a ring of three, something that points into the ring, something the ring points
// at, and a chain that ends.
func TestUnboundedTypesOfAGraph(t *testing.T) {
	t.Parallel()

	structRef := func(name string) wire.TypeRef {
		return wire.TypeRef{Kind: wire.RefStruct, Name: name}
	}
	list := func(elem wire.TypeRef) wire.TypeRef {
		return wire.TypeRef{Kind: wire.RefList, Elem: &elem}
	}
	mapOf := func(elem wire.TypeRef) wire.TypeRef {
		return wire.TypeRef{Kind: wire.RefMap, Key: &wire.TypeRef{Kind: wire.RefUint32}, Elem: &elem}
	}
	array := func(elem wire.TypeRef) wire.TypeRef {
		return wire.TypeRef{Kind: wire.RefArray, Len: 2, Elem: &elem}
	}
	typ := func(name string, fields ...wire.TypeRef) wire.Type {
		out := wire.Type{Name: name}

		for i, ref := range fields {
			out.Fields = append(out.Fields, wire.Field{Name: string(rune('A' + i)), Type: ref})
		}

		return out
	}

	scalar := wire.TypeRef{Kind: wire.RefUint64}

	types := []wire.Type{
		// A ring: a -> b -> c -> a, through a List, a Map and a List of Lists.
		typ("ring.a", scalar, list(structRef("ring.b"))),
		typ("ring.b", mapOf(structRef("ring.c"))),
		typ("ring.c", list(list(structRef("ring.a"))), structRef("leaf.x")),
		// Into the ring, directly and at one remove.
		typ("in.direct", array(structRef("ring.b"))),
		typ("in.remote", scalar, structRef("in.direct")),
		// What the ring points at, and a chain that ends there.
		typ("leaf.x", scalar),
		typ("chain.one", list(structRef("chain.two"))),
		typ("chain.two", mapOf(list(structRef("leaf.x")))),
		// Alone, and holding only itself.
		typ("lone.plain", scalar, list(scalar)),
		typ("lone.self", list(structRef("lone.self"))),
		// A struct that names a type the schema does not have is nobody's ring.
		typ("lost.ref", structRef("nowhere.at.all")),
	}

	require.Equal(t, []string{
		"in.direct", "in.remote", "lone.self", "ring.a", "ring.b", "ring.c",
	}, journal.UnboundedAmong(types))
	require.Empty(t, journal.UnboundedAmong(nil))
}

// TestCombatInputsAreNotChecked: none of the combat example's inputs is of a type that can nest
// without limit, so its journal's writer decodes nothing: every record goes to storage as the
// tick loop wrote it. This is what the tier S benchmark's allocation count rests on.
func TestCombatInputsAreNotChecked(t *testing.T) {
	t.Parallel()

	world := newCombatWorld(t, tierS())
	j, driver := world.start(t, newSink(), world.options())

	require.Empty(t, j.UnboundedTypes())

	inputs := world.script()

	for tick := range 3 * len(inputs) {
		_, err := driver.Tick(cardinal.TickInput{Inputs: inputs[tick%len(inputs)]})
		require.NoError(t, err)
	}

	require.NoError(t, j.Sync(testContext(t)))

	stats := j.Stats()

	require.Equal(t, uint64(3*len(inputs)), stats.Records)
	require.Zero(t, stats.Checked)
	require.NoError(t, j.Close(testContext(t)))
}
