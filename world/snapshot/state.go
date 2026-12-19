package snapshot

import (
	"bytes"
	"cmp"
	"encoding"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/argus-labs/world-engine/world"
)

const (
	stateMagicBytes     = "WSS1"
	stateHeaderSize     = 4 + 4 + 4 + 4 // magic + version + stateLen + partCount
	partLenSize         = 4
	maxStateDepth       = 64
	decodeChunkCap      = 4096
	msgpackNilCode      = 0xc0
	msgpackEmptyMapCode = 0x80
)

// ErrVersionMismatch reports a state snapshot whose version differs from expectedVersion.
var ErrVersionMismatch = errors.New("snapshot: state version mismatch")

// Part is a self-framing snapshot component (such as *bag.Bag or *physics.Space) encoded alongside
// plain Go state by [EncodeState] and restored by [DecodeState].
type Part interface {
	Encode(w io.Writer) error
	Decode(r io.Reader) error
}

// EncodeState writes a deterministic framed snapshot containing version, plain Go state, and zero
// or more [Part] payloads, sealed with a CRC-32C trailer, to w.
//
// Plain Go structs are encoded by exported field name (unexported fields and fields tagged
// `msgpack:"-"` are skipped), Go maps are encoded with deterministically sorted keys at every
// nesting depth, and *world.Map values preserve exact insertion order. Types implementing
// msgpack.CustomEncoder, msgpack.Marshaler, [encoding.BinaryMarshaler], or
// [encoding.TextMarshaler] use their custom encoding.
func EncodeState(w io.Writer, version uint32, state any, parts ...Part) error {
	if w == nil {
		return errors.New("snapshot: nil writer")
	}

	stateBytes, err := encodeStatePayload(state)
	if err != nil {
		return fmt.Errorf("snapshot: encode state: %w", err)
	}

	if uint64(len(stateBytes)) > math.MaxUint32 {
		return fmt.Errorf("snapshot: state payload too large (%d bytes)", len(stateBytes))
	}

	if uint64(len(parts)) > math.MaxUint32 {
		return fmt.Errorf("snapshot: too many parts (%d)", len(parts))
	}

	partPayloads, totalPartsBytes, err := encodeParts(parts)
	if err != nil {
		return err
	}

	total := stateHeaderSize + len(stateBytes) + totalPartsBytes + crcSize
	out := make([]byte, 0, total)

	out = append(out, stateMagicBytes...)
	out = binary.LittleEndian.AppendUint32(out, version)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(stateBytes))) //nolint:gosec // G115: bounds checked above
	out = binary.LittleEndian.AppendUint32(out, uint32(len(parts)))      //nolint:gosec // G115: bounds checked above
	out = append(out, stateBytes...)

	for _, p := range partPayloads {
		//nolint:gosec // G115: bounds checked in encodeParts
		out = binary.LittleEndian.AppendUint32(out, uint32(len(p)))
		out = append(out, p...)
	}

	sum := crc32.Checksum(out, castagnoliTable())
	out = binary.LittleEndian.AppendUint32(out, sum)

	_, err = w.Write(out)

	return err
}

// DecodeState verifies and restores a snapshot written by [EncodeState] from r.
//
// It checks the CRC-32C trailer, magic header, version equality against expectedVersion, and exact
// part count before mutating state or any [Part]. When state is non-nil it must be a non-nil
// pointer. Existing unexported fields on state (and nested structs) are preserved untouched,
// pre-allocated *world.Map fields keep their pointer identity while stale entries are cleared, and
// Go maps and slices are replaced without retaining stale elements.
func DecodeState(r io.Reader, expectedVersion uint32, state any, parts ...Part) error {
	if r == nil {
		return errors.New("snapshot: nil reader")
	}

	if err := validateDecodeTargets(state, parts); err != nil {
		return err
	}

	raw, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("snapshot: read state: %w", err)
	}

	stateBytes, partSlices, err := parseStateFrame(raw, expectedVersion, len(parts))
	if err != nil {
		return err
	}

	if err := decodeStatePayload(stateBytes, state); err != nil {
		return fmt.Errorf("snapshot: decode state: %w", err)
	}

	for i, p := range parts {
		if err := p.Decode(bytes.NewReader(partSlices[i])); err != nil {
			return fmt.Errorf("snapshot: decode part %d: %w", i, err)
		}
	}

	return nil
}

func encodeParts(parts []Part) ([][]byte, int, error) {
	if len(parts) == 0 {
		return nil, 0, nil
	}

	payloads := make([][]byte, len(parts))
	total := 0

	for i, p := range parts {
		if isNilPart(p) {
			return nil, 0, fmt.Errorf("snapshot: nil part at index %d", i)
		}

		var buf bytes.Buffer
		if err := p.Encode(&buf); err != nil {
			return nil, 0, fmt.Errorf("snapshot: encode part %d: %w", i, err)
		}

		b := buf.Bytes()
		if uint64(len(b)) > math.MaxUint32 {
			return nil, 0, fmt.Errorf("snapshot: part %d payload too large (%d bytes)", i, len(b))
		}

		payloads[i] = b
		total += partLenSize + len(b)
	}

	return payloads, total, nil
}

