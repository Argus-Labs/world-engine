package wire_test

import (
	"math/rand/v2"
	"reflect"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/internal/kitchen"
)

// benchRow is one value to encode, with both codecs for its type, its encoding and an equal value
// in storage of its own.
type benchRow struct {
	gen, ref *wire.RowCodec
	ptr      unsafe.Pointer
	twin     unsafe.Pointer
	scratch  unsafe.Pointer
	encoded  []byte
}

func newBenchRow(tb testing.TB, fx *fixture, typ reflect.Type, ptr unsafe.Pointer) benchRow {
	tb.Helper()

	gen, ok := fx.generated.ByType(typ)
	require.True(tb, ok)

	ref, _ := fx.catalog.ByType(typ)

	row := benchRow{
		gen: gen.Codec, ref: ref.Codec, ptr: ptr,
		twin: reflect.New(typ).UnsafePointer(), scratch: reflect.New(typ).UnsafePointer(),
		encoded: gen.Codec.Append(nil, ptr),
	}
	require.NoError(tb, gen.Codec.DecodeStored(row.encoded, row.twin))

	return row
}

// combatRows returns every row of the combat simulation's tables after 300 ticks.
func combatRows(tb testing.TB) []benchRow {
	tb.Helper()

	sim := combatState(tb)
	fx := combatFixture(tb)
	view := sim.shard.View()

	var rows []benchRow

	for i := range view.Tables() {
		table := view.Table(i)

		for r := range table.Len() {
			_, ptr := table.Row(r)
			rows = append(rows, newBenchRow(tb, fx, table.Entry().Type, ptr))
		}
	}

	return rows
}

// benchCodecs runs encode, equal and decode over rows with the generated and the reflection
// codec. One iteration handles every row once; ns/row and bytes/row are reported beside the
// standard figures, which are per iteration.
func benchCodecs(b *testing.B, rows []benchRow) {
	b.Helper()

	total := 0
	for i := range rows {
		total += len(rows[i].encoded)
	}

	buf := make([]byte, 0, total+64)

	perRow := func(b *testing.B) {
		b.Helper()
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(rows)), "ns/row")
		b.ReportMetric(float64(total)/float64(len(rows)), "bytes/row")
	}

	for _, which := range []string{"generated", "reflection"} {
		codec := func(row *benchRow) *wire.RowCodec {
			if which == "generated" {
				return row.gen
			}

			return row.ref
		}

		b.Run("encode/"+which, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				buf = buf[:0]
				for i := range rows {
					buf = codec(&rows[i]).Append(buf, rows[i].ptr)
				}
			}

			perRow(b)
		})

		b.Run("equal/"+which, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				for i := range rows {
					if !codec(&rows[i]).Equal(rows[i].ptr, rows[i].twin) {
						b.Fatal("a row differs from its copy")
					}
				}
			}

			perRow(b)
		})

		b.Run("decode/"+which, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				for i := range rows {
					if err := codec(&rows[i]).Decode(rows[i].encoded, rows[i].scratch); err != nil {
						b.Fatal(err)
					}
				}
			}

			perRow(b)
		})
	}
}

// BenchmarkCombatRows encodes, compares and decodes every row the combat simulation holds after
// 300 ticks: what replication does to a table that changed.
func BenchmarkCombatRows(b *testing.B) {
	benchCodecs(b, combatRows(b))
}

// BenchmarkKitchenValues does the same for values of the fixture's types, which hold long lists,
// maps and nested collections.
func BenchmarkKitchenValues(b *testing.B) {
	fx := kitchenFixture(b)
	fill := &filler{r: rand.New(rand.NewPCG(7, 2026))}

	var rows []benchRow

	for _, typ := range []reflect.Type{typeOf[kitchen.Scalars](), typeOf[kitchen.Shapes](), typeOf[kitchen.Leaf]()} {
		for range 20 {
			val := reflect.New(typ)
			fill.fill(val.Elem())
			rows = append(rows, newBenchRow(b, fx, typ, val.UnsafePointer()))
		}
	}

	benchCodecs(b, rows)
}

// BenchmarkCombatSnapshot writes and reads back the whole state of the combat simulation.
func BenchmarkCombatSnapshot(b *testing.B) {
	sim := combatState(b)
	fx := combatFixture(b)
	view := sim.shard.View()

	for name, catalog := range map[string]*wire.Catalog{"generated": fx.generated, "reflection": fx.catalog} {
		encoded, err := wire.EncodeState(catalog, view)
		require.NoError(b, err)

		b.Run("encode/"+name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(encoded)))

			buf := make([]byte, 0, len(encoded)+64)

			for b.Loop() {
				if buf, err = wire.AppendState(buf[:0], catalog, view); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run("restore/"+name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(encoded)))

			target := newCombatShard(b)

			for b.Loop() {
				snapshot, err := wire.DecodeState(catalog, encoded)
				if err != nil {
					b.Fatal(err)
				}

				if err := target.shard.Load(snapshot); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
