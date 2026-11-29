package sync

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"
	"time"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

// ProtocolVersion 3 removes entity and component presence counters from Records and Values.
const ProtocolVersion = 3
const EventName = "world_sync"

// Heartbeat is the server's promise to every open stream whose reader is seated: a frame at least
// this often in server time. A tick that would send such a reader nothing sends an empty delta
// once its last frame is a heartbeat old. Open.Heartbeat carries it in milliseconds, or 0 on the
// baseline that clears a revoked reader's view: that reader is no longer seated and hears nothing
// more until it is admitted again.
const Heartbeat = time.Second

// Frame is one reader's baseline, or the ordered change to what that reader may see. A frame and
// everything in it encodes as MessagePack arrays in field order, with the smallest integer
// encodings; a nil list and an empty list mean the same. Lifetimes a delta does not mention are
// unchanged. Records are shared state; a reader's own access travels in Access, so an access
// change never bumps a revision.
type Frame struct {
	_msgpack struct{} `msgpack:",as_array"` //nolint:unused // msgpack reads the tag: encode as an array

	Open     *Open    // Set exactly on a baseline, which starts a stream at sequence 1
	Stream   uint64   // Numbers the stream; a delta carrying another number is stale
	Sequence uint64   // 1 on the baseline, then +1 per frame
	Time     uint64   // The tick's server time: Unix ms on a baseline, ms since the last frame on a delta
	Records  []Record // Whole entities: lifetimes the reader starts to hold
	Patches  []Patch  // Changes to lifetimes the reader already holds; never on a baseline
	Removed  []Ref    // Lifetimes the reader no longer holds; never on a baseline
	Access   []Grant
}

// Open is what a stream says once: the protocol and contract it speaks, and the session every
// Ref in the stream belongs to. Version stays the first element of the first element.
type Open struct {
	_msgpack struct{} `msgpack:",as_array"` //nolint:unused // msgpack reads the tag: encode as an array

	Version     int
	Fingerprint string
	Session     string
	Heartbeat   uint64 // Milliseconds between frames at most, in server time; 0 promises nothing
}

// Ref names one entity lifetime within the stream's session. With Open.Session it is an ID.
type Ref struct {
	_msgpack struct{} `msgpack:",as_array"` //nolint:unused // msgpack reads the tag: encode as an array

	Entity      uint32
	Incarnation uint64
}

// RefOf returns the Ref of an entity lifetime.
func RefOf(id ID) Ref { return Ref{Entity: id.Entity, Incarnation: id.Incarnation} }

// ID returns the lifetime a Ref names in session.
func (r Ref) ID(session string) ID {
	return ID{Session: session, Entity: r.Entity, Incarnation: r.Incarnation}
}

// Record is an entity's whole synced state. Components it omits are absent.
type Record struct {
	_msgpack struct{} `msgpack:",as_array"` //nolint:unused // msgpack reads the tag: encode as an array

	Ref        Ref
	Revision   uint64
	Components []Value
}

// Patch moves an entity the reader holds to Revision. Components it omits are unchanged.
type Patch struct {
	_msgpack struct{} `msgpack:",as_array"` //nolint:unused // msgpack reads the tag: encode as an array

	Ref      Ref
	Revision uint64
	Changed  []Value  // Components added or changed
	Dropped  []uint16 // Components removed, by contract index
}

// Value is one component. Component indexes the contract's components sorted by name in byte
// order, the order Contract.CanonicalJSON writes them. Data is the component's MessagePack map.
type Value struct {
	_msgpack struct{} `msgpack:",as_array"` //nolint:unused // msgpack reads the tag: encode as an array

	Component uint16
	Data      []byte
}

func (Frame) Name() string { return EventName }

// Access is what one reader may do with one entity. State and events need at least View;
// a command at the entity needs Authority.
type Access uint8

const (
	None Access = iota
	View
	Authority
)

// Grant is a reader's access to one entity lifetime. A frame lists a grant when the reader
// first sees the lifetime and whenever its access changes while it stays visible.
type Grant struct {
	_msgpack struct{} `msgpack:",as_array"` //nolint:unused // msgpack reads the tag: encode as an array

	Ref    Ref
	Access Access
}

// Occurrence marks live feedback that must not replay with a recovery baseline.
// Spawn and state-restatement events must not embed this marker.
type Occurrence struct{}

func (Occurrence) SyncOccurrence() {}

// RawFrame carries the parts of one wire Frame whose records, patches, and baseline Open are
// already encoded, so AppendFrame can assemble each reader's bytes without re-encoding them.
type RawFrame struct {
	Open     []byte
	Stream   uint64
	Sequence uint64
	Time     uint64
	Records  []msgpack.RawMessage
	Patches  []msgpack.RawMessage
	Removed  []Ref
	Access   []Grant
}

// Encode encodes a frame or part of one: arrays in field order, with the smallest integer
// encodings. Frames hold no Go maps, and component data is already encoded, so equal values
// encode to equal bytes.
func Encode(v any) []byte {
	var buf bytes.Buffer

	enc := msgpack.NewEncoder(&buf)
	enc.UseCompactInts(true)

	if err := enc.Encode(v); err != nil {
		panic(err)
	}

	return buf.Bytes()
}

