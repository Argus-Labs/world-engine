package wire_test

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/internal/kitchen"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/internal/kitchen/pantry"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/wiregen"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
	"github.com/argus-labs/world-engine/pkg/testutils"
)

// fixture is a shard with checked-in generated code, bound to its checked-in lock twice: once
// with the codecs built from reflection and once with the generated ones.
type fixture struct {
	*bound

	generated *wire.Catalog
}

func newFixture(
	t testing.TB, pkg string, shard *cardinal.Shard, lockText string, codecs ...wire.Generated,
) *fixture {
	t.Helper()

	lock, err := wire.ParseLock(lockText)
	require.NoError(t, err)

	reflected, err := wire.Bind(shard.Schema(), lock)
	require.NoError(t, err)

	generated, err := wire.Bind(shard.Schema(), lock, codecs...)
	require.NoError(t, err)

	for i := range generated.Entries() {
		entry := &generated.Entries()[i]
		require.True(t, entry.Codec.Generated(), "%s has no generated codec", entry.Name)

		other, ok := reflected.ByID(entry.ID)
		require.True(t, ok)
		require.False(t, other.Codec.Generated())
		require.Equal(t, entry.Type, other.Type)
	}

	protoFile, err := wiregen.Proto(lock, pkg)
	require.NoError(t, err)

	file, err := protodesc.NewFile(protoFile.Descriptor(), new(protoregistry.Files))
	require.NoError(t, err, "the generated description is not valid protobuf")

	return &fixture{
		bound:     &bound{entries: shard.Schema(), lock: lock, catalog: reflected, pkg: pkg, file: file},
		generated: generated,
	}
}

func kitchenFixture(t testing.TB) *fixture {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, kitchen.Module(), pantry.Module())
	require.NoError(t, err)

	return newFixture(t, "kitchen", shard, kitchen.WireLock(), append(kitchen.WireCodecs(), pantry.WireCodecs()...)...)
}

func combatFixture(t testing.TB) *fixture {
	t.Helper()

	return newFixture(t, "combat", newCombatShard(t).shard, combat.WireLock(), combat.WireCodecs()...)
}

// mangle returns b damaged in one of the ways input can be: cut short, a byte changed, bytes
// added, or a stretch replaced.
func mangle(r *rand.Rand, b []byte) []byte {
	out := bytes.Clone(b)
	junk := make([]byte, 1+r.IntN(6))

	for i := range junk {
		junk[i] = byte(r.Uint32())
	}

	if len(out) == 0 {
		return junk
	}

	at := r.IntN(len(out))

	switch r.IntN(5) {
	case 0:
		return out[:at]
	case 1:
		out[at] ^= 1 << r.IntN(8)
		return out
	case 2:
		out[at] = junk[0]
		return out
	case 3:
		return slices.Concat(out[:at], junk, out[at:])
	default:
		end := min(len(out), at+len(junk))
		copy(out[at:end], junk)

		return out
	}
}

