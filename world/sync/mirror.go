package sync

import (
	"fmt"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
)

// DecodedHello is a decoded ServerHello message.
type DecodedHello struct {
	Status         HelloStatus
	SchemaHash     string
	SchemaRevision uint64
	TickRateHz     uint32
	SessionID      string
	Message        string
}

// DecodedEvent is one wire event after Broadcast/To orderIdx merge.
type DecodedEvent struct {
	OrderIdx uint32
	TypeID   uint32
	Payload  []byte
}

// DecodedReply is one command reply decoded from a Tick frame's ownBlock.
type DecodedReply struct {
	Seq     uint64
	Code    world.ReplyCode
	Message string
}

// DecodedTick holds the decoded results of applying one Tick frame.
type DecodedTick struct {
	Tick    world.TickNum
	Reset   bool
	Events  []DecodedEvent
	Replies []DecodedReply
}

// Mirror applies Slim v4 Baseline, CompressedBaseline, and Tick frames on a Go client.
// Unknown store TypeIDs are skipped cleanly, and Broadcast + To events are merged in exact
// OrderIdx order.
type Mirror struct {
	Tick       world.TickNum
	Maps       map[uint32]map[string][]byte // typeID -> encoded key string -> encoded value bytes
	Vars       map[uint32][]byte            // typeID -> encoded value bytes
	PlayerVars map[uint32][]byte            // typeID -> encoded value bytes
	KnownMaps  map[uint32]bool              // optional filter; nil accepts all typeIDs
	KnownVars  map[uint32]bool
}

// NewMirror returns an empty Go client [Mirror].
func NewMirror() *Mirror {
	return &Mirror{
		Maps:       make(map[uint32]map[string][]byte),
		Vars:       make(map[uint32][]byte),
		PlayerVars: make(map[uint32][]byte),
	}
}

// DecodeServerHello decodes a raw ServerHello frame.
func DecodeServerHello(raw []byte) (DecodedHello, error) {
	r := msgpack.NewReader(raw)

	n, err := r.ReadArrayLen()
	if err != nil || n != 2 {
		return DecodedHello{}, fmt.Errorf("%w: server hello envelope", ErrBadFrame)
	}

	kind, err := r.ReadUint()
	if err != nil || kind != uint64(ServerFrameHello) {
		return DecodedHello{}, fmt.Errorf("%w: expected server hello", ErrBadFrame)
	}

	f, err := r.ReadArrayLen()
	if err != nil || f < 6 {
		return DecodedHello{}, fmt.Errorf("%w: server hello fields", ErrBadFrame)
	}

	status, err := r.ReadUint()
	if err != nil {
		return DecodedHello{}, err
	}

	hash, err := r.ReadString()
	if err != nil {
		return DecodedHello{}, err
	}

	rev, err := r.ReadUint()
	if err != nil {
		return DecodedHello{}, err
	}

	rate, err := r.ReadUint()
	if err != nil {
		return DecodedHello{}, err
	}

	sessID, err := r.ReadString()
	if err != nil {
		return DecodedHello{}, err
	}

	msg, err := r.ReadString()
	if err != nil {
		return DecodedHello{}, err
	}

	for i := 6; i < f; i++ {
		if err := r.Skip(); err != nil {
			return DecodedHello{}, err
		}
	}

	return DecodedHello{
		Status:         HelloStatus(status), //nolint:gosec // G115: status is uint8 enum
		SchemaHash:     hash,
		SchemaRevision: rev,
		TickRateHz:     uint32(rate), //nolint:gosec // G115: tick rate fits uint32
		SessionID:      sessID,
		Message:        msg,
	}, nil
}