// AppendFrame appends one reader's frame to b, byte for byte what Encode makes of the Frame it
// stands for: an array in field order and the smallest integer encodings. An empty list is written
// as nil. Records and patches are copied as encoded once at capture.
func AppendFrame(b []byte, f RawFrame) []byte {
	const refMax, grantMax = 1 + 5 + 9, 1 + (1 + 5 + 9) + 1 // [entity, incarnation], [ref, access]

	size := 1 + max(1, len(f.Open)) + 3*9 + 4*5 + len(f.Removed)*refMax + len(f.Access)*grantMax
	for _, raw := range f.Records {
		size += len(raw)
	}

	for _, raw := range f.Patches {
		size += len(raw)
	}

	b = slices.Grow(b, size)

	b = append(b, msgpcode.FixedArrayLow|8) // the frame's eight fields
	if f.Open == nil {
		b = append(b, msgpcode.Nil)
	} else {
		b = append(b, f.Open...)
	}

	b = appendUint(b, f.Stream)
	b = appendUint(b, f.Sequence)
	b = appendUint(b, f.Time)
	b = appendRaw(b, f.Records)
	b = appendRaw(b, f.Patches)

	b = appendArrayLen(b, len(f.Removed))
	for _, ref := range f.Removed {
		b = appendRef(b, ref)
	}

	b = appendArrayLen(b, len(f.Access))
	for _, g := range f.Access {
		b = appendUint(appendRef(append(b, msgpcode.FixedArrayLow|2), g.Ref), uint64(g.Access))
	}

	return b
}

// AppendRecord appends one encoded Record to b, byte for byte identical to Encode(rec) when empty
// slices are nil.
func AppendRecord(b []byte, rec Record) []byte {
	const headerMax = 1 + (1 + 5 + 9) + 9 + 5 // [ref, revision, components]

	size := headerMax + valuesSize(rec.Components)
	b = slices.Grow(b, size)
	b = append(b, msgpcode.FixedArrayLow|3)
	b = appendRef(b, rec.Ref)
	b = appendUint(b, rec.Revision)
	b = appendValues(b, rec.Components)

	return b
}

// AppendPatch appends one encoded Patch to b, byte for byte identical to Encode(patch) when empty
// slices are nil.
func AppendPatch(b []byte, patch Patch) []byte {
	const headerMax = 1 + (1 + 5 + 9) + 9 + 5 + 5 // [ref, revision, changed, dropped]

	size := headerMax + valuesSize(patch.Changed) + len(patch.Dropped)*3
	b = slices.Grow(b, size)
	b = append(b, msgpcode.FixedArrayLow|4)
	b = appendRef(b, patch.Ref)
	b = appendUint(b, patch.Revision)
	b = appendValues(b, patch.Changed)

	b = appendArrayLen(b, len(patch.Dropped))
	for _, cid := range patch.Dropped {
		b = appendUint(b, uint64(cid))
	}

	return b
}

func valuesSize(values []Value) int {
	size := 0
	for _, v := range values {
		size += 1 + 3 + 5 + len(v.Data)
	}

	return size
}

func appendValues(b []byte, values []Value) []byte {
	b = appendArrayLen(b, len(values))
	for _, v := range values {
		b = append(b, msgpcode.FixedArrayLow|2)
		b = appendUint(b, uint64(v.Component))
		b = appendBin(b, v.Data)
	}

	return b
}

func appendRaw(b []byte, list []msgpack.RawMessage) []byte {
	b = appendArrayLen(b, len(list))
	for _, raw := range list {
		b = append(b, raw...)
	}

	return b
}

func appendRef(b []byte, ref Ref) []byte {
	return appendUint(appendUint(append(b, msgpcode.FixedArrayLow|2), uint64(ref.Entity)), ref.Incarnation)
}

// appendBin appends raw bytes in their smallest MessagePack binary encoding, or nil for a nil slice.
func appendBin(b, data []byte) []byte {
	if data == nil {
		return append(b, msgpcode.Nil)
	}

	n := len(data)
	switch {
	case n <= math.MaxUint8:
		b = append(b, msgpcode.Bin8, byte(n))
	case n <= math.MaxUint16:
		b = binary.BigEndian.AppendUint16(append(b, msgpcode.Bin16), uint16(n))
	default:
		b = binary.BigEndian.AppendUint32(append(b, msgpcode.Bin32), uint32(n)) //nolint:gosec // payload < 4 GiB
	}

	return append(b, data...)
}

// appendArrayLen appends a list's array header, or nil for an empty list.
func appendArrayLen(b []byte, n int) []byte {
	switch {
	case n == 0:
		return append(b, msgpcode.Nil)
	case n < 16:
		return append(b, msgpcode.FixedArrayLow|byte(n)) //nolint:gosec // 0 < n < 16
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(b, msgpcode.Array16), uint16(n))
	}
	// A frame's list is far shorter than 2^32.
	return binary.BigEndian.AppendUint32(append(b, msgpcode.Array32), uint32(n)) //nolint:gosec // see above
}

// appendUint appends n in its smallest MessagePack encoding, as UseCompactInts does.
func appendUint(b []byte, n uint64) []byte {
	switch {
	case n <= math.MaxInt8:
		return append(b, byte(n))
	case n <= math.MaxUint8:
		return append(b, msgpcode.Uint8, byte(n))
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(b, msgpcode.Uint16), uint16(n))
	case n <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(b, msgpcode.Uint32), uint32(n))
	}

	return binary.BigEndian.AppendUint64(append(b, msgpcode.Uint64), n)
}
