package replica

import (
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// The builder writes the messages of proto/worldengine/cardinal/v2/frame.proto by hand, so that a
// tick's frames cost no allocation and public rows are encoded once. Every field number in that
// file is under 16, which makes each tag a single byte: number<<3 | wire type.
const (
	wireVarint = 0
	wireBytes  = 2

	// ServerMessage.
	tagMessageBaseline = 2<<3 | wireBytes
	tagMessageTick     = 3<<3 | wireBytes

	// Baseline.
	tagBaselineTick       = 1<<3 | wireVarint
	tagBaselineTables     = 2<<3 | wireBytes
	tagBaselineSingletons = 3<<3 | wireBytes
	tagBaselineMore       = 4<<3 | wireVarint

	// TickFrame.
	tagFrameTick       = 1<<3 | wireVarint
	tagFrameUpserts    = 2<<3 | wireBytes
	tagFrameSingletons = 3<<3 | wireBytes
	tagFrameEvents     = 4<<3 | wireBytes
	tagFrameDeletes    = 5<<3 | wireBytes
	tagFrameReplies    = 6<<3 | wireBytes
	tagFrameReset      = 7<<3 | wireVarint

	// TableUpserts and TableDeletes share their first three fields.
	tagTableType        = 1<<3 | wireVarint
	tagTableIndexes     = 2<<3 | wireBytes
	tagTableGenerations = 3<<3 | wireBytes
	tagTableRows        = 4<<3 | wireBytes

	// SingletonUpsert.
	tagSingletonType  = 1<<3 | wireVarint
	tagSingletonValue = 2<<3 | wireBytes

	// EventBatch.
	tagEventType     = 1<<3 | wireVarint
	tagEventPayloads = 2<<3 | wireBytes

	// Reply.
	tagReplySeq     = 1<<3 | wireVarint
	tagReplyCode    = 2<<3 | wireVarint
	tagReplyMessage = 3<<3 | wireBytes
)

// headRoom is the most bytes the tag and length in front of a message body take.
const headRoom = 1 + 10

// batch gathers what one destination receives of one table or one event type: the key columns
// and the encoded values, each already framed as an element of its repeated bytes field.
type batch struct {
	idx  []uint32
	gen  []uint32
	rows []byte
	// ends[i] is where element i ends in rows.
	ends []int
}

func (s *batch) reset() {
	s.idx, s.gen, s.rows, s.ends = s.idx[:0], s.gen[:0], s.rows[:0], s.ends[:0]
}

func (s *batch) empty() bool {
	return len(s.ends) == 0 && len(s.idx) == 0
}

// key adds e to the key columns.
func (s *batch) key(e cardinal.Entity) {
	s.idx = append(s.idx, e.Index())
	s.gen = append(s.gen, e.Generation())
}

// encode appends the value at p as one element of the repeated bytes field tag and returns its
// encoding, which aliases the batch.
func (s *batch) encode(tag byte, codec *wire.RowCodec, p unsafe.Pointer) []byte {
	s.rows = append(s.rows, tag, 0)
	start := len(s.rows)
	s.rows = codec.Append(s.rows, p)
	n := len(s.rows) - start
	s.rows = wire.EndMessage(s.rows, start)
	s.ends = append(s.ends, len(s.rows))

	return s.rows[len(s.rows)-n:]
}

// raw appends an already encoded value as one element of the repeated bytes field tag.
func (s *batch) raw(tag byte, value []byte) {
	s.rows = appendBytes(s.rows, tag, value)
	s.ends = append(s.ends, len(s.rows))
}

// frame appends bytes that already hold one whole element: its tag, its length and its value.
func (s *batch) frame(element []byte) {
	s.rows = append(s.rows, element...)
	s.ends = append(s.ends, len(s.rows))
}

// drop removes the last element and its key.
func (s *batch) drop() {
	last := len(s.ends) - 1
	s.rows = s.rows[:s.start(last)]
	s.ends = s.ends[:last]
	s.idx = s.idx[:len(s.idx)-1]
	s.gen = s.gen[:len(s.gen)-1]
}

// start returns where element i starts in rows.
func (s *batch) start(i int) int {
	if i == 0 {
		return 0
	}

	return s.ends[i-1]
}

// element returns element i whole: its tag, its length and its value.
func (s *batch) element(i int) []byte {
	return s.rows[s.start(i):s.ends[i]]
}

func appendVarint(b []byte, tag byte, v uint64) []byte {
	return protowire.AppendVarint(append(b, tag), v)
}

func appendBytes(b []byte, tag byte, v []byte) []byte {
	b = protowire.AppendVarint(append(b, tag), uint64(len(v)))

	return append(b, v...)
}

func packedSize(col []uint32) int {
	n := 0
	for _, v := range col {
		n += protowire.SizeVarint(uint64(v))
	}

	return n
}

func appendPacked(b []byte, tag byte, col []uint32, size int) []byte {
	b = protowire.AppendVarint(append(b, tag), uint64(size)) //nolint:gosec // G115: a size is not negative

	for _, v := range col {
		b = protowire.AppendVarint(b, uint64(v))
	}

	return b
}

// appendTable appends one TableUpserts or TableDeletes message as field tag of the enclosing
// message. A TableDeletes is a batch without rows.
func appendTable(b []byte, tag byte, typeID uint32, s *batch) []byte {
	idxSize, genSize := packedSize(s.idx), packedSize(s.gen)
	body := 1 + protowire.SizeVarint(uint64(typeID)) +
		1 + protowire.SizeVarint(uint64(idxSize)) + idxSize + //nolint:gosec // G115: a size is not negative
		1 + protowire.SizeVarint(uint64(genSize)) + genSize + //nolint:gosec // G115: a size is not negative
		len(s.rows)

	b = protowire.AppendVarint(append(b, tag), uint64(body)) //nolint:gosec // G115: a size is not negative
	b = appendVarint(b, tagTableType, uint64(typeID))
	b = appendPacked(b, tagTableIndexes, s.idx, idxSize)
	b = appendPacked(b, tagTableGenerations, s.gen, genSize)

	return append(b, s.rows...)
}

// appendEvents appends one EventBatch message holding the batch's payloads.
func appendEvents(b []byte, typeID uint32, s *batch) []byte {
	body := 1 + protowire.SizeVarint(uint64(typeID)) + len(s.rows)

	b = protowire.AppendVarint(append(b, tagFrameEvents), uint64(body)) //nolint:gosec // G115: a size is not negative
	b = appendVarint(b, tagEventType, uint64(typeID))

	return append(b, s.rows...)
}

// appendSingleton appends one SingletonUpsert message as field tag of the enclosing message.
func appendSingleton(b []byte, tag byte, typeID uint32, codec *wire.RowCodec, p unsafe.Pointer) []byte {
	b = append(b, tag, 0)
	start := len(b)
	b = appendVarint(b, tagSingletonType, uint64(typeID))
	b = append(b, tagSingletonValue, 0)
	value := len(b)
	b = wire.EndMessage(codec.Append(b, p), value)

	return wire.EndMessage(b, start)
}

// appendReply appends one Reply message.
func appendReply(b []byte, seq uint64, code uint64, message string) []byte {
	b = append(b, tagFrameReplies, 0)
	start := len(b)

	if seq != 0 {
		b = appendVarint(b, tagReplySeq, seq)
	}

	if code != 0 {
		b = appendVarint(b, tagReplyCode, code)
	}

	if message != "" {
		b = protowire.AppendVarint(append(b, tagReplyMessage), uint64(len(message)))
		b = append(b, message...)
	}

	return wire.EndMessage(b, start)
}

// appendHead appends the tag and length that turn a body of n bytes into field tag of a
// ServerMessage.
func appendHead(b []byte, tag byte, n int) []byte {
	return protowire.AppendVarint(append(b, tag), uint64(n)) //nolint:gosec // G115: a size is not negative
}