// DecodeGoodbye decodes a raw Goodbye frame.
func DecodeGoodbye(raw []byte) (GoodbyeReason, string, error) {
	r := msgpack.NewReader(raw)

	n, err := r.ReadArrayLen()
	if err != nil || n != 2 {
		return 0, "", fmt.Errorf("%w: goodbye envelope", ErrBadFrame)
	}

	kind, err := r.ReadUint()
	if err != nil || kind != uint64(ServerFrameGoodbye) {
		return 0, "", fmt.Errorf("%w: expected goodbye", ErrBadFrame)
	}

	f, err := r.ReadArrayLen()
	if err != nil || f < 2 {
		return 0, "", fmt.Errorf("%w: goodbye fields", ErrBadFrame)
	}

	reason, err := r.ReadUint()
	if err != nil {
		return 0, "", err
	}

	msg, err := r.ReadString()
	if err != nil {
		return 0, "", err
	}

	return GoodbyeReason(reason), msg, nil //nolint:gosec // G115: reason is uint8 enum
}

// ApplyFrame applies a Baseline, CompressedBaseline, or Tick frame to m.
func (m *Mirror) ApplyFrame(raw []byte) (uint8, DecodedTick, error) {
	r := msgpack.NewReader(raw)

	n, err := r.ReadArrayLen()
	if err != nil || n != 2 {
		return 0, DecodedTick{}, fmt.Errorf("%w: server frame envelope", ErrBadFrame)
	}

	kind, err := r.ReadUint()
	if err != nil {
		return 0, DecodedTick{}, err
	}

	switch uint8(kind) { //nolint:gosec // G115: frame kind is uint8
	case ServerFrameBaseline:
		err := m.applyBaselineBody(&r)
		return ServerFrameBaseline, DecodedTick{Tick: m.Tick}, err
	case ServerFrameCompressedBaseline:
		cnt, err := r.ReadArrayLen()
		if err != nil || cnt < 1 {
			return ServerFrameCompressedBaseline, DecodedTick{}, fmt.Errorf("%w: compressed baseline", ErrBadFrame)
		}

		comp, err := r.ReadBytesView()
		if err != nil {
			return ServerFrameCompressedBaseline, DecodedTick{}, err
		}

		plain, err := DecompressDeflateRaw(comp, MaxDecompressedBaseline)
		if err != nil {
			return ServerFrameCompressedBaseline, DecodedTick{}, err
		}

		br := msgpack.NewReader(plain)
		err = m.applyBaselineBody(&br)

		return ServerFrameCompressedBaseline, DecodedTick{Tick: m.Tick}, err
	case ServerFrameTick:
		dt, err := m.applyTickBody(&r)
		return ServerFrameTick, dt, err
	default:
		k := uint8(kind) //nolint:gosec // G115: frame kind is uint8
		return k, DecodedTick{}, fmt.Errorf("%w: unknown frame kind %d", ErrBadFrame, kind)
	}
}

func (m *Mirror) applyBaselineBody(r *msgpack.Reader) error {
	f, err := r.ReadArrayLen()
	if err != nil || f < 5 {
		return fmt.Errorf("%w: baseline body", ErrBadFrame)
	}

	tick, err := r.ReadUint()
	if err != nil {
		return err
	}

	if _, err := r.ReadBool(); err != nil {
		return err
	}

	clear(m.Maps)
	clear(m.Vars)
	clear(m.PlayerVars)
	m.Tick = world.TickNum(tick)

	if err := m.readMapUpsertSections(r); err != nil {
		return err
	}

	if err := m.readVarSections(r, m.Vars, m.KnownVars); err != nil {
		return err
	}

	return m.readVarSections(r, m.PlayerVars, nil)
}

func (m *Mirror) applyTickBody(r *msgpack.Reader) (DecodedTick, error) {
	f, err := r.ReadArrayLen()
	if err != nil || f < 4 {
		return DecodedTick{}, fmt.Errorf("%w: tick body", ErrBadFrame)
	}

	tick, err := r.ReadUint()
	if err != nil {
		return DecodedTick{}, err
	}

	reset, err := r.ReadBool()
	if err != nil {
		return DecodedTick{}, err
	}

	sharedBytes, err := r.ReadBytesView()
	if err != nil {
		return DecodedTick{}, err
	}

	ownBytes, err := r.ReadBytesView()
	if err != nil {
		return DecodedTick{}, err
	}

	if reset {
		clear(m.Maps)
		clear(m.Vars)
		clear(m.PlayerVars)
	}

	m.Tick = world.TickNum(tick)

	bcast, err := m.applySharedBlock(sharedBytes)
	if err != nil {
		return DecodedTick{}, err
	}

	toEvs, replies, err := m.applyOwnBlock(ownBytes)
	if err != nil {
		return DecodedTick{}, err
	}

	return DecodedTick{
		Tick:    m.Tick,
		Reset:   reset,
		Events:  mergeOrderedEvents(bcast, toEvs),
		Replies: replies,
	}, nil
}

