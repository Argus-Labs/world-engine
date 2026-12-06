package transport

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// MaxSeq is the highest sequence number a command may have in a sequence space that is named to
// its client, which is every client that sends the reconnect token field. Such a command is
// handed to the shard, and so logged by a journal, under a number that carries its sequence space
// above it: see [Memory]. A client from before the token counts as it always did, with numbers of
// any size.
const MaxSeq = 1<<seqBits - 1

// MaxSpace is the highest number a sequence space may have.
const MaxSpace = 1<<spaceBits - 1

const (
	// seqBits is how many bits of a sealed number are the client's own, and spaceBits how many
	// are its sequence space.
	seqBits   = 32
	spaceBits = 31
	// sealedBit marks a sealed number. A number without it is a client's own and nothing else:
	// that of a command from a client from before the token, or one a build from before the
	// sequence spaces logged. Neither ever set the bit: the first is refused a number that has
	// it, and the second took its clients' counts, which start at 1, or follow a clock.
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

// remembered reports whether an identity's commands are remembered across a restart. The log
// holds the inputs of sessions and of links side by side, and tells them apart by their sender:
// the host's own inputs and the ones a link brings from another shard carry sequence numbers that
// mean something else.
func remembered(id cardinal.Identity) bool {
	if id == "" || id.IsHost() {
		return false
	}

	_, shard := id.Shard()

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
// The memory is a function of the ticks the shard ran, so it can outlive the process, the way an
// applied-record of messages between shards does: it is stored with every snapshot of the shard,
// and the ticks a recovery runs again bring it forward. A host with a journal makes one, gives
// the journal [Memory.AppendSnapshot] for its snapshots' host section, calls [Memory.Restore] with
// the section of the snapshot a recovery started from and [Memory.Replay] with every tick it ran
// again, and then hands the memory to its server ([Options.Memory]). After that it is the
// server's: only the goroutine that ticks the shard touches it, AppendSnapshot included.
//
// What the log holds of a command is its sender and its number, so the number a command is handed
// to the shard under carries its sequence space above the client's own number, which is why that
// one ends at [MaxSeq]. A recovery reads the space back from the reply of every tick it runs
// again: a command of a space newer than the one it remembers for the identity starts the
// identity's memory over in that space, as the session that opened the space did in the run that
// was lost.
//
// The sequence space of a client from before the reconnect token is the exception. Such a client
// was never told which space it counts in and cannot ask for it back, so nothing of its space
// needs to outlive the process, and its numbers, which were of any size before there were spaces
// and still are, are handed to the shard as they came. The memory remembers them while the
// process lives, stores nothing of them, and a recovery finds no space in them.
//
// Only what a tick answered is in a snapshot. A number the transport answered itself, for an
// identity over its rate limit or a payload that did not decode, is in no log: after a restart it
// is forgotten, which is safe, because such a command never ran, and a client that sends it again
// has it judged anew. The identities of the host and of other shards are not remembered: see the
// links of package host.
type Memory struct {
	window  int
	senders map[cardinal.Identity]*sender
	// sorted is scratch for AppendSnapshot.
	sorted []*sender
	// unread is set by a Restore that could not read its section: the memory then stays empty
	// until the recovery is over, which is when a server takes it.
	unread bool
}

// NewMemory returns an empty memory that keeps window numbers of each identity, or
// [DefaultDedupeWindow] for a window of zero. A server must be configured with the same window.
func NewMemory(window int) *Memory {
	if window <= 0 {
		window = DefaultDedupeWindow
	}

	return &Memory{window: window, senders: make(map[cardinal.Identity]*sender)}
}

// sender returns what is remembered of id, which is nothing yet for an identity not seen before.
func (m *Memory) sender(id cardinal.Identity) *sender {
	st := m.senders[id]
	if st == nil {
		st = &sender{identity: id, ring: make([]answer, m.window)}
		m.senders[id] = st
	}

	return st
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

// Replay brings the memory forward by one tick a recovery ran again: every reply to a command of
// a session is remembered as the live run remembered it. A host passes it the result its
// journal's OnRecoveredTick gets.
//
// After a Restore that could not read its section, Replay remembers nothing, and neither does a
// snapshot the recovery takes. The ticks after a snapshot hold only the end of what a sequence
// space counted before it: brought forward on their own they would make a space that looks kept,
// in which a command from before the snapshot, sent again, is a number never seen, and runs a
// second time.
func (m *Memory) Replay(res cardinal.TickResult) {
	if m.unread {
		return
	}

	m.record(res.Tick, res.Replies)
}

// record remembers the replies of one tick. The replies are the shard's, with the numbers their
// inputs were handed in under.
func (m *Memory) record(tick cardinal.TickNum, replies []cardinal.Reply) {
	for i := range replies {
		r := &replies[i]

		space, seq := unseal(r.Seq)
		if space == 0 || seq == 0 || !remembered(r.Sender) {
			continue
		}

		st := m.sender(r.Sender)

		switch {
		case space < st.space:
			// A command of a space that was replaced before it ran. The live run drops those
			// before they reach a tick, so the log holds none.
			continue
		case space > st.space:
			// The first command of a space the identity started after everything remembered so far.
			clear(st.ring)
			st.high, st.space = 0, space
		}

		slot := &st.ring[seq%uint64(len(st.ring))]
		if slot.seq > seq {
			// The number is older than the window: a newer one has its place.
			continue
		}

		*slot = answer{seq: seq, state: answerShard, tick: tick, code: replyCode(r.Code), message: r.Message}
		st.high = max(st.high, seq)
	}
}

// AppendSnapshot appends the memory to dst, as the host section of a snapshot of the shard, and
// returns it. Its signature is that of the journal's SnapshotExtra option.
//
// A snapshot at a snapshot tick is taken inside the tick's run, before the server has been told
// the tick's replies: res is then that tick's result, and its replies are remembered first, so
// that the section is as of the snapshot's tick. Between ticks res is nil.
func (m *Memory) AppendSnapshot(dst []byte, res *cardinal.TickResult) []byte {
	// A recovery runs the log's last record again as a live tick, snapshot and all, when the log
	// has no commit record for it: that tick is one it runs again, and is remembered as Replay
	// would remember it.
	if res != nil && !m.unread {
		m.record(res.Tick, res.Replies)
	}

	// In the order of the identities, so that the same memory is the same bytes.
	m.sorted = m.sorted[:0]

	for id, st := range m.senders {
		if st.space != 0 && !st.plain && remembered(id) {
			m.sorted = append(m.sorted, st)
		}
	}

	slices.SortFunc(m.sorted, func(a, b *sender) int {
		switch {
		case a.identity < b.identity:
			return -1
		case a.identity > b.identity:
			return 1
		default:
			return 0
		}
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

// Restore replaces the memory by the one a snapshot's host section holds: what AppendSnapshot
// wrote when the snapshot was taken. A host calls it from its journal's OnRecoveredSnapshot.
//
// A snapshot with no section, one of a build from before the memory was stored, restores an empty
// memory: the ticks after it bring forward the spaces that started since, and the commands of
// that older build carry no space. A section that does not decode restores an empty memory too,
// which then stays empty until the recovery is over ([Memory.Replay]), and Restore returns an
// error that matches [ErrMemory]. An empty memory is always safe: a client that comes back is
// told that its sequence space is gone, and nothing it sent is taken for a repeat.
func (m *Memory) Restore(section []byte) error {
	clear(m.senders)
	m.unread = false

	if len(section) == 0 {
		return nil
	}

	if err := m.restore(section); err != nil {
		clear(m.senders)
		m.unread = true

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
		id := cardinal.Identity(d.bytes())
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

		if err := restoreAnswers(&d, st); err != nil {
			return err
		}
	}

	if d.err == nil && len(d.b) != 0 {
		return fmt.Errorf("%d bytes follow the last identity", len(d.b))
	}

	return d.err
}

// restoreAnswers reads the answers a section holds for one identity into its ring.
func restoreAnswers(d *sectionReader, st *sender) error {
	for range d.count() {
		a := answer{state: answerShard}
		a.seq = d.uvarint()
		a.tick = cardinal.TickNum(d.uvarint())
		a.code = cardinalv2.ReplyCode(d.uvarint()) //nolint:gosec // an enum value this build wrote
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
		if a.seq+uint64(len(st.ring)) <= st.high {
			continue
		}

		if slot := &st.ring[a.seq%uint64(len(st.ring))]; slot.seq < a.seq {
			*slot = a
		}
	}

	return nil
}

var errSectionShort = errors.New("the section ends early")

// sectionReader reads what AppendSnapshot wrote. After a failure every read returns zero.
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
