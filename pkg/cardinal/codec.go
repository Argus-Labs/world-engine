package cardinal

import (
	"bytes"
	"cmp"
	"encoding"
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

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

// TypeName resolves the wire/snapshot name for a registered value type T.
// Pointer and interface types are rejected so value semantics stay compile-time consistent.
// If T implements Named with a value receiver, its Name() is used; implementing Name() only on *T
// is rejected to prevent silent fallback to the Go type name.
func typeName[T any]() (string, error) {
	return resolveTypeName[T](false)
}

// EventTypeName resolves the registration name for an event type T. Unlike components and commands,
// an event that implements Named may derive its name per instance (returning "" on the zero value).
func eventTypeName[T any]() (string, error) {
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
func valueName(v any) (string, error) {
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

// structCacheTag gives cardinal's encoders and decoders their own msgpack struct field cache. msgpack
// caches each struct's field codecs on first use, keyed by struct type and custom struct tag, and
// later registrations do not replace them. A direct msgpack call by game code fills the cache for
// the default tag, so cardinal uses a tag no field carries: field names and options still come from
// the msgpack tag, but the cache is filled only by cardinal, after prepare registers its codecs.
const structCacheTag = "_cardinal"

// Serialize encodes a payload as MessagePack. Equal payloads encode to equal bytes, maps included.
func serializeValue(v any) ([]byte, error) {
	if v == nil {
		return nil, eris.New("failed to serialize: value is nil")
	}

	prepare(reflect.TypeOf(v))

	var buf bytes.Buffer

	enc := msgpack.GetEncoder()
	enc.Reset(&buf)
	enc.SetCustomStructTag(structCacheTag)
	err := enc.Encode(v)
	msgpack.PutEncoder(enc)

	if err != nil {
		return nil, eris.Wrap(err, "failed to serialize")
	}

	return buf.Bytes(), nil
}

// Deserialize replaces the target with a freshly decoded value. The target must be a non-nil
// pointer. Missing fields start at zero; failed decoding leaves the target unchanged.
func deserializeValue(data []byte, v any) (err error) {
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

	dec := msgpack.GetDecoder()
	dec.Reset(bytes.NewReader(data))
	dec.SetCustomStructTag(structCacheTag)
	err = dec.Decode(fresh.Interface())
	msgpack.PutDecoder(dec)

	if err != nil {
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
// prepare it then. Its result does not depend on whether game code encoded or decoded T with
// msgpack directly before: cardinal keeps its own struct field cache (see structCacheTag) and
// replaces the pointer codecs msgpack caches.
func registerCodec[T any]() {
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

// registerTypes gives [time.Time] the decoder decodeTime, every float type in t, including named
// ones such as `type Meters float32`, the decoder decodeFloat, every integer type the decoder
// decodeInteger, and every map type the encoder encodeSortedMap. msgpack matches registered codecs
// by exact type, so each named type needs its own registration. It walks unexported fields too, to
// reach the element types of an immutable.Slice or immutable.Map. A type with its own codec keeps
// it, since a registered one would take precedence over it.
//
// Every pointer type gets encodePointer and decodePointer. msgpack's own pointer codecs capture
// their element's codec when first built, so one built by a direct msgpack call before this
// registration would keep the element's old codec.
func registerTypes(t reflect.Type, seen map[reflect.Type]bool) {
	if t == nil || seen[t] {
		return
	}

	seen[t] = true

	if t == reflect.TypeFor[time.Time]() {
		msgpack.Register(time.Time{}, nil, decodeTime)
		return
	}

	switch t.Kind() { //nolint:exhaustive // Other kinds hold no number or map.
	case reflect.Float32, reflect.Float64:
		if !decodesItself(t) {
			msgpack.Register(reflect.Zero(t).Interface(), nil, decodeFloat)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if !decodesItself(t) {
			msgpack.Register(reflect.Zero(t).Interface(), nil, decodeInteger)
		}
	case reflect.Pointer:
		msgpack.Register(reflect.Zero(t).Interface(), encodePointer, decodePointer)
		registerTypes(t.Elem(), seen)
	case reflect.Slice, reflect.Array:
		registerTypes(t.Elem(), seen)
	case reflect.Map:
		// A map type with its own encoder keeps it, even one with a pointer receiver.
		if !encodesItself(t) && !encodesItself(reflect.PointerTo(t)) {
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

// msgpackTimeExtID is the MessagePack timestamp extension type, which msgpack encodes a
// [time.Time] as.
const msgpackTimeExtID = -1

// decodeTime decodes a MessagePack timestamp, or nil as the zero time, as a [time.Time] in UTC.
// msgpack on its own decodes into [time.Local], so a restored time would depend on the host's time
// zone: Hour() would change, and == would no longer match the time that was stored. Like any
// decoded time, it has no monotonic clock reading.
func decodeTime(d *msgpack.Decoder, v reflect.Value) error {
	c, err := d.PeekCode()
	if err != nil {
		return err
	}

	if c == msgpcode.Nil {
		v.Set(reflect.ValueOf(time.Time{}))
		return d.DecodeNil()
	}

	extID, extLen, err := d.DecodeExtHeader()
	if err != nil {
		return err
	}

	if extID != msgpackTimeExtID {
		return eris.Errorf("got extension type %d for a time, want %d", extID, msgpackTimeExtID)
	}

	var b [12]byte

	var tm time.Time

	switch extLen {
	case 4: // timestamp 32: seconds
		if err := d.ReadFull(b[:4]); err != nil {
			return err
		}

		tm = time.Unix(int64(binary.BigEndian.Uint32(b[:4])), 0)
	case 8: // timestamp 64: 30-bit nanoseconds, then 34-bit seconds
		if err := d.ReadFull(b[:8]); err != nil {
			return err
		}

		n := binary.BigEndian.Uint64(b[:8])
		tm = time.Unix(int64(n&(1<<34-1)), int64(n>>34))
	case 12: // timestamp 96: 32-bit nanoseconds, then 64-bit seconds
		if err := d.ReadFull(b[:]); err != nil {
			return err
		}

		sec := int64(binary.BigEndian.Uint64(b[4:])) //nolint:gosec // the format stores seconds as int64
		tm = time.Unix(sec, int64(binary.BigEndian.Uint32(b[:4])))
	default:
		return eris.Errorf("invalid timestamp length %d", extLen)
	}

	v.Set(reflect.ValueOf(tm.UTC()))

	return nil
}

// encodePointer encodes what a pointer points to, or nil. It looks up the element's codec on each
// call rather than capturing it.
func encodePointer(e *msgpack.Encoder, v reflect.Value) error {
	if v.IsNil() {
		return e.EncodeNil()
	}

	return e.EncodeValue(v.Elem())
}

// decodePointer decodes nil as a nil pointer, and anything else into the element it points to,
// allocating one first if needed. It looks up the element's codec on each call rather than
// capturing it.
func decodePointer(d *msgpack.Decoder, v reflect.Value) error {
	c, err := d.PeekCode()
	if err != nil {
		return err
	}

	if c == msgpcode.Nil {
		v.Set(reflect.Zero(v.Type()))
		return d.DecodeNil()
	}

	if v.IsNil() {
		v.Set(reflect.New(v.Type().Elem()))
	}

	return d.DecodeValue(v.Elem())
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
	if !encodesItself(keyType) && !encodesItself(reflect.PointerTo(keyType)) {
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
	keys.SetCustomStructTag(structCacheTag)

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
func decodesItself(t reflect.Type) bool {
	_, ok := decoderMethod(t)
	return ok
}

// EncodesItself reports whether msgpack would encode a t value through one of t's own methods.
func encodesItself(t reflect.Type) bool {
	_, ok := encoderMethod(t)
	return ok
}

// EncoderMethod returns the name of the method msgpack calls to encode a t value. msgpack takes the
// first interface t implements, in this order.
func encoderMethod(t reflect.Type) (string, bool) {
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
func decoderMethod(t reflect.Type) (string, bool) {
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
func encodesOnlyByPointer(t reflect.Type) bool {
	return t.Kind() != reflect.Pointer && !encodesItself(t) && encodesItself(reflect.PointerTo(t))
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
