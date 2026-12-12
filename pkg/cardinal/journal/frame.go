package journal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/bits"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

// ErrCorrupt reports stored bytes that are not what a journal wrote: a frame that passes its
// checksum and does not decode, a log with a gap in it, a snapshot whose checksum fails.
var ErrCorrupt = errors.New("journal: corrupt storage")

// A segment is a run of frames. A frame is a 4-byte little-endian payload length, the CRC-32C of
// the payload, and the payload, whose first byte says what it is. A crash can leave the last frame
// of a segment cut short or half written: a frame whose length or checksum does not hold ends the
// segment, and nothing after it is read.
const (
	frameHeaderLen = 8
	// maxFrameLen bounds the length a frame may claim, so that a damaged length cannot ask for an
	// absurd allocation.
	maxFrameLen = 1 << 30
)

// entryKind is the first byte of a frame's payload.
type entryKind byte

const (
	// kindHeader opens every segment: see segmentHeader.
	kindHeader entryKind = iota + 1
	// kindRecord is a TickRecord: the inputs of one tick and the digest before it.
	kindRecord
	// kindAbort says the attempt at its tick panicked and was rolled back.
	kindAbort
	// kindHalt says its tick aborted twice and the shard stopped.
	kindHalt
	// kindReset says its tick committed a reset of the run.
	kindReset
	// kindSnapshot says a snapshot was asked for after its tick, outside the fixed interval, and
	// the shard's resources were invalidated there.
	kindSnapshot
	// kindCommit says its tick committed, and carries the shard's digest after it and the replies
	// the tick gave to durable commands: the tick's outcome, which a replay checks the tick
	// against. See appendCommit.
	kindCommit
)

func checksum(b []byte) uint32 {
	return crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli))
}

// beginFrame reserves a frame header at the end of b and returns b and where the payload starts.
func beginFrame(b []byte) ([]byte, int) {
	b = append(b, 0, 0, 0, 0, 0, 0, 0, 0)

	return b, len(b)
}

// endFrame fills in the header of the frame whose payload runs from start to the end of b.
func endFrame(b []byte, start int) {
	payload := b[start:]
	header := b[start-frameHeaderLen:]

	binary.LittleEndian.PutUint32(header, uint32(len(payload))) //nolint:gosec // bounded by maxFrameLen
	binary.LittleEndian.PutUint32(header[4:], checksum(payload))
}

// nextFrame splits the frame at the start of b from what follows it. It reports false when b does
// not start with a whole frame whose checksum holds: the segment ends there.
func nextFrame(b []byte) ([]byte, []byte, bool) {
	if len(b) < frameHeaderLen {
		return nil, b, false
	}

	n := int(binary.LittleEndian.Uint32(b))
	if n == 0 || n > maxFrameLen || n > len(b)-frameHeaderLen {
		return nil, b, false
	}

	payload := b[frameHeaderLen : frameHeaderLen+n]
	if checksum(payload) != binary.LittleEndian.Uint32(b[4:]) {
		return nil, b, false
	}

	return payload, b[frameHeaderLen+n:], true
}

// segmentHeader is the first frame of every segment. It says what the segment's records were
// written under, which is what replaying them needs to be told.
type segmentHeader struct {
	// base is the tick of the last record the log held when the segment was started: no record in
	// an earlier segment has a tick above it. A reader that wants the records above a tick may
	// start at any segment whose base is at or below that tick.
	//
	// It is not the tick before the segment's first record. A run that starts by logging again
	// the last record of the run before it, or after a tick that halted the shard, starts a
	// segment whose first record has the base's own tick: the earlier copy is in an earlier
	// segment, and until this one is written it is the only copy.
	base uint64
	// every is the snapshot interval: the shard's resources were invalidated after every tick of
	// the segment whose number is a multiple of it.
	every    uint64
	tickRate uint32
	// epoch and schema are the protocol epoch and schema hash of the lock the input bodies are
	// encoded under.
	epoch   uint32
	genesis int64
	schema  [32]byte
	// config is the config hash: see ConfigHash.
	config [32]byte
	// simVersion is the simulation version of the build that wrote the segment, or zero when it
	// did not know its own: see Options.SimVersion.
	simVersion [32]byte
}

