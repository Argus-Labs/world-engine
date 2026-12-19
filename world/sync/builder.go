package sync

import (
	"slices"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
)

// TickFrames holds the encoded frames for one committed tick.
//
// SharedFrame is the complete Tick frame for every session with no per-player ownBlock (encoded
// once and shared by reference). PerPlayer maps only those identities that have private SyncPlayer
// changes, To events, or command replies to their individual Tick frames.
type TickFrames struct {
	Tick        world.TickNum
	SharedFrame []byte
	PerPlayer   map[world.Identity][]byte
}

// FrameFor returns the encoded Tick frame for id (its dedicated frame if present, else SharedFrame).
func (tf *TickFrames) FrameFor(id world.Identity) []byte {
	if custom, ok := tf.PerPlayer[id]; ok {
		return custom
	}

	return tf.SharedFrame
}

// Builder encodes Slim v4 Baseline and Tick frames from a [world.World].
// Drive Builder from the same tick-loop goroutine that ticks the world.
type Builder struct {
	w           *world.World
	syncMaps    []world.SyncMapReader
	syncVars    []world.SyncVarReader
	syncPlayers []world.SyncPlayerReader

	// Reusable scratch buffers (zero-alloc steady-state BuildTick).
	sharedBuf    []byte
	secBuf       []byte
	sharedFrame  []byte
	ownBuf       []byte
	perIDScratch map[world.Identity]*ownBucket
	activeIDs    []world.Identity
	sectionBytes [][]byte
	sectionIDs   []uint32
}

type ownBucket struct {
	playerUpserts []sectionSlice
	playerDeletes []uint32
	toEvents      []world.EmittedEvent
	replies       []world.Reply
}

type sectionSlice struct {
	typeID uint32
	bytes  []byte
}

// NewBuilder creates a [Builder] bound to w.
func NewBuilder(w *world.World) *Builder {
	return &Builder{
		w:            w,
		syncMaps:     w.SyncMaps(),
		syncVars:     w.SyncVars(),
		syncPlayers:  w.SyncPlayers(),
		perIDScratch: make(map[world.Identity]*ownBucket),
	}
}

// BuildBaseline encodes a complete baseline frame for id at the world's current tick boundary.
// Baselines larger than [BaselineCompressThreshold] are compressed as [ServerFrameCompressedBaseline].
func (b *Builder) BuildBaseline(id world.Identity) ([]byte, error) {
	body := b.encodeBaselineBody(id)
	if len(body) > BaselineCompressThreshold {
		compressed, err := CompressDeflateRaw(body)
		if err != nil {
			return nil, err
		}

		if len(compressed)+8 < len(body) {
			var frame []byte

			frame = msgpack.AppendArrayHeader(frame, 2)
			frame = msgpack.AppendUint(frame, uint64(ServerFrameCompressedBaseline))
			frame = msgpack.AppendArrayHeader(frame, 1)
			frame = msgpack.AppendBytes(frame, compressed)

			return frame, nil
		}
	}

	var frame []byte

	frame = msgpack.AppendArrayHeader(frame, 2)
	frame = msgpack.AppendUint(frame, uint64(ServerFrameBaseline))
	frame = append(frame, body...)

	return frame, nil
}

func (b *Builder) encodeBaselineBody(id world.Identity) []byte {
	var body []byte

	body = msgpack.AppendArrayHeader(body, 5)
	body = msgpack.AppendUint(body, uint64(b.w.TickNum()))
	body = msgpack.AppendBool(body, false)

	// Map sections: [[typeId, rowsBytes], ...]
	nonEmptyMaps := 0

	for _, m := range b.syncMaps {
		if m.Len() > 0 {
			nonEmptyMaps++
		}
	}

	body = msgpack.AppendArrayHeader(body, nonEmptyMaps)

	for _, m := range b.syncMaps {
		if m.Len() == 0 {
			continue
		}

		body = msgpack.AppendArrayHeader(body, 2)
		body = msgpack.AppendUint(body, uint64(m.TypeID()))
		body = msgpack.AppendBytes(body, m.AppendBaseline(nil))
	}

	// Var sections: [[typeId, valueBytes], ...]
	body = msgpack.AppendArrayHeader(body, len(b.syncVars))
	for _, v := range b.syncVars {
		body = msgpack.AppendArrayHeader(body, 2)
		body = msgpack.AppendUint(body, uint64(v.TypeID()))
		body = msgpack.AppendBytes(body, v.AppendValue(nil))
	}

	// Per-player sections for id: [[typeId, valueBytes], ...]
	playerSecs := make([]sectionSlice, 0, len(b.syncPlayers))
	for _, p := range b.syncPlayers {
		if raw, ok := p.AppendForIdentity(nil, id); ok {
			playerSecs = append(playerSecs, sectionSlice{typeID: p.TypeID(), bytes: raw})
		}
	}

	body = msgpack.AppendArrayHeader(body, len(playerSecs))
	for _, sec := range playerSecs {
		body = msgpack.AppendArrayHeader(body, 2)
		body = msgpack.AppendUint(body, uint64(sec.typeID))
		body = msgpack.AppendBytes(body, sec.bytes)
	}

	return body
}

