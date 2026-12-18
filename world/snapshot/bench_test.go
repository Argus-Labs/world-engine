package snapshot_test

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/snapshot"
	"github.com/argus-labs/world-engine/world/wire"
)

type benchVec struct {
	X, Y float32
}

// benchFill fills one registered store for the benchmark world.
type benchFill func(ents []world.Entity)

// Rows per table: the first benchDense tables hold a row for every entity, the rest for every
// benchSparse-th one.
const (
	benchEntities = 2000
	benchDense    = 10
	benchSparse   = 40
)

// fillValue sets every field of the value at v to something non-zero derived from seed.
func fillValue(v reflect.Value, seed int) {
	switch v.Kind() { //nolint:exhaustive // the kinds the benchmark types use
	case reflect.Bool:
		v.SetBool(seed%2 == 0)
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(seed*7 + 1))
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(seed*13 + 1))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(float64(seed) * 0.5)
	case reflect.String:
		v.SetString(fmt.Sprintf("name-%d", seed))
	case reflect.Struct:
		for i := range v.NumField() {
			fillValue(v.Field(i), seed+i)
		}
	case reflect.Slice:
		n := seed%4 + 1
		s := reflect.MakeSlice(v.Type(), n, n)

		for i := range n {
			fillValue(s.Index(i), seed+i)
		}

		v.Set(s)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())

		for i := range seed%3 + 1 {
			k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			fillValue(k, seed+i)
			fillValue(e, seed*i)
			m.SetMapIndex(k, e)
		}

		v.Set(m)
	default:
		panic("unhandled kind " + v.Kind().String())
	}
}

func tableFill[T any](tb world.Table[T], index int) benchFill {
	return func(ents []world.Entity) {
		step := 1
		if index >= benchDense {
			step = benchSparse
		}

		for i := index % step; i < len(ents); i += step {
			var v T

			fillValue(reflect.ValueOf(&v).Elem(), i+index)
			tb.Set(ents[i], v)
		}
	}
}

func varFill[T any](vr world.Var[T]) benchFill {
	return func([]world.Entity) {
		var v T

		fillValue(reflect.ValueOf(&v).Elem(), 3)
		vr.Set(v)
	}
}

type benchGame struct {
	fills []benchFill
}

func (*benchGame) Update(*world.Context) {}

// newBenchWorld builds a world at Rampage scale: 100 tables (70 of small scalar rows, 30 of rows
// holding slices and maps) and 30 vars, over 2,000 entities.
// codecs, when not nil, picks the codecs to bind instead of the catalog's.
func newBenchWorld(
	b *testing.B,
	codecs func([]world.SchemaEntry) map[reflect.Type]world.Codec,
) (*world.World, *wire.Catalog, int) {
	b.Helper()

	factory := world.MakeFactory(func(reg *world.Registry) *benchGame {
		return &benchGame{fills: registerBench(reg)}
	})

	var (
		w   *world.World
		cat *wire.Catalog
	)

	if codecs == nil {
		w, cat = newWorld(b, factory)
	} else {
		var err error

		w, err = world.New(factory)
		mustNot(b, err)
		b.Cleanup(func() { _ = w.Close() })

		cat, err = wire.ReflectCatalog(w.Schema())
		mustNot(b, err)
		mustNot(b, w.BindCodecs(codecs(w.Schema())))
	}

	rows := 0

	mustNot(b, w.Do(func(ctx *world.Context) {
		ents := make([]world.Entity, benchEntities)
		for i := range ents {
			ents[i] = ctx.Entities.Spawn(world.PlayerIdentity(fmt.Sprint("player", i%64)))
		}

		for _, fill := range w.Game().(*benchGame).fills {
			fill(ents)
		}
	}))

	view := w.View()
	for i := range view.Tables() {
		rows += view.Table(i).Len()
	}

	return w, cat, rows
}

// BenchmarkEncodeRampageScale is the M1 exit check: the synchronous encode a server runs between
// ticks must stay well under 2-3 ms at p99 for a Rampage-sized state. It encodes into a reused
// buffer, as a server does through Writer.Buffer, and reports p50 and p99 alongside ns/op.
//
// "reflect" binds the catalog's reflective codecs, the slowest path, which only tests and tools
// use. "direct" binds hand-written codecs in the style `world gen` emits, as a server does.
func BenchmarkEncodeRampageScale(b *testing.B) {
	b.Run("reflect", func(b *testing.B) {
		w, cat, rows := newBenchWorld(b, nil)
		benchEncode(b, w.View(), cat, rows)
	})
	b.Run("direct", func(b *testing.B) {
		w, cat, rows := newBenchWorld(b, directCodecs)
		benchEncode(b, w.View(), cat, rows)
	})
}