func validateDecodeTargets(state any, parts []Part) error {
	if state != nil {
		rv := reflect.ValueOf(state)
		if rv.Kind() != reflect.Pointer || rv.IsNil() {
			return fmt.Errorf("snapshot: decode state target must be a non-nil pointer, got %T", state)
		}
	}

	for i, p := range parts {
		if isNilPart(p) {
			return fmt.Errorf("snapshot: nil part at index %d", i)
		}
	}

	return nil
}

func isNilPart(p Part) bool {
	if p == nil {
		return true
	}

	rv := reflect.ValueOf(p)

	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

func parseStateFrame(raw []byte, expectedVersion uint32, wantParts int) ([]byte, [][]byte, error) {
	if len(raw) < stateHeaderSize+crcSize {
		return nil, nil, fmt.Errorf("%w: state snapshot too short (%d bytes)", ErrCorrupt, len(raw))
	}

	bodyEnd := len(raw) - crcSize
	wantCRC := binary.LittleEndian.Uint32(raw[bodyEnd:])
	gotCRC := crc32.Checksum(raw[:bodyEnd], castagnoliTable())

	if gotCRC != wantCRC {
		return nil, nil, fmt.Errorf("%w: state crc mismatch", ErrCorrupt)
	}

	if string(raw[:4]) != stateMagicBytes {
		return nil, nil, fmt.Errorf("%w: bad state magic", ErrCorrupt)
	}

	gotVersion := binary.LittleEndian.Uint32(raw[4:8])
	if gotVersion != expectedVersion {
		return nil, nil, fmt.Errorf("%w: got %d, want %d", ErrVersionMismatch, gotVersion, expectedVersion)
	}

	stateLen := uint64(binary.LittleEndian.Uint32(raw[8:12]))
	partCount := uint64(binary.LittleEndian.Uint32(raw[12:16]))

	if partCount != uint64(wantParts) { //nolint:gosec // G115: len(parts) is non-negative
		return nil, nil, fmt.Errorf("%w: part count mismatch: got %d, want %d", ErrCorrupt, partCount, wantParts)
	}

	pos := uint64(stateHeaderSize)
	bodyLimit := uint64(bodyEnd) //nolint:gosec // G115: len(raw) >= stateHeaderSize+crcSize guarantees bodyEnd >= 0

	if stateLen > bodyLimit-pos {
		return nil, nil, fmt.Errorf("%w: state length %d exceeds body", ErrCorrupt, stateLen)
	}

	stateBytes := raw[pos : pos+stateLen]
	pos += stateLen

	partSlices := make([][]byte, wantParts)

	for i := range wantParts {
		if partLenSize > bodyLimit-pos {
			return nil, nil, fmt.Errorf("%w: truncated part %d header", ErrCorrupt, i)
		}

		pLen := uint64(binary.LittleEndian.Uint32(raw[pos : pos+partLenSize]))
		pos += partLenSize

		if pLen > bodyLimit-pos {
			return nil, nil, fmt.Errorf("%w: part %d length %d exceeds body", ErrCorrupt, i, pLen)
		}

		partSlices[i] = raw[pos : pos+pLen]
		pos += pLen
	}

	if pos != bodyLimit {
		return nil, nil, fmt.Errorf("%w: trailing %d bytes after parts", ErrCorrupt, bodyLimit-pos)
	}

	return stateBytes, partSlices, nil
}

// -------------------------------------------------------------------------------------------------
// Deterministic MessagePack state encoder
// -------------------------------------------------------------------------------------------------

type stateEncoder struct {
	enc    *msgpack.Encoder
	fields map[reflect.Type][]stateField
}

func encodeStatePayload(state any) ([]byte, error) {
	if state == nil {
		return []byte{msgpackNilCode}, nil
	}

	var buf bytes.Buffer

	se := &stateEncoder{
		enc:    msgpack.NewEncoder(&buf),
		fields: make(map[reflect.Type][]stateField),
	}

	if err := se.encodeValue(reflect.ValueOf(state), 0); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func (se *stateEncoder) encodeValue(rv reflect.Value, depth int) error {
	if !rv.IsValid() {
		return se.enc.EncodeNil()
	}

	if depth > maxStateDepth {
		return errors.New("max nesting depth exceeded")
	}

	if rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return se.enc.EncodeNil()
		}

		return se.encodeValue(rv.Elem(), depth+1)
	}

	if handled, err := se.encodeSpecial(rv, depth); handled || err != nil {
		return err
	}

	if handled, err := se.encodeCustom(rv); handled || err != nil {
		return err
	}

	return se.encodeKind(rv, depth)
}

func (se *stateEncoder) encodeSpecial(rv reflect.Value, depth int) (bool, error) {
	t := rv.Type()

	if rv.Kind() == reflect.Pointer && isWorldMapType(t.Elem()) {
		if rv.IsNil() {
			return true, se.enc.EncodeNil()
		}

		return true, se.encodeWorldMap(rv, depth)
	}

	if rv.Kind() == reflect.Struct && isWorldMapType(t) {
		return true, se.encodeWorldMap(addressablePtr(rv), depth)
	}

	timeType := reflect.TypeFor[time.Time]()
	if t == timeType {
		tm, _ := reflect.TypeAssert[time.Time](rv)
		return true, se.enc.EncodeTime(tm)
	}

	if rv.Kind() == reflect.Pointer && t.Elem() == timeType {
		if rv.IsNil() {
			return true, se.enc.EncodeNil()
		}

		tm, _ := reflect.TypeAssert[time.Time](rv.Elem())

		return true, se.enc.EncodeTime(tm)
	}

	return false, nil
}

