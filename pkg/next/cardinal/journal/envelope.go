package journal

import (
	"encoding/binary"
	"fmt"
)

// A stored snapshot is an envelope around the state bytes of wire.EncodeState. The envelope makes
// the snapshot stand alone: it says which tick and digest the state is at, which build wrote it,
// which revision of the cardinal.lock (wire.Revision) the state was encoded under, and carries
// the text of that lock, so that a later build whose types have grown can still decode it with
// wire.DecodeStateFrom. A CRC-32C over everything
// before it ends the envelope, so a snapshot damaged in storage is told from a good one before
// anything is loaded.
//
// Layout, little-endian:
//
//	magic "CJS1", version u32
//	tick u64, digest u64, genesis i64
//	tick rate u32, epoch u32
//	schema hash [32], config hash [32], simulation version [32], lock revision [32]
//	lock length u32, state length u32
//	lock text, state bytes
//	host section, its length u32    (version 3 only)
//	crc32c u32
//
// Version 3 adds the host's section: bytes the journal does not read, which the host that drives
// the shard fills when the snapshot is taken and gets back when a recovery starts from it (see
// Options.SnapshotExtra). The length follows the section because the section is appended after
// the state, whose own length is only known then. A journal whose host has no section writes
// version 2, and every build reads both.
const (
	snapshotMagic = "CJS1"
	// snapshotVersion is 2 since the envelope carries the simulation version and the lock
	// revision, and snapshotVersionExtra is that layout with a host section.
	snapshotVersion      = 2
	snapshotVersionExtra = 3
	// envelopeFixedLen is the length of everything before the lock text.
	envelopeFixedLen = 4 + 4 + 8 + 8 + 8 + 4 + 4 + 32 + 32 + 32 + 32 + 4 + 4
	// envelopeStateLenAt is where the state length is written once the state has been appended.
	envelopeStateLenAt = envelopeFixedLen - 4
	envelopeCRCLen     = 4
)

// envelope is the decoded header of a stored snapshot.
type envelope struct {
	tick     uint64
	digest   uint64
	genesis  int64
	tickRate uint32
	epoch    uint32
	schema   [32]byte
	config   [32]byte
	// simVersion is the simulation version of the build that took the snapshot, or zero. A
	// recovery may start from a snapshot of any version: it is there for diagnostics.
	simVersion [32]byte
	// revision is the ID of the revision of the cardinal.lock the state was encoded under (see
	// wire.Revision): the lock's own, the last of its history. A build loads the snapshot only
	// when its own lock's history holds it.
	revision [32]byte
	// lock is the text of the cardinal.lock the state was encoded under.
	lock string
	// state is the encoding of the shard's state. It aliases the snapshot's bytes.
	state []byte
	// hasExtra says that the envelope has a host section, and extra is the section. It aliases
	// the snapshot's bytes.
	hasExtra bool
	extra    []byte
}

// beginEnvelope appends everything that comes before the state bytes. The caller appends the
// state and calls endEnvelope.
func beginEnvelope(b []byte, e *envelope) []byte {
	version := uint32(snapshotVersion)
	if e.hasExtra {
		version = snapshotVersionExtra
	}

	b = append(b, snapshotMagic...)
	b = binary.LittleEndian.AppendUint32(b, version)
	b = binary.LittleEndian.AppendUint64(b, e.tick)
	b = binary.LittleEndian.AppendUint64(b, e.digest)
	b = binary.LittleEndian.AppendUint64(b, uint64(e.genesis)) //nolint:gosec // bit pattern of a time
	b = binary.LittleEndian.AppendUint32(b, e.tickRate)
	b = binary.LittleEndian.AppendUint32(b, e.epoch)
	b = append(b, e.schema[:]...)
	b = append(b, e.config[:]...)
	b = append(b, e.simVersion[:]...)
	b = append(b, e.revision[:]...)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(e.lock))) //nolint:gosec // a lock is far below 4 GiB
	b = binary.LittleEndian.AppendUint32(b, 0)

	return append(b, e.lock...)
}

