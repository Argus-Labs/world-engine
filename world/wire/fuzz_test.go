package wire_test

import (
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// fuzzRand is seeded with a constant: a fuzz corpus must not change from run to run.
func fuzzRand() *rand.Rand {
	return rand.New(rand.NewPCG(20261205, 3))
}

// FuzzDecode feeds the row decoder arbitrary bytes. It must answer with a value or an error and
// never panic. A value it accepts holds no nil map, and encodes to bytes that decode to the same
// value.
func FuzzDecode(f *testing.F) {
	catalog := reflectCatalog(f, varOf[Everything]("fuzz.Everything", world.Public))
	codec, err := wire.CodecFor[Everything](catalog)
	require.NoError(f, err)

	fill := &filler{r: fuzzRand()}

	f.Add([]byte{})

	for range 40 {
		var v Everything

		fill.fill(reflect.ValueOf(&v).Elem())
		f.Add(codec.Append(nil, &v))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		var v Everything

		if err := codec.Decode(data, &v); err != nil {
			require.ErrorIs(t, err, wire.ErrMalformed)
			return
		}

		requireNoNilMaps(t, reflect.ValueOf(v), "Everything")

		encoded := codec.Append(nil, &v)

		var again Everything

		require.NoError(t, codec.Decode(encoded, &again))
		require.True(t, codec.Equal(&v, &again))
		sameBytesf(t, encoded, codec.Append(nil, &again), "re-encoded")
	})
}

// requireNoNilMaps fails unless every map v holds, at any depth, is allocated.
func requireNoNilMaps(tb testing.TB, v reflect.Value, path string) {
	tb.Helper()

	switch v.Kind() { //nolint:exhaustive // only containers hold maps
	case reflect.Map:
		require.False(tb, v.IsNil(), "%s is a nil map", path)

		for iter := v.MapRange(); iter.Next(); {
			requireNoNilMaps(tb, iter.Value(), path+"[]")
		}
	case reflect.Struct:
		for i := range v.NumField() {
			requireNoNilMaps(tb, v.Field(i), path+"."+v.Type().Field(i).Name)
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			requireNoNilMaps(tb, v.Index(i), path+"[]")
		}
	}
}
