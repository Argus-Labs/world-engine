package msgpack_test

import (
	"fmt"
	"reflect"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world/msgpack"
)

type wideRow struct {
	A [64]uint64 // 512 bytes per element
}

type wideBatch struct {
	Rows []wideRow
}

// #14: Hostile slice with many 1-byte empty-array elements must not amplify upfront memory
// allocation to count * sizeof(wideRow).
func TestSliceDecodeAmplificationBounded(t *testing.T) {
	coder, err := msgpack.CompileTyped[wideBatch]()
	require.NoError(t, err)

	// Craft a valid 500-element payload to verify dynamic slice growth works cleanly.
	var valid []byte

	valid = msgpack.AppendArrayHeader(valid, 1)

	valid = msgpack.AppendArrayHeader(valid, 500)
	for range 500 {
		valid = append(valid, 0x90) // 1-byte empty fixarray
	}

	var out wideBatch
	require.NoError(t, coder.Decode(valid, reflect.ValueOf(&out).UnsafePointer()))
	require.Len(t, out.Rows, 500)

	// Now craft a payload where element 200 is invalid (bad marker 0xc1), after declaring 4096 elements.
	// With 64 KiB initial cap (~128 wideRows), upfront alloc stays well under 512 KiB instead of 2 MiB.
	var bad []byte

	bad = msgpack.AppendArrayHeader(bad, 1)

	bad = msgpack.AppendArrayHeader(bad, 4096)
	for range 10 {
		bad = append(bad, 0x90)
	}

	bad = append(bad, 0xc1) // invalid msgpack marker at element 10
	for range 4085 {
		bad = append(bad, 0x90)
	}

	runtime.GC()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	var badOut wideBatch

	err = coder.Decode(bad, reflect.ValueOf(&badOut).UnsafePointer())

	runtime.ReadMemStats(&after)
	require.Error(t, err)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(512<<10),
		"upfront slice pre-allocation amplified memory on invalid payload")
}

// --record-release: Released hashes must never be evicted by subsequent rolling dev iterations.
func TestRecordReleasePreservesShippedHashesAcrossDevIterations(t *testing.T) {
	type v0 struct{ A int32 }

	s0, err := msgpack.BuildSchema([]msgpack.Registration{
		{Name: "game.Ev", Kind: msgpack.KindEvent, ValueType: reflect.TypeFor[v0]()},
	}, msgpack.SchemaOptions{})
	require.NoError(t, err)

	cur, err := msgpack.CheckCompatibility(nil, s0, false)
	require.NoError(t, err)
	require.True(t, msgpack.RecordRelease(cur))
	shippedHash := cur.SchemaHash

	// Simulate 20 append-only dev evolutions (> MaxAcceptedHashes = 16).
	fields := []msgpack.FieldDef{{Name: "A", Type: msgpack.TypeRef{Kind: "i32"}}}
	for i := 1; i <= 20; i++ {
		fields = append(fields, msgpack.FieldDef{
			Name: fmt.Sprintf("Extra%d", i),
			Type: msgpack.TypeRef{Kind: "i32"},
		})

		sf := make([]reflect.StructField, len(fields))
		for j, f := range fields {
			sf[j] = reflect.StructField{Name: f.Name, Type: reflect.TypeFor[int32]()}
		}

		dynType := reflect.StructOf(sf)
		next, err := msgpack.BuildSchema([]msgpack.Registration{
			{Name: "game.Ev", Kind: msgpack.KindEvent, ValueType: dynType},
		}, msgpack.SchemaOptions{})
		require.NoError(t, err)

		cur, err = msgpack.CheckCompatibility(cur, next, false)
		require.NoError(t, err)
	}

	require.True(t, cur.Accepts(shippedHash), "released hash was evicted after 20 dev iterations")
	require.Contains(t, cur.AllAcceptedHashes(), shippedHash)
	require.LessOrEqual(t, len(cur.AcceptedHashes), msgpack.MaxAcceptedHashes)
}