func (se *stateEncoder) encodeWorldMap(rv reflect.Value, depth int) error {
	type lenner interface {
		Len() int
	}

	mLen, ok := reflect.TypeAssert[lenner](rv)
	if !ok {
		return fmt.Errorf("world map %s missing Len", rv.Type())
	}

	if err := se.enc.EncodeMapLen(mLen.Len()); err != nil {
		return err
	}

	seq := rv.MethodByName("All").Call(nil)[0]
	for k, v := range seq.Seq2() {
		if err := se.encodeValue(k, depth+1); err != nil {
			return err
		}

		if err := se.encodeValue(v, depth+1); err != nil {
			return err
		}
	}

	return nil
}

func (se *stateEncoder) encodeCustom(rv reflect.Value) (bool, error) {
	if handled, err := se.tryCustomEncoder(rv); handled || err != nil {
		return handled, err
	}

	if rv.Kind() != reflect.Pointer {
		ptrType := reflect.PointerTo(rv.Type())
		if hasCustomEncoder(ptrType) {
			return se.tryCustomEncoder(addressablePtr(rv))
		}
	}

	return false, nil
}

func (se *stateEncoder) tryCustomEncoder(rv reflect.Value) (bool, error) {
	if !hasCustomEncoder(rv.Type()) {
		return false, nil
	}

	if nilableKind(rv.Kind()) && rv.IsNil() {
		return true, se.enc.EncodeNil()
	}

	val := rv.Interface()

	if ce, ok := val.(msgpack.CustomEncoder); ok {
		return true, ce.EncodeMsgpack(se.enc)
	}

	if m, ok := val.(msgpack.Marshaler); ok {
		b, err := m.MarshalMsgpack()
		if err != nil {
			return true, err
		}

		_, err = se.enc.Writer().Write(b)

		return true, err
	}

	if bm, ok := val.(encoding.BinaryMarshaler); ok {
		b, err := bm.MarshalBinary()
		if err != nil {
			return true, err
		}

		return true, se.enc.EncodeBytes(b)
	}

	if tm, ok := val.(encoding.TextMarshaler); ok {
		b, err := tm.MarshalText()
		if err != nil {
			return true, err
		}

		return true, se.enc.EncodeBytes(b)
	}

	return false, nil
}

func (se *stateEncoder) encodeKind(rv reflect.Value, depth int) error {
	switch rv.Kind() { //nolint:exhaustive // unsupported kinds rejected in default
	case reflect.Pointer:
		if rv.IsNil() {
			return se.enc.EncodeNil()
		}

		return se.encodeValue(rv.Elem(), depth+1)
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return se.encodeScalar(rv)
	case reflect.Slice:
		return se.encodeSlice(rv, depth)
	case reflect.Array:
		return se.encodeArray(rv, depth)
	case reflect.Map:
		return se.encodeMap(rv, depth)
	case reflect.Struct:
		return se.encodeStruct(rv, depth)
	default:
		return fmt.Errorf("unsupported type %s (%s)", rv.Type(), rv.Kind())
	}
}

func (se *stateEncoder) encodeScalar(rv reflect.Value) error {
	switch rv.Kind() { //nolint:exhaustive // caller filters to scalar kinds
	case reflect.Bool:
		return se.enc.EncodeBool(rv.Bool())
	case reflect.Int8:
		return se.enc.EncodeInt8(int8(rv.Int())) //nolint:gosec // G115: value fits int8
	case reflect.Int16:
		return se.enc.EncodeInt16(int16(rv.Int())) //nolint:gosec // G115: value fits int16
	case reflect.Int32:
		return se.enc.EncodeInt32(int32(rv.Int())) //nolint:gosec // G115: value fits int32
	case reflect.Int64:
		return se.enc.EncodeInt64(rv.Int())
	case reflect.Int:
		return se.enc.EncodeInt(rv.Int())
	case reflect.Uint8:
		return se.enc.EncodeUint8(uint8(rv.Uint())) //nolint:gosec // G115: value fits uint8
	case reflect.Uint16:
		return se.enc.EncodeUint16(uint16(rv.Uint())) //nolint:gosec // G115: value fits uint16
	case reflect.Uint32:
		return se.enc.EncodeUint32(uint32(rv.Uint())) //nolint:gosec // G115: value fits uint32
	case reflect.Uint64:
		return se.enc.EncodeUint64(rv.Uint())
	case reflect.Uint:
		return se.enc.EncodeUint(rv.Uint())
	case reflect.Float32:
		return se.enc.EncodeFloat32(float32(rv.Float()))
	case reflect.Float64:
		return se.enc.EncodeFloat64(rv.Float())
	case reflect.String:
		return se.enc.EncodeString(rv.String())
	default:
		return fmt.Errorf("unsupported scalar %s", rv.Type())
	}
}

func (se *stateEncoder) encodeSlice(rv reflect.Value, depth int) error {
	if rv.IsNil() {
		return se.enc.EncodeNil()
	}

	if rv.Type().Elem().Kind() == reflect.Uint8 {
		return se.enc.EncodeBytes(rv.Bytes())
	}

	n := rv.Len()
	if err := se.enc.EncodeArrayLen(n); err != nil {
		return err
	}

	for i := range n {
		if err := se.encodeValue(rv.Index(i), depth+1); err != nil {
			return err
		}
	}

	return nil
}