// BuildTick encodes one committed tick into a shared frame plus any per-player frames.
// It copies the returned frames into immutable slices safe to hold across subsequent ticks
// (so session send rings can reference SharedFrame without copying per session).
func (b *Builder) BuildTick(res world.TickResult) *TickFrames {
	b.encodeSharedBlock(res)

	// SharedFrame for all quiet sessions: [3, [tick, reset, sharedBlock, ""]]
	b.sharedFrame = b.appendTickEnvelope(b.sharedFrame[:0], res.Tick, res.Reset, b.sharedBuf, nil)
	sharedCopy := slices.Clone(b.sharedFrame)

	perPlayer := b.buildPerPlayerFrames(res)

	return &TickFrames{
		Tick:        res.Tick,
		SharedFrame: sharedCopy,
		PerPlayer:   perPlayer,
	}
}

// BuildTickReuse encodes one tick into Builder's internal scratch buffers (zero allocations once
// buffers warm) for allocation benchmarks and single-threaded callers that consume SharedFrame
// before the next tick.
func (b *Builder) BuildTickReuse(res world.TickResult) []byte {
	b.encodeSharedBlock(res)
	b.sharedFrame = b.appendTickEnvelope(b.sharedFrame[:0], res.Tick, res.Reset, b.sharedBuf, nil)

	return b.sharedFrame
}

func (b *Builder) appendTickEnvelope(
	dst []byte, tick world.TickNum, reset bool, shared, own []byte,
) []byte {
	dst = msgpack.AppendArrayHeader(dst, 2)
	dst = msgpack.AppendUint(dst, uint64(ServerFrameTick))
	dst = msgpack.AppendArrayHeader(dst, 4)
	dst = msgpack.AppendUint(dst, uint64(tick))
	dst = msgpack.AppendBool(dst, reset)
	dst = msgpack.AppendBytes(dst, shared)
	dst = msgpack.AppendBytes(dst, own)

	return dst
}

func (b *Builder) encodeSharedBlock(res world.TickResult) {
	b.sharedBuf = msgpack.AppendArrayHeader(b.sharedBuf[:0], 4)

	// 1. Map upsert sections.
	b.encodeMapSections(true)

	// 2. Map delete sections.
	b.encodeMapSections(false)

	// 3. Var update sections.
	b.encodeVarSections()

	// 4. Broadcast events: [[orderIdx, typeId, payload], ...]
	bcastCount := 0

	for i := range res.Events {
		if res.Events[i].Target == world.HostIdentity {
			bcastCount++
		}
	}

	b.sharedBuf = msgpack.AppendArrayHeader(b.sharedBuf, bcastCount)

	for i := range res.Events {
		ev := &res.Events[i]
		if ev.Target != world.HostIdentity {
			continue
		}

		b.sharedBuf = msgpack.AppendArrayHeader(b.sharedBuf, 3)
		b.sharedBuf = msgpack.AppendUint(b.sharedBuf, uint64(ev.OrderIdx))
		b.sharedBuf = msgpack.AppendUint(b.sharedBuf, uint64(ev.TypeID))
		b.sharedBuf = msgpack.AppendBytes(b.sharedBuf, ev.Payload)
	}
}

func (b *Builder) encodeMapSections(upserts bool) {
	b.sectionIDs = b.sectionIDs[:0]
	b.sectionBytes = b.sectionBytes[:0]
	b.secBuf = b.secBuf[:0]

	for _, m := range b.syncMaps {
		start := len(b.secBuf)

		var ok bool
		if upserts {
			b.secBuf, ok = m.AppendDeltaUpserts(b.secBuf)
		} else {
			b.secBuf, ok = m.AppendDeltaDeletes(b.secBuf)
		}

		if !ok {
			b.secBuf = b.secBuf[:start]
			continue
		}

		b.sectionIDs = append(b.sectionIDs, m.TypeID())
		b.sectionBytes = append(b.sectionBytes, b.secBuf[start:len(b.secBuf)])
	}

	b.sharedBuf = msgpack.AppendArrayHeader(b.sharedBuf, len(b.sectionIDs))
	for i, tid := range b.sectionIDs {
		b.sharedBuf = msgpack.AppendArrayHeader(b.sharedBuf, 2)
		b.sharedBuf = msgpack.AppendUint(b.sharedBuf, uint64(tid))
		b.sharedBuf = msgpack.AppendBytes(b.sharedBuf, b.sectionBytes[i])
	}
}

