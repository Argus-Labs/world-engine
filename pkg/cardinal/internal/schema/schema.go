package schema

import (
	"bytes"
	"cmp"
	"encoding"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/rotisserie/eris"
	// vmihailenco/msgpack rather than shamaton/msgpack or ugorji/go/codec:
	//   - immutable.Slice[T] and immutable.Map[K, V] hide their items, so they must encode themselves.
	//     vmihailenco calls its EncodeMsgpack/DecodeMsgpack for every T; shamaton's hook registers one
	//     exact type, and its decoder never learns the target type.
	//   - msgpack.Register can replace the decoder of a built-in type such as float32.
	//   - omitempty respects IsZero, so an empty Slice is left out.
	//   - ugorji/go/codec can encode Slice[T] too, but it ships every other format (~5x binary size).
	//   - No release since 2023 is acceptable: the MessagePack spec has not changed since 2017, and
	//     at ~4.5k lines the library is small enough to fork if it ever needs a fix.
	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

// maxNestingDepth bounds how deeply arrays and maps may nest in decoded input. msgpack recurses once
// per level, including when it skips an unknown field, so a small payload of nested arrays can
// overflow the stack, a fatal error that recover cannot catch. 10,000 matches the limit in
// protobuf-go (protowire.DefaultRecursionLimit) and Go's encoding/json, encoding/xml and
// encoding/gob, the last two added after stack exhaustion CVEs (CVE-2022-30633, CVE-2022-30635).
const maxNestingDepth = 10000

// Named is optionally implemented by components, commands, events, and system events to supply a
// wire or snapshot name independent of the Go type name. When omitted, the Go type name is used.
type Named interface {
	Name() string
}

// Serializable is kept as an alias for Named.
type Serializable = Named

// TypeName resolves the wire/snapshot name for a registered value type T.
// Pointer and interface types are rejected so value semantics stay compile-time consistent.
// If T implements Named with a value receiver, its Name() is used; implementing Name() only on *T
// is rejected to prevent silent fallback to the Go type name.
func TypeName[T any]() (string, error) {
	return resolveTypeName[T](false)
}

// EventTypeName resolves the registration name for an event type T. Unlike components and commands,
// an event that implements Named may derive its name per instance (returning "" on the zero value).
func EventTypeName[T any]() (string, error) {
	return resolveTypeName[T](true)
}

func resolveTypeName[T any](allowEmptyNamed bool) (string, error) {
	typ := reflect.TypeFor[T]()
	if typ == nil {
		return "", eris.New("type cannot be an interface")
	}

	if typ.Kind() == reflect.Pointer {
		return "", eris.Errorf("pointer type %v cannot be registered; register value type %v instead", typ, typ.Elem())
	}

	if typ.Kind() == reflect.Interface {
		return "", eris.Errorf("interface type %v cannot be registered; register a concrete type", typ)
	}

	namedType := reflect.TypeFor[Named]()
	if !typ.Implements(namedType) && reflect.PointerTo(typ).Implements(namedType) {
		return "", eris.Errorf("type %v implements Name() with a pointer receiver; use a value receiver", typ)
	}

	var zero T
	if named, ok := any(zero).(Named); ok {
		name := named.Name()
		if name == "" && !allowEmptyNamed {
			return "", eris.Errorf("type %v returned an empty Name()", typ)
		}

		return name, nil
	}

	if typ.Name() == "" {
		return "", eris.Errorf("anonymous type %v has no name; define a named type or implement Name() string", typ)
	}

	if strings.Contains(typ.Name(), "[") {
		return "", eris.Errorf(
			"generic type %v must implement Name() string so its wire/snapshot name does not depend on full package paths",
			typ,
		)
	}

	return typ.Name(), nil
}

// ValueName returns the wire name of a concrete value: its Name() if it implements Named, otherwise
// its Go type name (requiring a named non-generic struct). Pointer values are rejected; callers
// should pass values.
func ValueName(v any) (string, error) {
	if v == nil {
		return "", eris.New("value is nil")
	}

	typ := reflect.TypeOf(v)
	if typ.Kind() == reflect.Pointer {
		return "", eris.Errorf("pointer value %v is not allowed; pass value type %v instead", typ, typ.Elem())
	}

	if named, ok := v.(Named); ok {
		name := named.Name()
		if name == "" {
			return "", eris.Errorf("value of type %v returned an empty Name()", typ)
		}

		return name, nil
	}

	if typ.Kind() != reflect.Struct {
		return "", eris.Errorf("value of type %v is not a struct; pass a named struct or implement Name() string", typ)
	}

	if typ.Name() == "" {
		return "", eris.Errorf("anonymous value of type %v has no name; implement Name() string", typ)
	}

	if strings.Contains(typ.Name(), "[") {
		return "", eris.Errorf(
			"generic value %v must implement Name() string so its wire name does not depend on full package paths",
			typ,
		)
	}

	return typ.Name(), nil
}

// Serialize encodes a payload as MessagePack. Equal payloads encode to equal bytes, maps included.
func Serialize(v any) ([]byte, error) {
	if v == nil {
		return nil, eris.New("failed to serialize: value is nil")
	}

	prepare(reflect.TypeOf(v))

	data, err := msgpack.Marshal(v)
	if err != nil {
		return nil, eris.Wrap(err, "failed to serialize")
	}

	return data, nil
}

// Deserialize replaces the target with a freshly decoded value. The target must be a non-nil
// pointer. Missing fields start at zero; failed decoding leaves the target unchanged.
func Deserialize(data []byte, v any) (err error) {
	defer func() {
		// Keep malformed input and custom decoder panics at the serialization boundary.
		if r := recover(); r != nil {
			err = eris.Wrap(fmt.Errorf("panic: %v", r), "failed to deserialize")
		}
	}()

	target := reflect.ValueOf(v)
	if target.Kind() != reflect.Pointer || target.IsNil() {
		return eris.New("failed to deserialize: target must be a non-nil pointer")
	}

	if err := checkNesting(data); err != nil {
		return eris.Wrap(err, "failed to deserialize")
	}

	prepare(target.Elem().Type())

	fresh := reflect.New(target.Elem().Type())
	if err := msgpack.Unmarshal(data, fresh.Interface()); err != nil {
		return eris.Wrap(err, "failed to deserialize")
	}

	target.Elem().Set(fresh.Elem())

	return nil
}

// checkNesting returns an error if data nests arrays and maps deeper than maxNestingDepth. It keeps
// its own stack instead of recursing, so the check itself cannot overflow.
func checkNesting(data []byte) error {
	d := msgpack.NewDecoder(bytes.NewReader(data))

	left := []int{1} // values still to read in each open array or map, outermost first
	for len(left) > 0 {
		top := len(left) - 1
		if left[top] == 0 {
			left = left[:top]
			continue
		}

		left[top]--

		c, err := d.PeekCode()
		if err != nil {
			return err
		}

		var n int

		switch {
		case msgpcode.IsFixedArray(c) || c == msgpcode.Array16 || c == msgpcode.Array32:
			n, err = d.DecodeArrayLen()
		case msgpcode.IsFixedMap(c) || c == msgpcode.Map16 || c == msgpcode.Map32:
			n, err = d.DecodeMapLen()
			n *= 2 // a key and a value per entry
		default:
			// Anything else holds no nested values, so skipping it does not recurse.
			if err := d.Skip(); err != nil {
				return err
			}

			continue
		}

		if err != nil {
			return err
		}

		if len(left) > maxNestingDepth {
			return eris.Errorf("nesting exceeds %d levels", maxNestingDepth)
		}

		left = append(left, n)
	}

	return nil
}

// Register prepares T's codecs ahead of its first Serialize or Deserialize, which would otherwise
// prepare it then. Call it before encoding or decoding T with msgpack directly: msgpack caches a
// struct's field codecs on first use, and later registrations do not replace them.
func Register[T any]() {
	prepare(reflect.TypeFor[T]())
}

//nolint:gochecknoglobals // msgpack's codec registry is global too, so what is registered must be.
var (
	preparedMu sync.Mutex
	prepared   sync.Map // reflect.Type to struct{}, stored once its codecs are registered
)

// prepare registers t's codecs once. A type counts as prepared only after registration finishes, so
// a concurrent first Serialize cannot encode t, and cache its field encoders, before then.
func prepare(t reflect.Type) {
	if _, ok := prepared.Load(t); ok {
		return
	}

	preparedMu.Lock()
	defer preparedMu.Unlock()

	if _, ok := prepared.Load(t); !ok {
		registerTypes(t, make(map[reflect.Type]bool))
		prepared.Store(t, struct{}{})
	}
}

// registerTypes gives every float type in t, including named ones such as `type Meters float32`,
// the decoder decodeFloat, every integer type the decoder decodeInteger, and every map type the
// encoder encodeSortedMap. msgpack matches registered codecs by exact type, so each named type needs
// its own registration. It walks unexported fields too, to reach the element types of an
// immutable.Slice or immutable.Map. A type with its own codec keeps it, since a registered one would
// take precedence over it.
func registerTypes(t reflect.Type, seen map[reflect.Type]bool) {
	if t == nil || seen[t] {
		return
	}

	seen[t] = true
	switch t.Kind() { //nolint:exhaustive // Other kinds hold no number or map.
	case reflect.Float32, reflect.Float64:
		if !DecodesItself(t) {
			msgpack.Register(reflect.Zero(t).Interface(), nil, decodeFloat)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if !DecodesItself(t) {
			msgpack.Register(reflect.Zero(t).Interface(), nil, decodeInteger)
		}
	case reflect.Pointer, reflect.Slice, reflect.Array:
		registerTypes(t.Elem(), seen)
	case reflect.Map:
		// A map type with its own encoder keeps it, even one with a pointer receiver.
		if !EncodesItself(t) && !EncodesItself(reflect.PointerTo(t)) {
			msgpack.Register(reflect.Zero(t).Interface(), encodeSortedMap, nil)
		}

		registerTypes(t.Key(), seen)
		registerTypes(t.Elem(), seen)
	case reflect.Struct:
		for f := range t.Fields() {
			registerTypes(f.Type, seen)
		}
	}
}

// encodeSortedMap encodes a map with its entries ordered deterministically by key, so equal maps
// encode to equal bytes. String and integer keys sort directly without encoding each key twice;
// other key kinds fall back to comparing their MessagePack bytes.
func encodeSortedMap(e *msgpack.Encoder, v reflect.Value) error {
	if v.IsNil() {
		return e.EncodeNil()
	}

	n := v.Len()
	if err := e.EncodeMapLen(n); err != nil {
		return err
	}

	if n == 0 {
		return nil
	}

	keyType := v.Type().Key()
	if !EncodesItself(keyType) && !EncodesItself(reflect.PointerTo(keyType)) {
		switch keyType.Kind() { //nolint:exhaustive // Other key kinds use encoded-byte fallback.
		case reflect.String:
			return encodeSortedStringMap(e, v, n)
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return encodeSortedIntMap(e, v, n)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return encodeSortedUintMap(e, v, n)
		}
	}

	return encodeSortedGenericMap(e, v, n)
}

func encodeSortedStringMap(e *msgpack.Encoder, v reflect.Value, n int) error {
	type entry struct {
		key   string
		value reflect.Value
	}

	entries := make([]entry, 0, n)
	for iter := v.MapRange(); iter.Next(); {
		entries = append(entries, entry{key: iter.Key().String(), value: iter.Value()})
	}

	slices.SortFunc(entries, func(a, b entry) int { return cmp.Compare(a.key, b.key) })

	for _, en := range entries {
		if err := e.EncodeString(en.key); err != nil {
			return err
		}

		if err := e.EncodeValue(en.value); err != nil {
			return err
		}
	}

	return nil
}

func encodeSortedIntMap(e *msgpack.Encoder, v reflect.Value, n int) error {
	type entry struct {
		key   int64
		value reflect.Value
	}

	entries := make([]entry, 0, n)
	for iter := v.MapRange(); iter.Next(); {
		entries = append(entries, entry{key: iter.Key().Int(), value: iter.Value()})
	}

	slices.SortFunc(entries, func(a, b entry) int { return cmp.Compare(a.key, b.key) })

	for _, en := range entries {
		if err := e.EncodeInt(en.key); err != nil {
			return err
		}

		if err := e.EncodeValue(en.value); err != nil {
			return err
		}
	}

	return nil
}

func encodeSortedUintMap(e *msgpack.Encoder, v reflect.Value, n int) error {
	type entry struct {
		key   uint64
		value reflect.Value
	}

	entries := make([]entry, 0, n)
	for iter := v.MapRange(); iter.Next(); {
		entries = append(entries, entry{key: iter.Key().Uint(), value: iter.Value()})
	}

	slices.SortFunc(entries, func(a, b entry) int { return cmp.Compare(a.key, b.key) })

	for _, en := range entries {
		if err := e.EncodeUint(en.key); err != nil {
			return err
		}

		if err := e.EncodeValue(en.value); err != nil {
			return err
		}
	}

	return nil
}

func encodeSortedGenericMap(e *msgpack.Encoder, v reflect.Value, n int) error {
	type entry struct {
		key   msgpack.RawMessage
		value reflect.Value
	}

	entries := make([]entry, 0, n)

	var buf bytes.Buffer

	keys := msgpack.NewEncoder(&buf)
	for iter := v.MapRange(); iter.Next(); {
		buf.Reset()

		if err := keys.EncodeValue(iter.Key()); err != nil {
			return err
		}

		entries = append(entries, entry{key: bytes.Clone(buf.Bytes()), value: iter.Value()})
	}

	slices.SortFunc(entries, func(a, b entry) int { return bytes.Compare(a.key, b.key) })

	for _, en := range entries {
		if err := e.Encode(en.key); err != nil {
			return err
		}

		if err := e.EncodeValue(en.value); err != nil {
			return err
		}
	}

	return nil
}

// DecodesItself reports whether msgpack would decode t through one of its own methods.
func DecodesItself(t reflect.Type) bool {
	_, ok := DecoderMethod(t)
	return ok
}

// EncodesItself reports whether msgpack would encode a t value through one of t's own methods.
func EncodesItself(t reflect.Type) bool {
	_, ok := EncoderMethod(t)
	return ok
}

// EncoderMethod returns the name of the method msgpack calls to encode a t value. msgpack takes the
// first interface t implements, in this order.
func EncoderMethod(t reflect.Type) (string, bool) {
	switch {
	case t.Implements(reflect.TypeFor[msgpack.CustomEncoder]()):
		return "EncodeMsgpack", true
	case t.Implements(reflect.TypeFor[msgpack.Marshaler]()):
		return "MarshalMsgpack", true
	case t.Implements(reflect.TypeFor[encoding.BinaryMarshaler]()):
		return "MarshalBinary", true
	case t.Implements(reflect.TypeFor[encoding.TextMarshaler]()):
		return "MarshalText", true
	}

	return "", false
}

// DecoderMethod returns the name of the method msgpack calls to decode into a t. msgpack looks on t
// first and then on *t, taking the first interface each implements, in this order.
func DecoderMethod(t reflect.Type) (string, bool) {
	for _, r := range []reflect.Type{t, reflect.PointerTo(t)} {
		switch {
		case r.Implements(reflect.TypeFor[msgpack.CustomDecoder]()):
			return "DecodeMsgpack", true
		case r.Implements(reflect.TypeFor[msgpack.Unmarshaler]()):
			return "UnmarshalMsgpack", true
		case r.Implements(reflect.TypeFor[encoding.BinaryUnmarshaler]()):
			return "UnmarshalBinary", true
		case r.Implements(reflect.TypeFor[encoding.TextUnmarshaler]()):
			return "UnmarshalText", true
		}
	}

	return "", false
}

// EncodesOnlyByPointer reports whether t's encoding method has a pointer receiver. msgpack can call
// it only on an addressable value, so encoding a copy of t fails.
func EncodesOnlyByPointer(t reflect.Type) bool {
	return t.Kind() != reflect.Pointer && !EncodesItself(t) && EncodesItself(reflect.PointerTo(t))
}

// decodeFloat accepts any MessagePack number into a float32 or float64. Clients without a 32-bit
// float, such as the MCP tools feeding JSON numbers or C# models using double, send 64-bit floats,
// which msgpack rejects for float32 on its own. msgpack also reads integers through int64, so a
// uint64 above [math.MaxInt64] would turn negative. Values outside float32 range are rejected rather
// than becoming Inf.
func decodeFloat(d *msgpack.Decoder, v reflect.Value) error {
	c, err := d.PeekCode()
	if err != nil {
		return err
	}

	if c == msgpcode.Uint64 { // the only integer encoding that can exceed math.MaxInt64
		n, err := d.DecodeUint64()
		if err != nil {
			return err
		}

		v.SetFloat(float64(n)) // at most about 1.8e19, well within float32 range

		return nil
	}

	f, err := d.DecodeFloat64()
	if err != nil {
		return err
	}

	if v.OverflowFloat(f) { // only a float32 can overflow; Inf and NaN pass through
		return eris.Errorf("%v overflows float32", f)
	}

	v.SetFloat(f)

	return nil
}

// decodeInteger decodes any MessagePack integer into an integer type, rejecting values outside its
// range. msgpack on its own truncates them, so a uint8 would take 256 as 0 and -1 as 255.
func decodeInteger(d *msgpack.Decoder, v reflect.Value) error {
	c, err := d.PeekCode()
	if err != nil {
		return err
	}

	if c == msgpcode.Uint64 { // the only integer encoding that can exceed math.MaxInt64
		n, err := d.DecodeUint64()
		if err != nil {
			return err
		}

		switch {
		case v.CanUint() && !v.OverflowUint(n):
			v.SetUint(n)
		case v.CanInt() && n <= math.MaxInt64 && !v.OverflowInt(int64(n)):
			v.SetInt(int64(n))
		default:
			return eris.Errorf("%d is out of range for %s", n, v.Type())
		}

		return nil
	}

	n, err := d.DecodeInt64()
	if err != nil {
		return err
	}

	switch {
	case v.CanInt() && !v.OverflowInt(n):
		v.SetInt(n)
	case v.CanUint() && n >= 0 && !v.OverflowUint(uint64(n)):
		v.SetUint(uint64(n))
	default:
		return eris.Errorf("%d is out of range for %s", n, v.Type())
	}

	return nil
}
