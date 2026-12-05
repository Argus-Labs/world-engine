package golden

import (
	"fmt"
	"reflect"
	"strconv"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// jsonWriter writes canonical JSON. It keeps track of nothing: the caller writes the commas.
type jsonWriter struct {
	out  []byte
	lock *wire.Lock
}

const hexDigits = "0123456789abcdef"

func (w *jsonWriter) String() string { return string(w.out) }

func (w *jsonWriter) raw(s string) { w.out = append(w.out, s...) }

// quote writes s as a JSON string, escaping only what the format must.
func (w *jsonWriter) quote(s string) {
	w.out = append(w.out, '"')

	for i := range len(s) {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			w.out = append(w.out, '\\', c)
		case c < 0x20:
			w.out = append(w.out, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
		default:
			w.out = append(w.out, c)
		}
	}

	w.out = append(w.out, '"')
}

// quoted returns s as a JSON string.
func quoted(s string) string {
	var w jsonWriter

	w.quote(s)

	return w.String()
}

func (w *jsonWriter) hex(b []byte) {
	w.out = append(w.out, '"')

	for _, c := range b {
		w.out = append(w.out, hexDigits[c>>4], hexDigits[c&0xf])
	}

	w.out = append(w.out, '"')
}

// message writes a value of a lock type: a struct, or a registered type that is not a struct,
// which the wire carries as a message with the one field Value.
func (w *jsonWriter) message(t *wire.Type, v reflect.Value) {
	w.raw("{")

	for i, f := range t.Fields {
		if i > 0 {
			w.raw(",")
		}

		w.quote(f.Name)
		w.raw(":")

		if v.Kind() == reflect.Struct && !isCollection(v.Type()) {
			w.value(f.Type, v.FieldByName(f.Name))
		} else {
			w.value(f.Type, v)
		}
	}

	w.raw("}")
}

// isCollection reports whether a Go type is a cardinal.List or cardinal.Map, which are structs
// in Go and collections on the wire.
func isCollection(t reflect.Type) bool {
	return t.PkgPath() == wire.ImmutablePkgPath()
}

// value writes a value of a field type.
func (w *jsonWriter) value(r wire.TypeRef, v reflect.Value) {
	switch r.Kind {
	case wire.RefBool:
		w.out = strconv.AppendBool(w.out, v.Bool())
	case wire.RefSint32:
		w.out = strconv.AppendInt(w.out, v.Int(), 10)
	case wire.RefUint32:
		w.out = strconv.AppendUint(w.out, v.Uint(), 10)
	case wire.RefSint64, wire.RefFixed:
		w.raw(`"` + strconv.FormatInt(v.Int(), 10) + `"`)
	case wire.RefUint64, wire.RefEntity:
		w.raw(`"` + strconv.FormatUint(v.Uint(), 10) + `"`)
	case wire.RefFloat:
		w.out = fmt.Appendf(w.out, `"f32:%08x"`, wire.Float32Bits(float32(v.Float())))
	case wire.RefDouble:
		w.out = fmt.Appendf(w.out, `"f64:%016x"`, wire.Float64Bits(v.Float()))
	case wire.RefString:
		w.quote(v.String())
	case wire.RefBytes:
		w.hex(bytesOf(v))
	case wire.RefStruct:
		t, _ := w.lock.Type(r.Name)
		w.message(t, v)
	case wire.RefList, wire.RefArray:
		w.list(*r.Elem, v)
	case wire.RefMap:
		w.mapOf(r, v)
	}
}

// bytesOf returns the bytes of a byte array or a List of bytes.
func bytesOf(v reflect.Value) []byte {
	if v.Kind() == reflect.Array {
		out := make([]byte, v.Len())
		for i := range out {
			out[i] = byte(v.Index(i).Uint()) //nolint:gosec // G115: the element is a byte
		}

		return out
	}

	list, _ := reflect.TypeAssert[cardinal.List[byte]](v)

	out := make([]byte, 0, list.Len())
	for c := range list.Values() {
		out = append(out, c)
	}

	return out
}

func (w *jsonWriter) list(elem wire.TypeRef, v reflect.Value) {
	w.raw("[")

	if v.Kind() == reflect.Array {
		for i := range v.Len() {
			if i > 0 {
				w.raw(",")
			}

			w.value(elem, v.Index(i))
		}
	} else {
		first := true

		for _, item := range v.MethodByName("All").Call(nil)[0].Seq2() {
			if !first {
				w.raw(",")
			}

			first = false

			w.value(elem, item)
		}
	}

	w.raw("]")
}

// mapOf writes a Map as an object whose members are in ascending key order, which is the order
// the shard writes and iterates the entries in.
func (w *jsonWriter) mapOf(r wire.TypeRef, v reflect.Value) {
	w.raw("{")

	first := true

	for key, value := range v.MethodByName("All").Call(nil)[0].Seq2() {
		if !first {
			w.raw(",")
		}

		first = false

		switch r.Key.Kind { //nolint:exhaustive // the lock allows no other key type
		case wire.RefString:
			w.quote(key.String())
		case wire.RefSint32, wire.RefSint64, wire.RefFixed:
			w.raw(`"` + strconv.FormatInt(key.Int(), 10) + `"`)
		default:
			w.raw(`"` + strconv.FormatUint(key.Uint(), 10) + `"`)
		}

		w.raw(":")
		w.value(*r.Elem, value)
	}

	w.raw("}")
}
