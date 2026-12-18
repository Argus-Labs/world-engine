package session

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
)

// MaxSeq is the highest sequence number a command may have. A command is handed to the shard
// under a number that carries its sequence space above it: see [Memory].
const MaxSeq = 1<<seqBits - 1

// MaxSpace is the highest number a sequence space may have.
const MaxSpace = 1<<spaceBits - 1

const (
	// seqBits is how many bits of a sealed number are the client's own, and spaceBits how many
	// are its sequence space.
	seqBits   = 32
	spaceBits = 31
	// sealedBit marks a sealed number. A number without it carries no sequence space: the inputs
	// of the host and the ones a link brings carry numbers that mean something else.
	sealedBit = 1 << (seqBits + spaceBits)
)

// seal returns the number a command is handed to the shard under: the mark of a sealed number,
// and its sequence space above its client's number.
func seal(space uint32, seq uint64) uint64 {
	return sealedBit | uint64(space)<<seqBits | seq
}

// unseal takes a number apart. The space is zero for a number that carries none, and the number
// is then the client's as it stands.
func unseal(sealed uint64) (uint32, uint64) {
	if sealed&sealedBit == 0 {
		return 0, sealed
	}

	return uint32((sealed &^ sealedBit) >> seqBits), sealed & MaxSeq
}

// remembered reports whether an identity's commands are remembered across a restart. The host's
// own inputs and the ones a link brings from another shard carry sequence numbers that mean
// something else.
func remembered(id world.Identity) bool {
	if id == "" || id.IsHost() {
		return false
	}

	_, shard := id.Address()

	return !shard
}

// ErrMemory reports a snapshot section that [Memory.Restore] cannot read.
var ErrMemory = errors.New("transport: the sequence memory of a snapshot does not decode")

// memoryVersion is the layout of the section Memory writes into a snapshot.
const memoryVersion = 1

// Memory is what a session service remembers of its clients' commands: for every identity, the
// sequence space its numbers are counted in, and its most recent numbers with the replies they
// were given. It is what makes a command run at most once however often its client sends it.
//
// The memory is a function of the ticks the shard ran, so it can outlive the process: a host
// encodes it with [Memory.Encode] or [Memory.AppendEncode] into every snapshot's opaque session
// memory section, restores it on restart with [Memory.Restore], seeds any fatal-tick commands
// recorded in its halt record with [Memory.Poison], and then hands the memory to its server
// ([Options.Memory]). After that it is the server's: only the goroutine that ticks the shard
// touches it, Encode included.
//
// Only what a tick answered (or was poisoned by a fatal halt) is in a snapshot. A number the
// transport answered itself, for an identity over its rate limit or a payload that did not
// decode, is forgotten on restart, which is safe because such a command never ran and a client
// that sends it again has it judged anew. The identities of the host and of other shards are not
// remembered: see the links of package server.
type Memory struct {
	window  uint64
	senders map[world.Identity]*sender
	// sorted is scratch for AppendEncode.
	sorted []*sender
}

// NewMemory returns an empty memory that keeps window numbers of each identity, or
// [DefaultDedupeWindow] for a window of zero. A server must be configured with the same window,
// and refuses one below [MinDedupeWindow].
func NewMemory(window int) *Memory {
	if window <= 0 {
		window = DefaultDedupeWindow
	}

	return &Memory{window: uint64(window), senders: make(map[world.Identity]*sender)}
}

// sender returns what is remembered of id, which is nothing yet for an identity not seen before.
func (m *Memory) sender(id world.Identity) *sender {
	st := m.senders[id]
	if st == nil {
		st = &sender{identity: id}
		m.senders[id] = st
	}

	return st
}

// slot grows the reply history on demand. A spectator needs none, and most
// short visits use only the first few slots. Always take the modulus against
// the configured window so growth preserves both indexes and snapshot order.
func (m *Memory) slot(st *sender, seq uint64) *answer {
	index := seq % m.window
	if index >= uint64(len(st.ring)) {
		n := min(m.window, max(16, index+1, 2*uint64(len(st.ring))))
		ring := make([]answer, n)
		copy(ring, st.ring)
		st.ring = ring
	}

	return &st.ring[index]
}

// Identities returns how many identities the memory holds something of.
func (m *Memory) Identities() int {
	return len(m.senders)
}

// top returns the highest sequence space the memory holds.
func (m *Memory) top() uint32 {
	top := uint32(0)

	for _, st := range m.senders {
		top = max(top, st.space)
	}

	return top
}

// Poison records a command from a halted tick as answered with REPLY_CODE_INTERNAL so that when
// its client reconnects after a restart and retries the command, the shard replies immediately
// without admitting the command into the simulation again.
//
// Call Poison after [Memory.Restore] and before passing the memory to [New]. Invalid arguments
// (an unremembered identity, or a zero or out-of-range space or sequence number) are ignored, as
// are sequence numbers already answered by an earlier committed tick or older than the window.
func (m *Memory) Poison(id world.Identity, space, seq uint64) {
	if !remembered(id) || space == 0 || space > MaxSpace || seq == 0 || seq > MaxSeq {
		return
	}

	sp := uint32(space)
	st := m.sender(id)

	switch {
	case sp < st.space:
		return
	case sp > st.space:
		clear(st.ring)
		st.high, st.space = 0, sp
	}

	if seq+m.window <= st.high {
		return
	}

	slot := m.slot(st, seq)
	if slot.seq > seq || (slot.seq == seq && slot.tick != 0) {
		return
	}

	*slot = answer{
		seq:   seq,
		state: answerShard,
		tick:  0,
		code:  worldv3.ReplyCode_REPLY_CODE_INTERNAL,
	}
	st.high = max(st.high, seq)
}