// checkGeneratedAgainstReflection holds the generated codec of every type of the fixture to the
// reflection codec over random values: the same bytes, the same value decoded from those bytes
// and from every other layout protobuf allows, the same verdict on damaged input, and the same
// equality, which is equality of the encodings.
func checkGeneratedAgainstReflection(t *testing.T, fx *fixture, values int) {
	t.Helper()

	r := testutils.NewRand(t)
	fill := &filler{r: r, rawNaN: true}
	rejected, accepted := 0, 0

	for i := range fx.generated.Entries() {
		entry := &fx.generated.Entries()[i]
		gen := entry.Codec

		reflected, _ := fx.catalog.ByID(entry.ID)
		ref := reflected.Codec

		for v := range values {
			where := fmt.Sprintf("%s, value %d", entry.Name, v)

			val := reflect.New(entry.Type)
			fill.fill(val.Elem())

			encoded := ref.Append(nil, val.UnsafePointer())
			sameBytesf(
				t,
				encoded,
				gen.Append(nil, val.UnsafePointer()),
				"%s: generated and reflection encodings",
				where,
			)
			sameBytesf(t, append([]byte("prefix"), encoded...), gen.Append([]byte("prefix"), val.UnsafePointer()),
				"%s: appended to a prefix", where)

			msg := fx.stockRoundTrip(t, entry.Name, encoded)

			// Decoding: both give a value equal to the original, by both codecs' equality.
			viaGen, viaRef := reflect.New(entry.Type), reflect.New(entry.Type)
			fill.fill(viaGen.Elem()) // Decode replaces whatever was there.
			require.NoError(t, gen.Decode(encoded, viaGen.UnsafePointer()), where)
			require.NoError(t, ref.Decode(encoded, viaRef.UnsafePointer()), where)

			for _, eq := range []*wire.RowCodec{gen, ref} {
				require.True(
					t,
					eq.Equal(val.UnsafePointer(), viaGen.UnsafePointer()),
					"%s: decoded by generated code",
					where,
				)
				require.True(
					t,
					eq.Equal(viaGen.UnsafePointer(), viaRef.UnsafePointer()),
					"%s: the two decoders differ",
					where,
				)
			}

			sameBytesf(t, encoded, gen.Append(nil, viaGen.UnsafePointer()), "%s: re-encoded", where)

			// The same value laid out as differently as protobuf allows.
			alt := altMarshal(r, msg)
			fromAlt := reflect.New(entry.Type)
			require.NoError(t, gen.Decode(alt, fromAlt.UnsafePointer()), "%s: alt %x", where, alt)
			sameBytesf(t, encoded, gen.Append(nil, fromAlt.UnsafePointer()),
				"%s: generated code decoded another layout to another value: %x", where, alt)

			// Damaged input: the two decoders agree on whether it is acceptable, and on the value.
			for _, input := range [][]byte{mangle(r, encoded), mangle(r, alt), mangle(r, mangle(r, encoded))} {
				badGen, badRef := reflect.New(entry.Type), reflect.New(entry.Type)
				errGen := gen.Decode(input, badGen.UnsafePointer())
				errRef := ref.Decode(input, badRef.UnsafePointer())

				require.Equal(t, errRef == nil, errGen == nil,
					"%s: on %x reflection says %v and generated code says %v", where, input, errRef, errGen)

				if errGen != nil {
					require.ErrorIs(t, errGen, wire.ErrMalformed)

					rejected++

					continue
				}

				accepted++

				sameBytesf(t, ref.Append(nil, badRef.UnsafePointer()), gen.Append(nil, badGen.UnsafePointer()),
					"%s: the decoders read %x differently", where, input)
			}

			// Equality is equality of the encodings, for a second value that is sometimes the same.
			other := reflect.New(entry.Type)

			switch r.IntN(3) {
			case 0:
				other.Elem().Set(val.Elem())
			case 1:
				other.Elem().Set(viaRef.Elem()) // equal, with canonical NaNs and storage of its own
			default:
				fill.fill(other.Elem())
			}

			same := bytes.Equal(encoded, ref.Append(nil, other.UnsafePointer()))
			require.Equal(t, same, gen.Equal(val.UnsafePointer(), other.UnsafePointer()), where)
			require.Equal(t, same, gen.Equal(other.UnsafePointer(), val.UnsafePointer()), where)
			require.Equal(t, same, ref.Equal(val.UnsafePointer(), other.UnsafePointer()), where)

			// And it is the core's own relation, by which the core decides whether a row changed:
			// the values here hold NaNs of any sign and payload, and both zeros.
			require.Equal(t, same, fx.schemaEntry(t, entry.Type).Same(val.UnsafePointer(), other.UnsafePointer()),
				"%s: the core's Same", where)
		}
	}

	assert.Positive(t, rejected, "no damaged input was rejected")
	assert.Positive(t, accepted, "no damaged input was still readable")
}

