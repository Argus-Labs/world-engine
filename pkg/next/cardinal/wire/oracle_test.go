package wire_test

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/wiregen"
)

// sameBytesf fails the test unless got holds the bytes of want. A nil and an empty slice are the
// same bytes.
func sameBytesf(t *testing.T, want, got []byte, format string, args ...any) {
	t.Helper()

	if !bytes.Equal(want, got) {
		require.Failf(t, "the bytes differ", "%s\nwant %x\n got %x", fmt.Sprintf(format, args...), want, got)
	}
}

func isList(t reflect.Type) bool {
	_, ok := immutable.SliceElem(t)
	return ok
}

func isMap(t reflect.Type) bool {
	_, _, ok := immutable.MapTypes(t)
	return ok
}

// bound is a set of registered types bound to a first lock, with the stock protobuf description
// of the same schema to check the codecs against.
type bound struct {
	entries []cardinal.SchemaEntry
	lock    *wire.Lock
	catalog *wire.Catalog
	pkg     string
	file    protoreflect.FileDescriptor
}

// bind derives the schema of entries, pins it with a first lock, binds the reflection codecs and
// loads the .proto description `world gen` would emit for it into protobuf-go.
func bind(t *testing.T, pkg string, entries []cardinal.SchemaEntry) *bound {
	t.Helper()

	schema, err := wire.ReflectAnonymous(entries)
	require.NoError(t, err)

	lock := wire.NewLock(schema)

	catalog, err := wire.BindAnonymous(entries, lock)
	require.NoError(t, err)

	protoFile, err := wiregen.Proto(lock, pkg)
	require.NoError(t, err)

	file, err := protodesc.NewFile(protoFile.Descriptor(), new(protoregistry.Files))
	require.NoError(t, err, "the generated description is not valid protobuf")

	return &bound{entries: entries, lock: lock, catalog: catalog, pkg: pkg, file: file}
}

// message returns an empty stock-protobuf message for the registered type with the given name.
func (b *bound) message(t *testing.T, wireName string) *dynamicpb.Message {
	t.Helper()

	md := b.file.Messages().ByName(protoreflect.Name(wiregen.MessageName(wireName, b.pkg)))
	require.NotNil(t, md, "no message for %s", wireName)

	return dynamicpb.NewMessage(md)
}

// stockRoundTrip decodes our bytes with protobuf-go and encodes them again its own way. Getting
// the same bytes back shows that ours are a valid encoding of the emitted .proto and are in the
// canonical form: fields in number order, zeros left out, repeated numbers packed, map entries
// in key order.
func (b *bound) stockRoundTrip(t *testing.T, wireName string, encoded []byte) *dynamicpb.Message {
	t.Helper()

	msg := b.message(t, wireName)
	require.NoError(t, proto.Unmarshal(encoded, msg), "protobuf-go cannot read %s: %x", wireName, encoded)

	again, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	require.NoError(t, err)
	sameBytesf(t, encoded, again, "protobuf-go encodes %s differently", wireName)

	return msg
}

// altMarshal encodes msg in a way that is valid protobuf and as unlike ours as it can be: fields
// in reverse order, repeated numbers unpacked or split over several packed fields, map entries in
// reverse order with the value before the key, zero values written out, a stale value before the
// real one, and unknown fields in between. A decoder must read it as the same value.
func altMarshal(r *rand.Rand, msg protoreflect.Message) []byte {
	var b []byte

	fields := msg.Descriptor().Fields()
	for i := fields.Len() - 1; i >= 0; i-- {
		fd := fields.Get(i)
		b = appendUnknown(r, b)

		switch {
		case fd.IsMap():
			b = altMap(r, b, fd, msg.Get(fd).Map())
		case fd.IsList():
			b = altList(r, b, fd, msg.Get(fd).List())
		case fd.Message() != nil:
			if msg.Has(fd) || r.IntN(2) == 0 {
				b = protowire.AppendTag(b, fd.Number(), protowire.BytesType)
				b = protowire.AppendBytes(b, altMarshal(r, msg.Get(fd).Message()))
			}
		default:
			if !msg.Has(fd) && r.IntN(2) == 0 {
				continue
			}

			if r.IntN(3) == 0 {
				// A stale value first: the last one wins.
				b = altScalar(b, fd, fd.Number(), fd.Default())
			}

			b = altScalar(b, fd, fd.Number(), msg.Get(fd))
		}
	}

	return appendUnknown(r, b)
}

// appendUnknown sometimes appends a field no schema in these tests has.
func appendUnknown(r *rand.Rand, b []byte) []byte {
	const unknown = 9000

	switch r.IntN(8) {
	case 0:
		b = protowire.AppendTag(b, unknown, protowire.VarintType)
		b = protowire.AppendVarint(b, r.Uint64())
	case 1:
		b = protowire.AppendTag(b, unknown+1, protowire.BytesType)
		b = protowire.AppendString(b, "unknown")
	case 2:
		b = protowire.AppendTag(b, unknown+2, protowire.Fixed32Type)
		b = protowire.AppendFixed32(b, r.Uint32())
	case 3:
		b = protowire.AppendTag(b, unknown+3, protowire.Fixed64Type)
		b = protowire.AppendFixed64(b, r.Uint64())
	}

	return b
}