// Encode returns the memory encoded for a snapshot's session memory section.
func (m *Memory) Encode() []byte {
	return m.AppendEncode(nil)
}

// AppendEncode appends the memory to dst, as the opaque session memory section of a snapshot,
// and returns it. Call it between ticks after [Server.Committed] has recorded the tick's replies.
func (m *Memory) AppendEncode(dst []byte) []byte {
	// In the order of the identities, so that the same memory is the same bytes.
	m.sorted = m.sorted[:0]

	for id, st := range m.senders {
		if st.space != 0 && remembered(id) {
			m.sorted = append(m.sorted, st)
		}
	}

	slices.SortFunc(m.sorted, func(a, b *sender) int {
		return cmp.Compare(a.identity, b.identity)
	})

	dst = append(dst, memoryVersion)
	dst = binary.AppendUvarint(dst, uint64(len(m.sorted)))

	for _, st := range m.sorted {
		dst = binary.AppendUvarint(dst, uint64(len(st.identity)))
		dst = append(dst, st.identity...)
		dst = binary.AppendUvarint(dst, uint64(st.space))
		dst = binary.AppendUvarint(dst, st.high)

		answered := 0

		for i := range st.ring {
			if st.ring[i].state == answerShard {
				answered++
			}
		}

		dst = binary.AppendUvarint(dst, uint64(answered))

		for i := range st.ring {
			a := &st.ring[i]
			if a.state != answerShard {
				continue
			}

			dst = binary.AppendUvarint(dst, a.seq)
			dst = binary.AppendUvarint(dst, uint64(a.tick))
			dst = binary.AppendUvarint(dst, uint64(a.code)) //nolint:gosec // an enum value
			dst = binary.AppendUvarint(dst, uint64(len(a.message)))
			dst = append(dst, a.message...)
		}
	}

	clear(m.sorted)

	return dst
}

// Restore replaces the memory by what [Memory.Encode] or [Memory.AppendEncode] wrote when a
// snapshot was taken.
//
// An empty section restores an empty memory. A section that does not decode also leaves the
// memory empty and returns an error matching [ErrMemory]. An empty memory is always safe: a
// client that comes back is told that its sequence space is gone, and nothing it sent is taken
// for a repeat.
func (m *Memory) Restore(section []byte) error {
	clear(m.senders)

	if len(section) == 0 {
		return nil
	}

	if err := m.restore(section); err != nil {
		clear(m.senders)

		return fmt.Errorf("%w: %w", ErrMemory, err)
	}

	return nil
}

func (m *Memory) restore(section []byte) error {
	d := sectionReader{b: section}

	if version := d.byte(); version != memoryVersion {
		return fmt.Errorf("layout %d, and this build reads %d", version, memoryVersion)
	}

	for range d.count() {
		id := world.Identity(d.bytes())
		space := d.uvarint()
		high := d.uvarint()

		if d.err != nil {
			return d.err
		}

		if space == 0 || space > MaxSpace || !remembered(id) {
			return fmt.Errorf("identity %q counts in sequence space %d", id, space)
		}

		st := m.sender(id)
		st.space, st.high = uint32(space), high

		if err := m.restoreAnswers(&d, st); err != nil {
			return err
		}
	}

	if d.err == nil && len(d.b) != 0 {
		return fmt.Errorf("%d bytes follow the last identity", len(d.b))
	}

	return d.err
}

// restoreAnswers reads the answers a section holds for one identity into its ring.
func (m *Memory) restoreAnswers(d *sectionReader, st *sender) error {
	for range d.count() {
		a := answer{state: answerShard}
		a.seq = d.uvarint()
		a.tick = world.TickNum(d.uvarint())
		a.code = worldv3.ReplyCode(d.uvarint()) //nolint:gosec // an enum value this build wrote
		a.message = string(d.bytes())

		if d.err != nil {
			return d.err
		}

		if a.seq == 0 || a.seq > st.high {
			return fmt.Errorf("identity %q has an answer to number %d above its highest, %d",
				st.identity, a.seq, st.high)
		}

		// A memory written with a larger window than this one keeps what still fits: the numbers
		// within this window of the highest.
		if a.seq+m.window <= st.high {
			continue
		}

		if slot := m.slot(st, a.seq); slot.seq < a.seq {
			*slot = a
		}
	}

	return nil
}

var errSectionShort = errors.New("the section ends early")

// sectionReader reads what AppendEncode wrote. After a failure every read returns zero.
type sectionReader struct {
	b   []byte
	err error
}

func (d *sectionReader) fail() {
	d.err, d.b = errSectionShort, nil
}

func (d *sectionReader) byte() byte {
	if len(d.b) == 0 {
		d.fail()

		return 0
	}

	v := d.b[0]
	d.b = d.b[1:]

	return v
}

func (d *sectionReader) uvarint() uint64 {
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		d.fail()

		return 0
	}

	d.b = d.b[n:]

	return v
}

// count reads how many entries follow. No entry is shorter than a byte, so a count above the
// bytes that are left is of a section that was cut short.
func (d *sectionReader) count() int {
	n := d.uvarint()
	if n > uint64(len(d.b)) {
		d.fail()

		return 0
	}

	return int(n) //nolint:gosec // at most the length of a slice
}

func (d *sectionReader) bytes() []byte {
	n := d.uvarint()
	if n > uint64(len(d.b)) {
		d.fail()

		return nil
	}

	v := d.b[:n]
	d.b = d.b[n:]

	return v
}