// TestGeneratedEqualsReflectionKitchen: over a fixture with a field of every shape the wire
// carries, generated code and reflection are the same codec.
func TestGeneratedEqualsReflectionKitchen(t *testing.T) {
	t.Parallel()

	fx := kitchenFixture(t)
	require.Len(t, fx.generated.Entries(), 14)

	checkGeneratedAgainstReflection(t, fx, 150)
}

// TestGeneratedEqualsReflectionCombat: the same for every type the combat example registers.
func TestGeneratedEqualsReflectionCombat(t *testing.T) {
	t.Parallel()

	fx := combatFixture(t)
	require.Len(t, fx.generated.Entries(), 56)

	checkGeneratedAgainstReflection(t, fx, 60)
}

// TestGeneratedEqualsReflectionCombatState: the rows and singletons of a running combat
// simulation, which hold what the systems really write, encode to the same bytes either way, and
// so does the whole snapshot.
func TestGeneratedEqualsReflectionCombatState(t *testing.T) {
	t.Parallel()

	fx := combatFixture(t)
	sim := newCombatSim(t, testutils.NewRand(t))

	rows := 0

	for range 6 {
		for range 40 {
			sim.step(t)
		}

		view := sim.shard.View()

		for i := range view.Tables() {
			table := view.Table(i)

			gen, ok := fx.generated.ByType(table.Entry().Type)
			require.True(t, ok)

			ref, _ := fx.catalog.ByType(table.Entry().Type)

			for row := range table.Len() {
				_, ptr := table.Row(row)
				sameBytesf(t, ref.Codec.Append(nil, ptr), gen.Codec.Append(nil, ptr), "%s row %d", gen.Name, row)

				rows++
			}
		}

		viaRef, err := wire.EncodeState(fx.catalog, view)
		require.NoError(t, err)

		viaGen, err := wire.EncodeState(fx.generated, view)
		require.NoError(t, err)
		sameBytesf(t, viaRef, viaGen, "snapshot at tick %d", view.Tick())
	}

	assert.Greater(t, rows, 500)
}