func altList(r *rand.Rand, b []byte, fd protoreflect.FieldDescriptor, list protoreflect.List) []byte {
	if fd.Message() != nil || fd.Kind() == protoreflect.StringKind || fd.Kind() == protoreflect.BytesKind {
		for i := range list.Len() {
			b = altScalar(b, fd, fd.Number(), list.Get(i))
		}

		return b
	}

	// Numbers: some elements one to a field, the rest in packed runs of random length.
	for i := 0; i < list.Len(); {
		if r.IntN(2) == 0 {
			b = altScalar(b, fd, fd.Number(), list.Get(i))
			i++

			continue
		}

		var run []byte

		for n := 1 + r.IntN(4); n > 0 && i < list.Len(); n, i = n-1, i+1 {
			run = altValue(run, fd, list.Get(i))
		}

		b = protowire.AppendTag(b, fd.Number(), protowire.BytesType)
		b = protowire.AppendBytes(b, run)
	}

	return b
}

func altMap(r *rand.Rand, b []byte, fd protoreflect.FieldDescriptor, m protoreflect.Map) []byte {
	type entry struct {
		key   protoreflect.MapKey
		value protoreflect.Value
	}

	var entries []entry

	m.Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		entries = append(entries, entry{k, v})
		return true
	})

	// Range visits a map in no fixed order: sort, then reverse, to keep the test repeatable.
	slices.SortFunc(entries, func(x, y entry) int {
		return -compareKeys(x.key, y.key)
	})

	for _, e := range entries {
		var body []byte

		body = altScalar(body, fd.MapValue(), 2, e.value)
		body = appendUnknown(r, body)
		body = altScalar(body, fd.MapKey(), 1, e.key.Value())

		b = protowire.AppendTag(b, fd.Number(), protowire.BytesType)
		b = protowire.AppendBytes(b, body)
	}

	return b
}

func compareKeys(x, y protoreflect.MapKey) int {
	if s, ok := x.Interface().(string); ok {
		return cmpOrdered(s, y.String())
	}

	if u, ok := x.Interface().(uint64); ok {
		return cmpOrdered(u, y.Uint())
	}

	if u, ok := x.Interface().(uint32); ok {
		return cmpOrdered(uint64(u), y.Uint())
	}

	return cmpOrdered(x.Int(), y.Int())
}

func cmpOrdered[T int64 | uint64 | string](x, y T) int {
	switch {
	case x < y:
		return -1
	case x > y:
		return 1
	}

	return 0
}

// altScalar appends v as field num, with its tag.
func altScalar(b []byte, fd protoreflect.FieldDescriptor, num protowire.Number, v protoreflect.Value) []byte {
	switch fd.Kind() { //nolint:exhaustive // the kinds the schema uses
	case protoreflect.MessageKind:
		// A fixed seed: the nested message is shuffled the same way every time.
		nested := altMarshal(rand.New(rand.NewPCG(uint64(num), uint64(len(b)))), v.Message())
		b = protowire.AppendTag(b, num, protowire.BytesType)

		return protowire.AppendBytes(b, nested)
	case protoreflect.StringKind:
		return protowire.AppendString(protowire.AppendTag(b, num, protowire.BytesType), v.String())
	case protoreflect.BytesKind:
		return protowire.AppendBytes(protowire.AppendTag(b, num, protowire.BytesType), v.Bytes())
	case protoreflect.FloatKind:
		return altValue(protowire.AppendTag(b, num, protowire.Fixed32Type), fd, v)
	case protoreflect.DoubleKind, protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind:
		return altValue(protowire.AppendTag(b, num, protowire.Fixed64Type), fd, v)
	default:
		return altValue(protowire.AppendTag(b, num, protowire.VarintType), fd, v)
	}
}

// altValue appends a number with no tag, as in a packed field.
func altValue(b []byte, fd protoreflect.FieldDescriptor, v protoreflect.Value) []byte {
	switch fd.Kind() { //nolint:exhaustive // the kinds the schema uses
	case protoreflect.BoolKind:
		if v.Bool() {
			return protowire.AppendVarint(b, 1)
		}

		return protowire.AppendVarint(b, 0)
	case protoreflect.Sint32Kind, protoreflect.Sint64Kind:
		return protowire.AppendVarint(b, protowire.EncodeZigZag(v.Int()))
	case protoreflect.Uint32Kind, protoreflect.Uint64Kind:
		return protowire.AppendVarint(b, v.Uint())
	case protoreflect.FloatKind:
		return protowire.AppendFixed32(b, math.Float32bits(float32(v.Float())))
	case protoreflect.DoubleKind:
		return protowire.AppendFixed64(b, math.Float64bits(v.Float()))
	case protoreflect.Fixed64Kind:
		return protowire.AppendFixed64(b, v.Uint())
	case protoreflect.Sfixed64Kind:
		return protowire.AppendFixed64(b, uint64(v.Int()))
	default:
		panic(fmt.Sprintf("altValue: unexpected kind %s", fd.Kind()))
	}
}

// schemaEntry returns the core's entry for a registered Go type.
func (b *bound) schemaEntry(t testing.TB, typ reflect.Type) *cardinal.SchemaEntry {
	t.Helper()

	for i := range b.entries {
		if b.entries[i].Type == typ {
			return &b.entries[i]
		}
	}

	require.FailNow(t, "not a registered type", typ.String())

	return nil
}