func (m *Mirror) applySharedBlock(raw []byte) ([]DecodedEvent, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	r := msgpack.NewReader(raw)

	f, err := r.ReadArrayLen()
	if err != nil || f < 4 {
		return nil, fmt.Errorf("%w: shared block", ErrBadFrame)
	}

	if err := m.readMapUpsertSections(&r); err != nil {
		return nil, err
	}

	if err := m.readMapDeleteSections(&r); err != nil {
		return nil, err
	}

	if err := m.readVarSections(&r, m.Vars, m.KnownVars); err != nil {
		return nil, err
	}

	return readEventRun(&r)
}

func (m *Mirror) applyOwnBlock(raw []byte) ([]DecodedEvent, []DecodedReply, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}

	r := msgpack.NewReader(raw)

	f, err := r.ReadArrayLen()
	if err != nil || f < 4 {
		return nil, nil, fmt.Errorf("%w: own block", ErrBadFrame)
	}

	if err := m.readVarSections(&r, m.PlayerVars, nil); err != nil {
		return nil, nil, err
	}

	delN, err := r.ReadArrayLen()
	if err != nil {
		return nil, nil, err
	}

	for range delN {
		tid, err := r.ReadUint()
		if err != nil {
			return nil, nil, err
		}

		delete(m.PlayerVars, uint32(tid)) //nolint:gosec // G115: TypeID is uint32
	}

	toEvs, err := readEventRun(&r)
	if err != nil {
		return nil, nil, err
	}

	replies, err := readReplies(&r)

	return toEvs, replies, err
}

func (m *Mirror) readMapUpsertSections(r *msgpack.Reader) error {
	n, err := r.ReadArrayLen()
	if err != nil {
		return err
	}

	for range n {
		if pair, err := r.ReadArrayLen(); err != nil || pair != 2 {
			return fmt.Errorf("%w: map section pair", ErrBadFrame)
		}

		tidU64, err := r.ReadUint()
		if err != nil {
			return err
		}

		tid := uint32(tidU64) //nolint:gosec // G115: TypeID is uint32

		sec, err := r.ReadBytesView()
		if err != nil {
			return err
		}

		if m.KnownMaps != nil && !m.KnownMaps[tid] {
			continue
		}

		if err := m.applyMapUpserts(tid, sec); err != nil {
			return err
		}
	}

	return nil
}

func (m *Mirror) applyMapUpserts(tid uint32, sec []byte) error {
	tbl := m.Maps[tid]
	if tbl == nil {
		tbl = make(map[string][]byte)
		m.Maps[tid] = tbl
	}

	sr := msgpack.NewReader(sec)

	rows, err := sr.ReadArrayLen()
	if err != nil {
		return err
	}

	for range rows {
		if pair, err := sr.ReadArrayLen(); err != nil || pair != 2 {
			return fmt.Errorf("%w: map row pair", ErrBadFrame)
		}

		kStart := sr.Pos()
		if err := sr.Skip(); err != nil {
			return err
		}

		keyBytes := sec[kStart:sr.Pos()]

		vStart := sr.Pos()
		if err := sr.Skip(); err != nil {
			return err
		}

		valCopy := make([]byte, sr.Pos()-vStart)
		copy(valCopy, sec[vStart:sr.Pos()])
		tbl[string(keyBytes)] = valCopy
	}

	return nil
}