func (se *stateEncoder) encodeArray(rv reflect.Value, depth int) error {
	n := rv.Len()
	if rv.Type().Elem().Kind() == reflect.Uint8 {
		buf := make([]byte, n)
		for i := range n {
			buf[i] = byte(rv.Index(i).Uint() & 0xff)
		}

		return se.enc.EncodeBytes(buf)
	}

	if err := se.enc.EncodeArrayLen(n); err != nil {
		return err
	}

	for i := range n {
		if err := se.encodeValue(rv.Index(i), depth+1); err != nil {
			return err
		}
	}

	return nil
}

func (se *stateEncoder) encodeMap(rv reflect.Value, depth int) error {
	if rv.IsNil() {
		return se.enc.EncodeNil()
	}

	n := rv.Len()
	if err := se.enc.EncodeMapLen(n); err != nil {
		return err
	}

	if n == 0 {
		return nil
	}

	keyType := rv.Type().Key()
	if isDirectlySortableKey(keyType) {
		return se.encodeMapOrderedKeys(rv, depth)
	}

	return se.encodeMapEncodedKeys(rv, depth)
}

func (se *stateEncoder) encodeMapOrderedKeys(rv reflect.Value, depth int) error {
	keys := rv.MapKeys()
	sortOrderedMapKeys(keys)

	for _, k := range keys {
		if err := se.encodeValue(k, depth+1); err != nil {
			return err
		}

		if err := se.encodeValue(rv.MapIndex(k), depth+1); err != nil {
			return err
		}
	}

	return nil
}

func (se *stateEncoder) encodeMapEncodedKeys(rv reflect.Value, depth int) error {
	type encodedKey struct {
		val   reflect.Value
		bytes []byte
	}

	keys := rv.MapKeys()
	entries := make([]encodedKey, len(keys))

	var scratch bytes.Buffer

	keyEnc := &stateEncoder{
		enc:    msgpack.NewEncoder(&scratch),
		fields: se.fields,
	}

	for i, k := range keys {
		scratch.Reset()

		if err := keyEnc.encodeValue(k, depth+1); err != nil {
			return err
		}

		entries[i] = encodedKey{
			val:   k,
			bytes: bytes.Clone(scratch.Bytes()),
		}
	}

	slices.SortFunc(entries, func(a, b encodedKey) int {
		return bytes.Compare(a.bytes, b.bytes)
	})

	for _, e := range entries {
		if _, err := se.enc.Writer().Write(e.bytes); err != nil {
			return err
		}

		if err := se.encodeValue(rv.MapIndex(e.val), depth+1); err != nil {
			return err
		}
	}

	return nil
}

func (se *stateEncoder) encodeStruct(rv reflect.Value, depth int) error {
	fields := cachedStructFields(se.fields, rv.Type())

	type activeField struct {
		name string
		val  reflect.Value
	}

	active := make([]activeField, 0, len(fields))

	for _, f := range fields {
		fv, ok := fieldByIndexRead(rv, f.index)
		if !ok {
			continue
		}

		if f.omitEmpty && isZeroFieldValue(fv) {
			continue
		}

		active = append(active, activeField{name: f.name, val: fv})
	}

	if err := se.enc.EncodeMapLen(len(active)); err != nil {
		return err
	}

	for _, af := range active {
		if err := se.enc.EncodeString(af.name); err != nil {
			return err
		}

		if err := se.encodeValue(af.val, depth+1); err != nil {
			return err
		}
	}

	return nil
}

// -------------------------------------------------------------------------------------------------
// Matching MessagePack state decoder
// -------------------------------------------------------------------------------------------------

type stateDecoder struct {
	dec    *msgpack.Decoder
	fields map[reflect.Type][]stateField
}