const (
	segmentMagic = "CJL1"
	// segmentVersion is 3 since a commit record carries the replies to durable commands, and was 2
	// since the header carries the simulation version.
	segmentVersion = 3
	// segmentHeaderLen is the length of a segment header's frame: every field is of a fixed size.
	segmentHeaderLen = frameHeaderLen + 1 + len(segmentMagic) + 4 + 8 + 8 + 4 + 4 + 8 + 32 + 32 + 32
)

func appendSegmentHeader(b []byte, h *segmentHeader) []byte {
	b, start := beginFrame(b)
	b = append(b, byte(kindHeader))
	b = append(b, segmentMagic...)
	b = binary.LittleEndian.AppendUint32(b, segmentVersion)
	b = binary.LittleEndian.AppendUint64(b, h.base)
	b = binary.LittleEndian.AppendUint64(b, h.every)
	b = binary.LittleEndian.AppendUint32(b, h.tickRate)
	b = binary.LittleEndian.AppendUint32(b, h.epoch)
	b = binary.LittleEndian.AppendUint64(b, uint64(h.genesis)) //nolint:gosec // bit pattern of a time
	b = append(b, h.schema[:]...)
	b = append(b, h.config[:]...)
	b = append(b, h.simVersion[:]...)
	endFrame(b, start)

	return b
}

func decodeSegmentHeader(payload []byte) (segmentHeader, error) {
	d := decoder{b: payload}

	var h segmentHeader

	if kind := entryKind(d.byte()); kind != kindHeader {
		return h, fmt.Errorf("%w: a segment starts with entry kind %d", ErrCorrupt, kind)
	}

	if magic := d.bytes(len(segmentMagic)); string(magic) != segmentMagic {
		return h, fmt.Errorf("%w: not a journal segment", ErrCorrupt)
	}

	if version := d.u32(); version != segmentVersion {
		return h, fmt.Errorf("%w: segment format %d is not supported", ErrCorrupt, version)
	}

	h.base = d.u64()
	h.every = d.u64()
	h.tickRate = d.u32()
	h.epoch = d.u32()
	h.genesis = int64(d.u64()) //nolint:gosec // bit pattern of a time
	copy(h.schema[:], d.bytes(len(h.schema)))
	copy(h.config[:], d.bytes(len(h.config)))
	copy(h.simVersion[:], d.bytes(len(h.simVersion)))

	if d.err != nil || len(d.b) != 0 {
		return h, fmt.Errorf("%w: malformed segment header", ErrCorrupt)
	}

	return h, nil
}

// An input's type is written as one number. A wire type ID, which is 32 bits wide, names a
// registered type. Zero, which is no type's ID, stands for a body of a type the shard has not
// registered. And ackMark, the first number above every type ID, stands for the one input a shard
// takes that has no type ID: an acknowledgement of an outbox message, a cardinal.OutboxAck.
const (
	unknownType uint64 = 0
	ackMark     uint64 = 1 << 32
)

// rawInput is one input of a record as the log holds it.
type rawInput struct {
	sender []byte
	seq    uint64
	// typeID is the wire type ID of the body. It is zero for a body of a type the shard has not
	// registered, and for an acknowledgement.
	typeID uint32
	// ack is set for an acknowledgement of an outbox message. Its body is the encoding
	// wire.AppendOutboxAck writes.
	ack bool
	// isNil is set for a body that was a nil pointer, to a registered type or to an
	// acknowledgement.
	isNil bool
	// body is the wire encoding of the body. It aliases the segment's bytes.
	body []byte
}

// entry is one decoded frame other than a segment header.
type entry struct {
	kind entryKind
	tick uint64
	// digest is the shard's digest before the tick, for a record, after the tick, for a commit
	// record, and when the marker was written, for any other marker.
	digest uint64
	inputs []rawInput
	// replies are a commit record's: the replies the tick gave to durable commands.
	replies []loggedReply
}