func (m *Mirror) readMapDeleteSections(r *msgpack.Reader) error {
	n, err := r.ReadArrayLen()
	if err != nil {
		return err
	}

	for range n {
		if pair, err := r.ReadArrayLen(); err != nil || pair != 2 {
			return fmt.Errorf("%w: map delete pair", ErrBadFrame)
		}

		tidU64, err := r.ReadUint()
		if err != nil {
			return err
		}

		tid := uint32(tidU64) //nolint:gosec // G115: TypeID is uint32

		sec, err := r.ReadBytesView()
		if err != nil {
			return err
		}

		tbl := m.Maps[tid]
		if tbl == nil {
			continue
		}

		sr := msgpack.NewReader(sec)

		keys, err := sr.ReadArrayLen()
		if err != nil {
			return err
		}

		for range keys {
			kStart := sr.Pos()
			if err := sr.Skip(); err != nil {
				return err
			}

			delete(tbl, string(sec[kStart:sr.Pos()]))
		}
	}

	return nil
}

func (m *Mirror) readVarSections(r *msgpack.Reader, dst map[uint32][]byte, filter map[uint32]bool) error {
	n, err := r.ReadArrayLen()
	if err != nil {
		return err
	}

	for range n {
		if pair, err := r.ReadArrayLen(); err != nil || pair != 2 {
			return fmt.Errorf("%w: var section pair", ErrBadFrame)
		}

		tidU64, err := r.ReadUint()
		if err != nil {
			return err
		}

		tid := uint32(tidU64) //nolint:gosec // G115: TypeID is uint32

		val, err := r.ReadBytes()
		if err != nil {
			return err
		}

		if filter != nil && !filter[tid] {
			continue
		}

		dst[tid] = val
	}

	return nil
}

func readEventRun(r *msgpack.Reader) ([]DecodedEvent, error) {
	n, err := r.ReadArrayLen()
	if err != nil {
		return nil, err
	}

	out := make([]DecodedEvent, 0, n)
	for range n {
		f, err := r.ReadArrayLen()
		if err != nil || f < 3 {
			return nil, fmt.Errorf("%w: event tuple", ErrBadFrame)
		}

		ord, err := r.ReadUint()
		if err != nil {
			return nil, err
		}

		tid, err := r.ReadUint()
		if err != nil {
			return nil, err
		}

		payload, err := r.ReadBytes()
		if err != nil {
			return nil, err
		}

		out = append(out, DecodedEvent{
			OrderIdx: uint32(ord), //nolint:gosec // G115: per-tick event index fits uint32
			TypeID:   uint32(tid), //nolint:gosec // G115: TypeID is uint32
			Payload:  payload,
		})
	}

	return out, nil
}

func readReplies(r *msgpack.Reader) ([]DecodedReply, error) {
	n, err := r.ReadArrayLen()
	if err != nil {
		return nil, err
	}

	out := make([]DecodedReply, 0, n)
	for range n {
		f, err := r.ReadArrayLen()
		if err != nil || f < 3 {
			return nil, fmt.Errorf("%w: reply tuple", ErrBadFrame)
		}

		seq, err := r.ReadUint()
		if err != nil {
			return nil, err
		}

		code, err := r.ReadUint()
		if err != nil {
			return nil, err
		}

		msg, err := r.ReadString()
		if err != nil {
			return nil, err
		}

		out = append(out, DecodedReply{
			Seq:     seq,
			Code:    world.ReplyCode(code), //nolint:gosec // G115: ReplyCode is uint8
			Message: msg,
		})
	}

	return out, nil
}

func mergeOrderedEvents(a, b []DecodedEvent) []DecodedEvent {
	if len(b) == 0 {
		return a
	}

	if len(a) == 0 {
		return b
	}

	out := make([]DecodedEvent, 0, len(a)+len(b))
	ia, ib := 0, 0

	for ia < len(a) || ib < len(b) {
		if ib >= len(b) || (ia < len(a) && a[ia].OrderIdx < b[ib].OrderIdx) {
			out = append(out, a[ia])
			ia++
		} else {
			out = append(out, b[ib])
			ib++
		}
	}

	return out
}