func decodeStatePayload(raw []byte, state any) error {
	br := bytes.NewReader(raw)
	sd := &stateDecoder{
		dec:    msgpack.NewDecoder(br),
		fields: make(map[reflect.Type][]stateField),
	}

	if state == nil {
		if err := sd.dec.Skip(); err != nil {
			return fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
	} else {
		rv := reflect.ValueOf(state).Elem()
		if err := sd.decodeValue(rv, 0); err != nil {
			return fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
	}

	if br.Len() != 0 {
		return fmt.Errorf("%w: trailing %d bytes in state payload", ErrCorrupt, br.Len())
	}

	return nil
}

func (sd *stateDecoder) decodeValue(rv reflect.Value, depth int) error {
	if depth > maxStateDepth {
		return errors.New("max nesting depth exceeded")
	}

	if handled, err := sd.decodeSpecial(rv, depth); handled || err != nil {
		return err
	}

	if handled, err := sd.decodeCustom(rv); handled || err != nil {
		return err
	}

	return sd.decodeKind(rv, depth)
}

func (sd *stateDecoder) decodeSpecial(rv reflect.Value, depth int) (bool, error) {
	t := rv.Type()

	if rv.Kind() == reflect.Pointer && isWorldMapType(t.Elem()) {
		return true, sd.decodeWorldMapPtr(rv, depth)
	}

	if rv.Kind() == reflect.Struct && isWorldMapType(t) {
		return true, sd.decodeWorldMapValue(rv, depth)
	}

	timeType := reflect.TypeFor[time.Time]()
	if t == timeType {
		tm, err := sd.dec.DecodeTime()
		if err != nil {
			return true, err
		}

		rv.Set(reflect.ValueOf(tm))

		return true, nil
	}

	if rv.Kind() == reflect.Pointer && t.Elem() == timeType {
		return true, sd.decodeTimePtr(rv)
	}

	return false, nil
}

func (sd *stateDecoder) decodeWorldMapPtr(rv reflect.Value, depth int) error {
	isNil, err := sd.consumeIfNil()
	if err != nil {
		return err
	}

	if isNil {
		rv.Set(reflect.Zero(rv.Type()))
		return nil
	}

	if rv.IsNil() {
		rv.Set(reflect.New(rv.Type().Elem()))
	}

	return sd.decodeWorldMapEntries(rv, depth)
}

func (sd *stateDecoder) decodeWorldMapValue(rv reflect.Value, depth int) error {
	return sd.decodeWorldMapEntries(rv.Addr(), depth)
}

func (sd *stateDecoder) decodeWorldMapEntries(rv reflect.Value, depth int) error {
	n, err := sd.dec.DecodeMapLen()
	if err != nil {
		return err
	}

	if n < -1 {
		return fmt.Errorf("invalid world map length %d", n)
	}

	cd, ok := reflect.TypeAssert[msgpack.CustomDecoder](rv)
	if !ok {
		return fmt.Errorf("world map %s missing DecodeMsgpack", rv.Type())
	}

	// Clear existing entries and initialize index on freshly allocated zero-value maps.
	if err := cd.DecodeMsgpack(msgpack.NewDecoder(bytes.NewReader([]byte{msgpackEmptyMapCode}))); err != nil {
		return err
	}

	if n <= 0 {
		return nil
	}

	setMethod := rv.MethodByName("Set")
	setType := setMethod.Type()
	keyType := setType.In(0)
	valType := setType.In(1)

	var args [2]reflect.Value

	for range n {
		k := reflect.New(keyType).Elem()
		if err := sd.decodeValue(k, depth+1); err != nil {
			return err
		}

		v := reflect.New(valType).Elem()
		if err := sd.decodeValue(v, depth+1); err != nil {
			return err
		}

		args[0] = k
		args[1] = v
		setMethod.Call(args[:])
	}

	return nil
}

func (sd *stateDecoder) decodeTimePtr(rv reflect.Value) error {
	isNil, err := sd.consumeIfNil()
	if err != nil {
		return err
	}

	if isNil {
		rv.Set(reflect.Zero(rv.Type()))
		return nil
	}

	tm, err := sd.dec.DecodeTime()
	if err != nil {
		return err
	}

	if rv.IsNil() {
		rv.Set(reflect.New(rv.Type().Elem()))
	}

	rv.Elem().Set(reflect.ValueOf(tm))

	return nil
}

func (sd *stateDecoder) decodeCustom(rv reflect.Value) (bool, error) {
	if hasCustomDecoder(rv.Type()) {
		return true, sd.decodeCustomDirect(rv)
	}

	if rv.Kind() != reflect.Pointer && rv.CanAddr() && hasCustomDecoder(reflect.PointerTo(rv.Type())) {
		return true, sd.dec.DecodeValue(rv)
	}

	return false, nil
}

func (sd *stateDecoder) decodeCustomDirect(rv reflect.Value) error {
	if rv.Kind() != reflect.Pointer {
		return sd.dec.DecodeValue(rv)
	}

	isNil, err := sd.consumeIfNil()
	if err != nil {
		return err
	}

	if isNil {
		rv.Set(reflect.Zero(rv.Type()))
		return nil
	}

	if rv.IsNil() {
		rv.Set(reflect.New(rv.Type().Elem()))
	}

	return sd.dec.DecodeValue(rv)
}

func (sd *stateDecoder) decodeKind(rv reflect.Value, depth int) error {
	switch rv.Kind() { //nolint:exhaustive // unsupported kinds rejected in default
	case reflect.Pointer:
		return sd.decodePointer(rv, depth)
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return sd.decodeScalar(rv)
	case reflect.Slice:
		return sd.decodeSlice(rv, depth)
	case reflect.Array:
		return sd.decodeArray(rv, depth)
	case reflect.Map:
		return sd.decodeMap(rv, depth)
	case reflect.Struct:
		return sd.decodeStruct(rv, depth)
	case reflect.Interface:
		return sd.decodeInterface(rv, depth)
	default:
		return fmt.Errorf("unsupported type %s (%s)", rv.Type(), rv.Kind())
	}
}

func (sd *stateDecoder) decodePointer(rv reflect.Value, depth int) error {
	isNil, err := sd.consumeIfNil()
	if err != nil {
		return err
	}

	if isNil {
		rv.Set(reflect.Zero(rv.Type()))
		return nil
	}

	if rv.IsNil() {
		rv.Set(reflect.New(rv.Type().Elem()))
	}

	return sd.decodeValue(rv.Elem(), depth+1)
}

func (sd *stateDecoder) decodeScalar(rv reflect.Value) error {
	switch rv.Kind() { //nolint:exhaustive // caller filters to scalar kinds
	case reflect.Bool:
		b, err := sd.dec.DecodeBool()
		if err != nil {
			return err
		}

		rv.SetBool(b)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := sd.dec.DecodeInt64()
		if err != nil {
			return err
		}

		if rv.OverflowInt(n) {
			return fmt.Errorf("int %d overflows %s", n, rv.Type())
		}

		rv.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := sd.dec.DecodeUint64()
		if err != nil {
			return err
		}

		if rv.OverflowUint(n) {
			return fmt.Errorf("uint %d overflows %s", n, rv.Type())
		}

		rv.SetUint(n)
	case reflect.Float32:
		f, err := sd.dec.DecodeFloat32()
		if err != nil {
			return err
		}

		rv.SetFloat(float64(f))
	case reflect.Float64:
		f, err := sd.dec.DecodeFloat64()
		if err != nil {
			return err
		}

		rv.SetFloat(f)
	case reflect.String:
		s, err := sd.dec.DecodeString()
		if err != nil {
			return err
		}

		rv.SetString(s)
	default:
		return fmt.Errorf("unsupported scalar %s", rv.Type())
	}

	return nil
}

func (sd *stateDecoder) decodeSlice(rv reflect.Value, depth int) error {
	if rv.Type().Elem().Kind() == reflect.Uint8 {
		b, err := sd.dec.DecodeBytes()
		if err != nil {
			return err
		}

		if b == nil {
			rv.Set(reflect.Zero(rv.Type()))
			return nil
		}

		rv.SetBytes(b)

		return nil
	}

	n, err := sd.dec.DecodeArrayLen()
	if err != nil {
		return err
	}

	if n < -1 {
		return fmt.Errorf("invalid slice length %d", n)
	}

	if n == -1 {
		rv.Set(reflect.Zero(rv.Type()))
		return nil
	}

	if n == 0 {
		rv.Set(reflect.MakeSlice(rv.Type(), 0, 0))
		return nil
	}

	s := reflect.MakeSlice(rv.Type(), 0, min(n, decodeChunkCap))

	for i := range n {
		if i == s.Len() {
			add := min(n-i, decodeChunkCap)
			s = reflect.AppendSlice(s, reflect.MakeSlice(rv.Type(), add, add))
		}

		if err := sd.decodeValue(s.Index(i), depth+1); err != nil {
			return err
		}
	}

	rv.Set(s)

	return nil
}

func (sd *stateDecoder) decodeArray(rv reflect.Value, depth int) error {
	if rv.Type().Elem().Kind() == reflect.Uint8 {
		b, err := sd.dec.DecodeBytes()
		if err != nil {
			return err
		}

		if len(b) != rv.Len() {
			return fmt.Errorf("byte array length mismatch: got %d, want %d", len(b), rv.Len())
		}

		for i, v := range b {
			rv.Index(i).SetUint(uint64(v))
		}

		return nil
	}

	n, err := sd.dec.DecodeArrayLen()
	if err != nil {
		return err
	}

	if n < 0 || n > rv.Len() {
		return fmt.Errorf("array length %d out of bounds for %s", n, rv.Type())
	}

	rv.Set(reflect.Zero(rv.Type()))

	for i := range n {
		if err := sd.decodeValue(rv.Index(i), depth+1); err != nil {
			return err
		}
	}

	return nil
}

func (sd *stateDecoder) decodeMap(rv reflect.Value, depth int) error {
	n, err := sd.dec.DecodeMapLen()
	if err != nil {
		return err
	}

	if n < -1 {
		return fmt.Errorf("invalid map length %d", n)
	}

	if n == -1 {
		rv.Set(reflect.Zero(rv.Type()))
		return nil
	}

	m := reflect.MakeMapWithSize(rv.Type(), min(n, decodeChunkCap))
	keyType := rv.Type().Key()
	valType := rv.Type().Elem()

	for range n {
		k := reflect.New(keyType).Elem()
		if err := sd.decodeValue(k, depth+1); err != nil {
			return err
		}

		v := reflect.New(valType).Elem()
		if err := sd.decodeValue(v, depth+1); err != nil {
			return err
		}

		m.SetMapIndex(k, v)
	}

	rv.Set(m)

	return nil
}

func (sd *stateDecoder) decodeStruct(rv reflect.Value, depth int) error {
	isNil, err := sd.consumeIfNil()
	if err != nil {
		return err
	}

	if isNil {
		sd.zeroExportedFields(rv, depth)
		return nil
	}

	n, err := sd.dec.DecodeMapLen()
	if err != nil {
		return err
	}

	if n < 0 {
		return fmt.Errorf("invalid struct map length %d", n)
	}

	fields := cachedStructFields(sd.fields, rv.Type())
	seen := make([]bool, len(fields))

	for range n {
		if err := sd.decodeStructEntry(rv, fields, seen, depth); err != nil {
			return err
		}
	}

	for i, f := range fields {
		if seen[i] {
			continue
		}

		if fv, ok := fieldByIndexRead(rv, f.index); ok {
			sd.zeroField(fv, depth+1)
		}
	}

	return nil
}

func (sd *stateDecoder) decodeStructEntry(
	rv reflect.Value,
	fields []stateField,
	seen []bool,
	depth int,
) error {
	name, err := sd.dec.DecodeString()
	if err != nil {
		return err
	}

	idx := findFieldByName(fields, name)
	if idx < 0 {
		return sd.dec.Skip()
	}

	seen[idx] = true

	fv, err := fieldByIndexWrite(rv, fields[idx].index)
	if err != nil {
		return err
	}

	return sd.decodeValue(fv, depth+1)
}

func (sd *stateDecoder) decodeInterface(rv reflect.Value, depth int) error {
	isNil, err := sd.consumeIfNil()
	if err != nil {
		return err
	}

	if isNil {
		rv.Set(reflect.Zero(rv.Type()))
		return nil
	}

	if !rv.IsNil() && rv.Elem().Kind() == reflect.Pointer && !rv.Elem().IsNil() {
		return sd.decodeValue(rv.Elem(), depth+1)
	}

	if rv.NumMethod() != 0 {
		return fmt.Errorf("cannot decode into nil interface %s", rv.Type())
	}

	val, err := sd.dec.DecodeInterface()
	if err != nil {
		return err
	}

	if val == nil {
		rv.Set(reflect.Zero(rv.Type()))
		return nil
	}

	rv.Set(reflect.ValueOf(val))

	return nil
}

func (sd *stateDecoder) consumeIfNil() (bool, error) {
	code, err := sd.dec.PeekCode()
	if err != nil {
		return false, err
	}

	if code != msgpackNilCode {
		return false, nil
	}

	return true, sd.dec.DecodeNil()
}

func (sd *stateDecoder) zeroExportedFields(rv reflect.Value, depth int) {
	if depth > maxStateDepth {
		return
	}

	for _, f := range cachedStructFields(sd.fields, rv.Type()) {
		if fv, ok := fieldByIndexRead(rv, f.index); ok {
			sd.zeroField(fv, depth+1)
		}
	}
}

func (sd *stateDecoder) zeroField(fv reflect.Value, depth int) {
	type clearer interface {
		Clear()
	}

	if fv.Kind() == reflect.Pointer && isWorldMapType(fv.Type().Elem()) {
		if !fv.IsNil() {
			if c, ok := reflect.TypeAssert[clearer](fv); ok {
				c.Clear()
			}
		}

		return
	}

	if fv.Kind() == reflect.Struct &&
		!isWorldMapType(fv.Type()) &&
		fv.Type() != reflect.TypeFor[time.Time]() &&
		!hasCustomDecoder(fv.Type()) &&
		(!fv.CanAddr() || !hasCustomDecoder(reflect.PointerTo(fv.Type()))) {
		sd.zeroExportedFields(fv, depth)
		return
	}

	fv.Set(reflect.Zero(fv.Type()))
}

// -------------------------------------------------------------------------------------------------
// Reflection & struct metadata helpers
// -------------------------------------------------------------------------------------------------

type stateField struct {
	name      string
	index     []int
	omitEmpty bool
}

func cachedStructFields(cache map[reflect.Type][]stateField, t reflect.Type) []stateField {
	if fields, ok := cache[t]; ok {
		return fields
	}

	fields := collectStructFields(t)
	cache[t] = fields

	return fields
}

func collectStructFields(t reflect.Type) []stateField {
	directNames := make(map[string]bool, t.NumField())

	for f := range t.Fields() {
		if !f.IsExported() || f.Anonymous {
			continue
		}

		name, _, skip := parseMsgpackTag(f)
		if !skip {
			directNames[name] = true
		}
	}

	collector := structFieldCollector{
		directShadow: directNames,
		seen:         make(map[string]bool, t.NumField()),
		visited:      map[reflect.Type]bool{t: true},
	}
	collector.collect(t, nil)

	return collector.out
}

type structFieldCollector struct {
	directShadow map[string]bool
	seen         map[string]bool
	visited      map[reflect.Type]bool
	out          []stateField
}

func (c *structFieldCollector) collect(t reflect.Type, prefix []int) {
	for i := range t.NumField() {
		c.visitField(t.Field(i), prefix, i)
	}
}

func (c *structFieldCollector) visitField(f reflect.StructField, prefix []int, fieldIdx int) {
	name, omitEmpty, skip := parseMsgpackTag(f)
	if skip || (!f.IsExported() && !f.Anonymous) {
		return
	}

	idx := appendIndex(prefix, fieldIdx)

	if f.Anonymous && f.Tag.Get("msgpack") == "" {
		if embedded, ok := inlineableStructType(f.Type); ok {
			c.collectEmbedded(embedded, idx)
			return
		}
	}

	if !f.IsExported() || (len(prefix) > 0 && c.directShadow[name]) || c.seen[name] {
		return
	}

	c.seen[name] = true
	c.out = append(c.out, stateField{
		name:      name,
		index:     idx,
		omitEmpty: omitEmpty,
	})
}

func (c *structFieldCollector) collectEmbedded(embedded reflect.Type, idx []int) {
	if c.visited[embedded] {
		return
	}

	c.visited[embedded] = true
	c.collect(embedded, idx)
	delete(c.visited, embedded)
}

func parseMsgpackTag(f reflect.StructField) (string, bool, bool) {
	tag := f.Tag.Get("msgpack")
	if tag == "-" {
		return "", false, true
	}

	name := f.Name
	omitEmpty := false

	if tag != "" {
		parts := strings.Split(tag, ",")
		if parts[0] != "" {
			name = parts[0]
		}

		for _, opt := range parts[1:] {
			if opt == "omitempty" {
				omitEmpty = true
			}
		}
	}

	return name, omitEmpty, false
}

func inlineableStructType(t reflect.Type) (reflect.Type, bool) {
	orig := t
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	if t.Kind() != reflect.Struct {
		return nil, false
	}

	if isWorldMapType(t) || t == reflect.TypeFor[time.Time]() {
		return nil, false
	}

	if hasCustomEncoder(orig) || hasCustomDecoder(orig) ||
		hasCustomEncoder(t) || hasCustomDecoder(t) ||
		hasCustomEncoder(reflect.PointerTo(t)) || hasCustomDecoder(reflect.PointerTo(t)) {
		return nil, false
	}

	return t, true
}

func appendIndex(prefix []int, i int) []int {
	idx := make([]int, len(prefix)+1)
	copy(idx, prefix)
	idx[len(prefix)] = i

	return idx
}

func findFieldByName(fields []stateField, name string) int {
	for i := range fields {
		if fields[i].name == name {
			return i
		}
	}

	return -1
}

func fieldByIndexRead(rv reflect.Value, index []int) (reflect.Value, bool) {
	cur := rv
	for i, fi := range index {
		if i > 0 && cur.Kind() == reflect.Pointer {
			if cur.IsNil() {
				return reflect.Value{}, false
			}

			cur = cur.Elem()
		}

		cur = cur.Field(fi)
	}

	return cur, true
}

func fieldByIndexWrite(rv reflect.Value, index []int) (reflect.Value, error) {
	cur := rv
	for i, fi := range index {
		if i > 0 && cur.Kind() == reflect.Pointer {
			if cur.IsNil() {
				if !cur.CanSet() {
					return reflect.Value{}, fmt.Errorf("cannot allocate nil unexported embedded pointer %s", cur.Type())
				}

				cur.Set(reflect.New(cur.Type().Elem()))
			}

			cur = cur.Elem()
		}

		cur = cur.Field(fi)
	}

	return cur, nil
}

func isWorldMapType(t reflect.Type) bool {
	return t.Kind() == reflect.Struct &&
		t.PkgPath() == reflect.TypeFor[world.Map[int, int]]().PkgPath() &&
		strings.HasPrefix(t.Name(), "Map[")
}

func addressablePtr(rv reflect.Value) reflect.Value {
	if rv.CanAddr() {
		return rv.Addr()
	}

	ptr := reflect.New(rv.Type())
	ptr.Elem().Set(rv)

	return ptr
}

func hasCustomEncoder(t reflect.Type) bool {
	return t.Implements(reflect.TypeFor[msgpack.CustomEncoder]()) ||
		t.Implements(reflect.TypeFor[msgpack.Marshaler]()) ||
		t.Implements(reflect.TypeFor[encoding.BinaryMarshaler]()) ||
		t.Implements(reflect.TypeFor[encoding.TextMarshaler]())
}

func hasCustomDecoder(t reflect.Type) bool {
	return t.Implements(reflect.TypeFor[msgpack.CustomDecoder]()) ||
		t.Implements(reflect.TypeFor[msgpack.Unmarshaler]()) ||
		t.Implements(reflect.TypeFor[encoding.BinaryUnmarshaler]()) ||
		t.Implements(reflect.TypeFor[encoding.TextUnmarshaler]())
}

func nilableKind(k reflect.Kind) bool {
	switch k { //nolint:exhaustive // only nilable kinds return true
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return true
	default:
		return false
	}
}

func isDirectlySortableKey(t reflect.Type) bool {
	if hasCustomEncoder(t) || hasCustomEncoder(reflect.PointerTo(t)) {
		return false
	}

	switch t.Kind() { //nolint:exhaustive // non-ordered kinds fall back to encoded-byte sorting
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	default:
		return false
	}
}

func sortOrderedMapKeys(keys []reflect.Value) {
	if len(keys) <= 1 {
		return
	}

	switch keys[0].Kind() { //nolint:exhaustive // caller validates key kind with isDirectlySortableKey
	case reflect.String:
		slices.SortFunc(keys, func(a, b reflect.Value) int {
			return cmp.Compare(a.String(), b.String())
		})
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		slices.SortFunc(keys, func(a, b reflect.Value) int {
			return cmp.Compare(a.Int(), b.Int())
		})
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		slices.SortFunc(keys, func(a, b reflect.Value) int {
			return cmp.Compare(a.Uint(), b.Uint())
		})
	case reflect.Float32, reflect.Float64:
		slices.SortFunc(keys, func(a, b reflect.Value) int {
			return cmp.Compare(a.Float(), b.Float())
		})
	case reflect.Bool:
		slices.SortFunc(keys, func(a, b reflect.Value) int {
			ab, bb := a.Bool(), b.Bool()
			if ab == bb {
				return 0
			}

			if !ab {
				return -1
			}

			return 1
		})
	}
}

func isZeroFieldValue(rv reflect.Value) bool {
	type zeroer interface {
		IsZero() bool
	}

	if !rv.IsValid() {
		return true
	}

	if nilableKind(rv.Kind()) && rv.IsNil() {
		return true
	}

	if z, ok := reflect.TypeAssert[zeroer](rv); ok {
		return z.IsZero()
	}

	switch rv.Kind() { //nolint:exhaustive // remaining kinds fall back to reflect.Value.IsZero
	case reflect.Slice, reflect.Map:
		return rv.Len() == 0
	default:
		return rv.IsZero()
	}
}