// loggedReply is a reply a commit record holds: the one a tick gave to the input at index input of
// its record, a command the game declared durable (cardinal.Durable). The input says whose command
// it was and under which number, the record which tick answered it: with the code and the message,
// that is the whole reply its sender was given.
type loggedReply struct {
	input int
	// code and message alias the segment's bytes.
	code    []byte
	message []byte
}

// beginRecord starts a record frame and returns where its payload starts. The caller appends the
// inputs with appendRawInput and finishes with endFrame.
func beginRecord(b []byte, tick, prevDigest uint64, inputs int) ([]byte, int) {
	b, start := beginFrame(b)
	b = append(b, byte(kindRecord))
	b = binary.AppendUvarint(b, tick)
	b = binary.LittleEndian.AppendUint64(b, prevDigest)
	b = binary.AppendUvarint(b, uint64(inputs)) //nolint:gosec // a slice length

	return b, start
}

// beginInput writes what comes before an input's body and returns where the body's length goes.
// typ is a wire type ID, unknownType or ackMark.
func beginInput(b []byte, sender string, seq, typ uint64) ([]byte, int) {
	b = binary.AppendUvarint(b, uint64(len(sender)))
	b = append(b, sender...)
	b = binary.AppendUvarint(b, seq)
	b = binary.AppendUvarint(b, typ)
	b = append(b, 0, 0, 0, 0)

	return b, len(b) - 4
}

// endInput records the length of the body written since beginInput. A nil body, the one case
// with nothing to decode, is written as length zero; every other body as its length plus one.
func endInput(b []byte, at int, isNil bool) {
	n := uint32(0)
	if !isNil {
		n = uint32(len(b)-at-4) + 1 //nolint:gosec // bounded by maxFrameLen
	}

	binary.LittleEndian.PutUint32(b[at:], n)
}

// appendCommit appends a tick's commit record: its number, the digest it left, and the reply it
// gave to every input of its record whose body is a command the game declared durable. durable
// lists the indexes of those inputs, ascending, and replies holds the tick's replies, one per
// input of the record. A reply is written as its input's index, its code and its message, the code
// and the message each a length and its bytes.
func appendCommit(b []byte, tick, digest uint64, durable []int, replies []cardinal.Reply) []byte {
	b, start := beginFrame(b)
	b = append(b, byte(kindCommit))
	b = binary.AppendUvarint(b, tick)
	b = binary.LittleEndian.AppendUint64(b, digest)
	b = binary.AppendUvarint(b, uint64(len(durable)))

	for _, i := range durable {
		r := &replies[i]
		b = binary.AppendUvarint(b, uint64(i)) //nolint:gosec // an index
		b = binary.AppendUvarint(b, uint64(len(r.Code)))
		b = append(b, r.Code...)
		b = binary.AppendUvarint(b, uint64(len(r.Message)))
		b = append(b, r.Message...)
	}

	endFrame(b, start)

	return b
}

// commitLen returns the length of the payload appendCommit writes, without writing it.
func commitLen(tick uint64, durable []int, replies []cardinal.Reply) int {
	n := 1 + uvarintLen(tick) + 8 + uvarintLen(uint64(len(durable)))

	for _, i := range durable {
		r := &replies[i]
		n += uvarintLen(uint64(i)) + //nolint:gosec // an index
			uvarintLen(uint64(len(r.Code))) + len(r.Code) +
			uvarintLen(uint64(len(r.Message))) + len(r.Message)
	}

	return n
}

// uvarintLen returns the length of x's encoding by [binary.AppendUvarint], which takes 7 bits a
// byte.
func uvarintLen(x uint64) int {
	return (bits.Len64(x|1) + 6) / 7
}

func appendMarker(b []byte, kind entryKind, tick, digest uint64) []byte {
	b, start := beginFrame(b)
	b = append(b, byte(kind))
	b = binary.AppendUvarint(b, tick)
	b = binary.LittleEndian.AppendUint64(b, digest)
	endFrame(b, start)

	return b
}