func benchEncode(b *testing.B, view world.StateView, cat *wire.Catalog, rows int) {
	b.Helper()

	buf, err := snapshot.AppendEncode(nil, view, cat, snapshot.Extra{})
	mustNot(b, err)

	b.ReportAllocs()
	b.SetBytes(int64(len(buf)))

	var times []time.Duration

	for b.Loop() {
		start := time.Now()

		buf, err = snapshot.AppendEncode(buf[:0], view, cat, snapshot.Extra{})
		if err != nil {
			b.Fatal(err)
		}

		times = append(times, time.Since(start))
	}

	slices.Sort(times)

	pct := func(p float64) float64 { return float64(times[int(float64(len(times)-1)*p)].Nanoseconds()) }

	b.ReportMetric(pct(0.50), "p50-ns")
	b.ReportMetric(pct(0.99), "p99-ns")
	b.ReportMetric(float64(rows), "rows")
	b.ReportMetric(float64(len(buf)), "bytes")
}

// BenchmarkDecodeLoadRampageScale measures the boot path: Decode and Load into a fresh world.
func BenchmarkDecodeLoadRampageScale(b *testing.B) {
	w, cat, _ := newBenchWorld(b, nil)

	data, err := snapshot.Encode(w.View(), cat, snapshot.Extra{})
	mustNot(b, err)

	b.ReportAllocs()
	b.SetBytes(int64(len(data)))

	for b.Loop() {
		snap, err := snapshot.Decode(data, cat)
		if err != nil {
			b.Fatal(err)
		}

		if err := w.Load(snap); err != nil {
			b.Fatal(err)
		}
	}
}

// directCodecs returns hand-written codecs for the benchmark types, in the style of generated
// ones: field by field, no reflection. Every benchSmall type has benchSmall00's layout, and so on.
func directCodecs(entries []world.SchemaEntry) map[reflect.Type]world.Codec {
	codecs := make(map[reflect.Type]world.Codec, len(entries))

	for _, e := range entries {
		switch {
		case strings.HasPrefix(e.Name, "bench.Small"):
			codecs[e.Type] = smallCodec{}
		case strings.HasPrefix(e.Name, "bench.Heavy"):
			codecs[e.Type] = heavyCodec{}
		case strings.HasPrefix(e.Name, "bench.Var"):
			codecs[e.Type] = varCodec{}
		}
	}

	return codecs
}

var errEncodeOnly = errors.New("benchmark codecs only encode")

func appendVarintField(b []byte, num protowire.Number, v uint64) []byte {
	if v == 0 {
		return b
	}

	return protowire.AppendVarint(protowire.AppendTag(b, num, protowire.VarintType), v)
}

type smallCodec struct{}

func (smallCodec) Append(b []byte, p unsafe.Pointer) []byte {
	v := (*benchSmall00)(p)
	b = appendVarintField(b, 1, protowire.EncodeZigZag(int64(v.A)))
	b = appendVarintField(b, 2, protowire.EncodeZigZag(v.B))

	if v.C != 0 {
		b = protowire.AppendFixed32(protowire.AppendTag(b, 3, protowire.Fixed32Type), math.Float32bits(v.C))
	}

	if v.D {
		b = appendVarintField(b, 4, 1)
	}

	b = appendVarintField(b, 5, uint64(v.E))

	return appendVarintField(b, 6, uint64(v.F))
}

func (smallCodec) Decode([]byte, unsafe.Pointer) error { return errEncodeOnly }

type heavyCodec struct{}

func (heavyCodec) Append(b []byte, p unsafe.Pointer) []byte {
	v := (*benchHeavy00)(p)
	b = appendVarintField(b, 1, v.ID)

	for _, tag := range v.Tags {
		b = protowire.AppendString(protowire.AppendTag(b, 2, protowire.BytesType), tag)
	}

	for _, k := range wire.SortedKeys(v.Stats) {
		var entry []byte

		entry = protowire.AppendString(protowire.AppendTag(entry, 1, protowire.BytesType), k)
		entry = appendVarintField(entry, 2, protowire.EncodeZigZag(int64(v.Stats[k])))
		b = protowire.AppendBytes(protowire.AppendTag(b, 3, protowire.BytesType), entry)
	}

	for _, vec := range v.Path {
		b = protowire.AppendTag(b, 4, protowire.BytesType)
		b = protowire.AppendVarint(b, 10) //nolint:mnd // two fixed32 fields
		b = protowire.AppendFixed32(protowire.AppendTag(b, 1, protowire.Fixed32Type), math.Float32bits(vec.X))
		b = protowire.AppendFixed32(protowire.AppendTag(b, 2, protowire.Fixed32Type), math.Float32bits(vec.Y))
	}

	return b
}

func (heavyCodec) Decode([]byte, unsafe.Pointer) error { return errEncodeOnly }

type varCodec struct{}

func (varCodec) Append(b []byte, p unsafe.Pointer) []byte {
	v := (*benchVar00)(p)
	b = appendVarintField(b, 1, protowire.EncodeZigZag(v.Count))
	b = protowire.AppendString(protowire.AppendTag(b, 2, protowire.BytesType), v.Name)

	var packed []byte
	for _, x := range v.List {
		packed = protowire.AppendVarint(packed, protowire.EncodeZigZag(int64(x)))
	}

	return protowire.AppendBytes(protowire.AppendTag(b, 3, protowire.BytesType), packed)
}

func (varCodec) Decode([]byte, unsafe.Pointer) error { return errEncodeOnly }