// TestGeneratedEqualFloatRules spells out the two float rules for the generated Equal, in every
// place a float can sit: any NaN equals any NaN, and negative zero is not zero.
func TestGeneratedEqualFloatRules(t *testing.T) {
	t.Parallel()

	fx := kitchenFixture(t)

	scalars, err := wire.CodecFor[kitchen.Scalars](fx.generated)
	require.NoError(t, err)

	shapes, err := wire.CodecFor[kitchen.Shapes](fx.generated)
	require.NoError(t, err)

	heat, err := wire.CodecFor[kitchen.Heat](fx.generated)
	require.NoError(t, err)

	require.True(t, shapes.Row().Generated())

	quiet, loud := math.Float64frombits(wire.CanonicalNaN64), math.Float64frombits(0xfff0000000000abc)
	quiet32, loud32 := math.Float32frombits(wire.CanonicalNaN32), math.Float32frombits(0xffc12345)
	negZero := math.Copysign(0, -1)

	// with returns a Shapes holding the two floats in a struct, an array, lists, an array inside
	// a list, and maps.
	with := func(f64 float64, f32 float32) kitchen.Shapes {
		v := kitchen.Shapes{
			Vec:     kitchen.Vec{X: f64, Y: 1},
			Vecs:    [2]kitchen.Vec{{}, {Y: f64}},
			Heats:   [3]kitchen.Heat{1, kitchen.Heat(f64), 2},
			Ratios:  cardinal.ListOf(kitchen.Ratio(f32)),
			Doubles: cardinal.ListOf(1, f64),
			VecList: cardinal.ListOf(kitchen.Vec{X: f64}),
			Pairs:   cardinal.ListOf([2]float32{f32, 1}),
			Leaf: kitchen.Leaf{
				Heat: kitchen.Heat(f64),
				Kids: cardinal.ListOf(kitchen.Leaf{Heat: kitchen.Heat(f64)}),
			},
		}
		v.ByName.Set("k", f32)
		v.ByLabel.Set("k", [2]kitchen.Vec{{X: f64}, {}})

		return v
	}

	a, b := with(quiet, quiet32), with(loud, loud32)
	assert.True(t, shapes.Equal(&a, &b), "any NaN equals any NaN")
	sameBytesf(t, shapes.Append(nil, &a), shapes.Append(nil, &b), "any NaN is the canonical NaN")

	zero, minus := with(0, 0), with(negZero, float32(negZero))
	assert.False(t, shapes.Equal(&zero, &minus), "negative zero is not zero")
	assert.True(t, shapes.Equal(&minus, &minus))

	// Each place on its own: a difference in one of them alone is a difference.
	base := with(1, 1)

	places := map[string]func(v *kitchen.Shapes, f64 float64, f32 float32){
		"struct":       func(v *kitchen.Shapes, f64 float64, _ float32) { v.Vec.X = f64 },
		"array":        func(v *kitchen.Shapes, f64 float64, _ float32) { v.Heats[1] = kitchen.Heat(f64) },
		"array struct": func(v *kitchen.Shapes, f64 float64, _ float32) { v.Vecs[1].Y = f64 },
		"list":         func(v *kitchen.Shapes, f64 float64, _ float32) { v.Doubles = cardinal.ListOf(1, f64) },
		"named list":   func(v *kitchen.Shapes, _ float64, f32 float32) { v.Ratios = cardinal.ListOf(kitchen.Ratio(f32)) },
		"list of struct": func(v *kitchen.Shapes, f64 float64, _ float32) {
			v.VecList = cardinal.ListOf(kitchen.Vec{X: f64})
		},
		"list of array": func(v *kitchen.Shapes, _ float64, f32 float32) { v.Pairs = cardinal.ListOf([2]float32{f32, 1}) },
		"map":           func(v *kitchen.Shapes, _ float64, f32 float32) { v.ByName.Set("k", f32) },
		"map of array": func(v *kitchen.Shapes, f64 float64, _ float32) {
			v.ByLabel.Set("k", [2]kitchen.Vec{{X: f64}, {}})
		},
		"nested": func(v *kitchen.Shapes, f64 float64, _ float32) { v.Leaf.Heat = kitchen.Heat(f64) },
	}
	for name, set := range places {
		x, y, z, w := base, base, base, base
		set(&x, quiet, quiet32)
		set(&y, loud, loud32)
		set(&z, 0, 0)
		set(&w, negZero, float32(negZero))

		assert.True(t, shapes.Equal(&x, &y), "%s: any NaN equals any NaN", name)
		assert.False(t, shapes.Equal(&x, &base), "%s: a NaN is not a number", name)
		assert.False(t, shapes.Equal(&z, &w), "%s: negative zero is not zero", name)
	}

	// Scalar fields, and a registered type that is itself a float.
	assert.True(t, scalars.Equal(
		&kitchen.Scalars{F32: quiet32, F64: quiet, Ratio: kitchen.Ratio(quiet32), Heat: kitchen.Heat(quiet)},
		&kitchen.Scalars{F32: loud32, F64: loud, Ratio: kitchen.Ratio(loud32), Heat: kitchen.Heat(loud)},
	))
	assert.False(t, scalars.Equal(&kitchen.Scalars{F64: negZero}, &kitchen.Scalars{}))
	assert.False(t, scalars.Equal(&kitchen.Scalars{Ratio: kitchen.Ratio(negZero)}, &kitchen.Scalars{}))

	hot, hotter, cold, colder := kitchen.Heat(quiet), kitchen.Heat(loud), kitchen.Heat(0), kitchen.Heat(negZero)
	assert.True(t, heat.Equal(&hot, &hotter))
	assert.False(t, heat.Equal(&cold, &colder))
}