// decodeEntry decodes the payload of a frame that is not a segment header.
func decodeEntry(payload []byte) (entry, error) {
	d := decoder{b: payload}
	e := entry{kind: entryKind(d.byte())}

	switch e.kind {
	case kindRecord, kindAbort, kindHalt, kindReset, kindSnapshot, kindCommit:
	case kindHeader:
		return e, fmt.Errorf("%w: a segment header in the middle of a segment", ErrCorrupt)
	default:
		return e, fmt.Errorf("%w: unknown entry kind %d", ErrCorrupt, e.kind)
	}

	e.tick = d.uvarint()
	e.digest = d.u64()

	switch e.kind {
	case kindRecord:
		e.inputs = d.inputs()
	case kindCommit:
		e.replies = d.replies()
	case kindHeader, kindAbort, kindHalt, kindReset, kindSnapshot:
	}

	if d.err != nil || len(d.b) != 0 {
		return e, fmt.Errorf("%w: malformed entry of kind %d at tick %d", ErrCorrupt, e.kind, e.tick)
	}

	return e, nil
}

// decoder reads the fields of a payload. After the first field that does not fit it reads zeroes
// and keeps the error.
type decoder struct {
	b   []byte
	err error
}

var errShort = errors.New("payload ends early")

func (d *decoder) fail() {
	d.err = errShort
	d.b = nil
}

func (d *decoder) byte() byte {
	if len(d.b) < 1 {
		d.fail()

		return 0
	}

	v := d.b[0]
	d.b = d.b[1:]

	return v
}

func (d *decoder) u32() uint32 {
	if len(d.b) < 4 {
		d.fail()

		return 0
	}

	v := binary.LittleEndian.Uint32(d.b)
	d.b = d.b[4:]

	return v
}

func (d *decoder) u64() uint64 {
	if len(d.b) < 8 {
		d.fail()

		return 0
	}

	v := binary.LittleEndian.Uint64(d.b)
	d.b = d.b[8:]

	return v
}

func (d *decoder) uvarint() uint64 {
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		d.fail()

		return 0
	}

	d.b = d.b[n:]

	return v
}

func (d *decoder) bytes(n int) []byte {
	if n < 0 || len(d.b) < n {
		d.fail()

		return nil
	}

	v := d.b[:n:n]
	d.b = d.b[n:]

	return v
}

// length reads a length that the rest of the payload must be able to hold.
func (d *decoder) length() int {
	v := d.uvarint()
	if v > uint64(len(d.b)) {
		d.fail()

		return 0
	}

	return int(v) //nolint:gosec // at most len(d.b)
}

// replies reads the replies of a commit record: see appendCommit. The indexes must ascend.
func (d *decoder) replies() []loggedReply {
	// Every reply takes at least three bytes, which bounds the count a payload can honestly claim.
	const minReplyLen = 3

	count := d.uvarint()
	if count > uint64(len(d.b)/minReplyLen) {
		d.fail()

		return nil
	}

	if count == 0 {
		return nil
	}

	replies := make([]loggedReply, count)
	next := uint64(0)

	for i := range replies {
		input := d.uvarint()
		if input < next || input > uint64(maxFrameLen) {
			d.fail()

			return nil
		}

		next = input + 1
		replies[i] = loggedReply{input: int(input), code: d.bytes(d.length()), message: d.bytes(d.length())}
	}

	if d.err != nil {
		return nil
	}

	return replies
}

func (d *decoder) inputs() []rawInput {
	// Every input takes at least seven bytes, which bounds the count a payload can honestly claim.
	const minInputLen = 7

	count := d.uvarint()
	if count > uint64(len(d.b)/minInputLen) {
		d.fail()

		return nil
	}

	inputs := make([]rawInput, count)

	for i := range inputs {
		in := &inputs[i]
		in.sender = d.bytes(d.length())
		in.seq = d.uvarint()

		switch typ := d.uvarint(); {
		case typ == ackMark:
			in.ack = true
		case typ > ackMark:
			d.fail()
		default:
			in.typeID = uint32(typ) //nolint:gosec // below ackMark, which is the first number 32 bits cannot hold
		}

		n := d.u32()
		if n == 0 {
			in.isNil = true

			continue
		}

		in.body = d.bytes(int(n - 1))
	}

	if d.err != nil {
		return nil
	}

	return inputs
}