// endEnvelope records the length of the state appended since beginEnvelope. b holds the envelope
// alone. An envelope with a host section gets it next, through endExtra. The checksum is still
// missing: sealEnvelope appends it, which the journal leaves to its writer so that the tick loop
// does not pay for it.
func endEnvelope(b []byte, lockLen int) error {
	stateLen := len(b) - envelopeFixedLen - lockLen
	if stateLen < 0 || uint64(stateLen) > uint64(^uint32(0)) {
		return fmt.Errorf("journal: a snapshot of %d bytes does not fit the envelope", stateLen)
	}

	binary.LittleEndian.PutUint32(b[envelopeStateLenAt:], uint32(stateLen))

	return nil
}

// endExtra ends the host section of an envelope: the bytes appended to b since from, which is
// where endEnvelope left it.
func endExtra(b []byte, from int) ([]byte, error) {
	n := len(b) - from
	if n < 0 || uint64(n) > uint64(^uint32(0)) {
		return b, fmt.Errorf("journal: a host section of %d bytes does not fit the envelope", n)
	}

	return binary.LittleEndian.AppendUint32(b, uint32(n)), nil
}

// sealEnvelope appends the checksum of everything in b.
func sealEnvelope(b []byte) []byte {
	return binary.LittleEndian.AppendUint32(b, checksum(b))
}

// decodeEnvelope checks a stored snapshot's framing and checksum and returns its header. The
// state bytes are not looked at.
func decodeEnvelope(data []byte) (envelope, error) {
	var e envelope

	if len(data) < envelopeFixedLen+envelopeCRCLen {
		return e, fmt.Errorf("%w: a snapshot of %d bytes is too short", ErrCorrupt, len(data))
	}

	body := data[:len(data)-envelopeCRCLen]
	if checksum(body) != binary.LittleEndian.Uint32(data[len(body):]) {
		return e, fmt.Errorf("%w: snapshot checksum mismatch", ErrCorrupt)
	}

	d := decoder{b: body}

	if magic := d.bytes(len(snapshotMagic)); string(magic) != snapshotMagic {
		return e, fmt.Errorf("%w: not a journal snapshot", ErrCorrupt)
	}

	version := d.u32()
	if version != snapshotVersion && version != snapshotVersionExtra {
		return e, fmt.Errorf("%w: snapshot format %d is not supported", ErrCorrupt, version)
	}

	e.tick = d.u64()
	e.digest = d.u64()
	e.genesis = int64(d.u64()) //nolint:gosec // bit pattern of a time
	e.tickRate = d.u32()
	e.epoch = d.u32()
	copy(e.schema[:], d.bytes(len(e.schema)))
	copy(e.config[:], d.bytes(len(e.config)))
	copy(e.simVersion[:], d.bytes(len(e.simVersion)))
	copy(e.revision[:], d.bytes(len(e.revision)))

	lockLen, stateLen := d.u32(), d.u32()
	e.lock = string(d.bytes(int(lockLen)))
	e.state = d.bytes(int(stateLen))

	if version == snapshotVersionExtra && d.err == nil {
		// What is left is the section and, after it, its length.
		const lenLen = 4

		if len(d.b) < lenLen {
			return e, fmt.Errorf("%w: malformed snapshot envelope", ErrCorrupt)
		}

		n := len(d.b) - lenLen
		if int64(binary.LittleEndian.Uint32(d.b[n:])) != int64(n) {
			return e, fmt.Errorf("%w: malformed snapshot envelope", ErrCorrupt)
		}

		e.hasExtra, e.extra = true, d.bytes(n)
		_ = d.u32()
	}

	if d.err != nil || len(d.b) != 0 {
		return e, fmt.Errorf("%w: malformed snapshot envelope", ErrCorrupt)
	}

	return e, nil
}