func (b *Builder) encodeVarSections() {
	b.sectionIDs = b.sectionIDs[:0]
	b.sectionBytes = b.sectionBytes[:0]
	b.secBuf = b.secBuf[:0]

	for _, v := range b.syncVars {
		if !v.Dirty() {
			continue
		}

		start := len(b.secBuf)
		b.secBuf = v.AppendValue(b.secBuf)
		b.sectionIDs = append(b.sectionIDs, v.TypeID())
		b.sectionBytes = append(b.sectionBytes, b.secBuf[start:len(b.secBuf)])
	}

	b.sharedBuf = msgpack.AppendArrayHeader(b.sharedBuf, len(b.sectionIDs))
	for i, tid := range b.sectionIDs {
		b.sharedBuf = msgpack.AppendArrayHeader(b.sharedBuf, 2)
		b.sharedBuf = msgpack.AppendUint(b.sharedBuf, uint64(tid))
		b.sharedBuf = msgpack.AppendBytes(b.sharedBuf, b.sectionBytes[i])
	}
}

func (b *Builder) bucketFor(id world.Identity) *ownBucket {
	bk, ok := b.perIDScratch[id]
	if !ok {
		bk = &ownBucket{}
		b.perIDScratch[id] = bk
	}

	if len(bk.playerUpserts) == 0 && len(bk.playerDeletes) == 0 &&
		len(bk.toEvents) == 0 && len(bk.replies) == 0 {
		b.activeIDs = append(b.activeIDs, id)
	}

	return bk
}

func (b *Builder) buildPerPlayerFrames(res world.TickResult) map[world.Identity][]byte {
	b.activeIDs = b.activeIDs[:0]

	for _, p := range b.syncPlayers {
		tid := p.TypeID()

		for _, id := range p.DirtyUpserts() {
			if raw, ok := p.AppendForIdentity(nil, id); ok {
				bk := b.bucketFor(id)
				bk.playerUpserts = append(bk.playerUpserts, sectionSlice{typeID: tid, bytes: raw})
			}
		}

		for _, id := range p.DirtyDeletes() {
			bk := b.bucketFor(id)
			bk.playerDeletes = append(bk.playerDeletes, tid)
		}
	}

	for i := range res.Events {
		ev := res.Events[i]
		if ev.Target == world.HostIdentity {
			continue
		}

		bk := b.bucketFor(ev.Target)
		bk.toEvents = append(bk.toEvents, ev)
	}

	for i := range res.Replies {
		rep := res.Replies[i]
		if rep.Sender == world.HostIdentity {
			continue
		}

		bk := b.bucketFor(rep.Sender)
		bk.replies = append(bk.replies, rep)
	}

	if len(b.activeIDs) == 0 {
		return nil
	}

	out := make(map[world.Identity][]byte, len(b.activeIDs))
	for _, id := range b.activeIDs {
		bk := b.perIDScratch[id]
		own := b.encodeOwnBlock(bk)
		frame := b.appendTickEnvelope(nil, res.Tick, res.Reset, b.sharedBuf, own)
		out[id] = frame

		bk.playerUpserts = bk.playerUpserts[:0]
		bk.playerDeletes = bk.playerDeletes[:0]
		bk.toEvents = bk.toEvents[:0]
		bk.replies = bk.replies[:0]
	}

	return out
}

func (b *Builder) encodeOwnBlock(bk *ownBucket) []byte {
	b.ownBuf = msgpack.AppendArrayHeader(b.ownBuf[:0], 4)

	b.ownBuf = msgpack.AppendArrayHeader(b.ownBuf, len(bk.playerUpserts))
	for _, sec := range bk.playerUpserts {
		b.ownBuf = msgpack.AppendArrayHeader(b.ownBuf, 2)
		b.ownBuf = msgpack.AppendUint(b.ownBuf, uint64(sec.typeID))
		b.ownBuf = msgpack.AppendBytes(b.ownBuf, sec.bytes)
	}

	b.ownBuf = msgpack.AppendArrayHeader(b.ownBuf, len(bk.playerDeletes))
	for _, tid := range bk.playerDeletes {
		b.ownBuf = msgpack.AppendUint(b.ownBuf, uint64(tid))
	}

	b.ownBuf = msgpack.AppendArrayHeader(b.ownBuf, len(bk.toEvents))
	for _, ev := range bk.toEvents {
		b.ownBuf = msgpack.AppendArrayHeader(b.ownBuf, 3)
		b.ownBuf = msgpack.AppendUint(b.ownBuf, uint64(ev.OrderIdx))
		b.ownBuf = msgpack.AppendUint(b.ownBuf, uint64(ev.TypeID))
		b.ownBuf = msgpack.AppendBytes(b.ownBuf, ev.Payload)
	}

	b.ownBuf = msgpack.AppendArrayHeader(b.ownBuf, len(bk.replies))
	for _, rep := range bk.replies {
		b.ownBuf = msgpack.AppendArrayHeader(b.ownBuf, 3)
		b.ownBuf = msgpack.AppendUint(b.ownBuf, rep.Seq)
		b.ownBuf = msgpack.AppendUint(b.ownBuf, uint64(rep.Code))
		b.ownBuf = msgpack.AppendString(b.ownBuf, rep.Message)
	}

	return b.ownBuf
}
