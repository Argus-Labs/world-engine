package snapshot

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"slices"
	"sync"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// Format is the version of the snapshot layout this package writes: SnapshotHeader.format.
const Format = 1

// Field numbers of proto/worldengine/world/v3/snapshot.proto.
const (
	snapHeader        = 1
	snapEntities      = 2
	snapTables        = 3
	snapSingletons    = 4
	snapTimers        = 5
	snapOutboxes      = 6
	snapCustom        = 7
	snapInitPending   = 8
	snapSessionMemory = 9

	headerFormat       = 1
	headerEpoch        = 2
	headerSchemaHash   = 3
	headerTick         = 4
	headerLockText     = 5
	headerLockRevision = 6
	headerStreamEpoch  = 7

	storeGenerations = 1
	storeStates      = 2
	storeOwners      = 3
	storeOwnerRefs   = 4
	storeFree        = 5
	storeParentIndex = 6
	storeParentGen   = 7
	storeSpawnSeqs   = 8
	storeSpawnSeq    = 9

	tableType        = 1
	tableIndexes     = 2
	tableGenerations = 3
	tableRows        = 4

	singletonType  = 1
	singletonValue = 2

	timerType      = 1
	timerFireTicks = 2
	timerSeqs      = 3
	timerPayloads  = 4

	outboxType      = 1
	outboxEpochs    = 2
	outboxTicks     = 3
	outboxSeqs      = 4
	outboxAddresses = 5
	outboxPayloads  = 6

	customName    = 1
	customVersion = 2
	customPayload = 3

	slotFree    = 1
	slotAlive   = 2
	slotRetired = 3
)

// The trailer follows the Snapshot message: a magic number, then the CRC-32C (Castagnoli) of the
// message, both little-endian.
const (
	trailerMagic = 0x33_76_53_57 // "WSv3"
	trailerSize  = 8
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli) //nolint:gochecknoglobals // immutable lookup table

// Extra is what a snapshot holds beyond the world's state.
type Extra struct {
	// SessionMemory is the session layer's memory of each sender's command numbers and replies, in
	// its own encoding. It is restored as is.
	SessionMemory []byte
}

// Encode returns the snapshot of the world state view shows, under the catalog's lock. See
// AppendEncode.
func Encode(view world.StateView, cat *wire.Catalog, extra Extra) ([]byte, error) {
	return AppendEncode(nil, view, cat, extra)
}

// AppendEncode appends the snapshot of the world state view shows to dst and returns the extended
// slice: a worldengine.world.v3.Snapshot message followed by a checksum trailer. Call it between
// ticks, on the goroutine that drives the world.
//
// The bytes are a function of the state, the catalog and extra alone: the same state encodes to
// the same bytes, which is what tests hash. Rows, var values and timer and outbox payloads are
// encoded with the codecs bound in the world, which must be the catalog's ([wire.Catalog.Codecs]):
// a store of a type with no codec bound fails with ErrNoCodec, and one the catalog does not have
// with ErrNotBound. On error dst is returned unchanged in length.
func AppendEncode(dst []byte, view world.StateView, cat *wire.Catalog, extra Extra) ([]byte, error) {
	if cat == nil {
		return dst, fmt.Errorf("%w: there is no catalog", ErrNotBound)
	}

	enc, _ := encoders.Get().(*encoder)
	if enc == nil {
		enc = &encoder{owners: make(map[world.Identity]uint32)}
	}

	defer enc.release()

	start := len(dst)

	b, err := enc.encode(dst, view, cat, extra)
	if err != nil {
		return dst[:start], err
	}

	return seal(b, start), nil
}

// seal appends the trailer of the message that starts at b[start].
func seal(b []byte, start int) []byte {
	sum := crc32.Checksum(b[start:], castagnoli)
	b = binary.LittleEndian.AppendUint32(b, trailerMagic)

	return binary.LittleEndian.AppendUint32(b, sum)
}

// Verify checks the trailer of snapshot bytes: it returns an error wrapping ErrCorrupt when they
// are truncated or their checksum does not match.
func Verify(data []byte) error {
	_, err := body(data)
	return err
}

// body returns the Snapshot message of snapshot bytes, checksum verified.
func body(data []byte) ([]byte, error) {
	if len(data) < trailerSize {
		return nil, fmt.Errorf("%w: %d bytes is too short", ErrCorrupt, len(data))
	}

	n := len(data) - trailerSize

	if magic := binary.LittleEndian.Uint32(data[n:]); magic != trailerMagic {
		return nil, fmt.Errorf("%w: no snapshot trailer", ErrCorrupt)
	}

	want := binary.LittleEndian.Uint32(data[n+4:])
	if got := crc32.Checksum(data[:n], castagnoli); got != want {
		return nil, fmt.Errorf("%w: checksum %08x, want %08x", ErrCorrupt, got, want)
	}

	return data[:n], nil
}

var encoders sync.Pool //nolint:gochecknoglobals // scratch shared by every encode

// encoder is the scratch state of one encode, pooled.
type encoder struct {
	slots  []world.EntitySlot
	owners map[world.Identity]uint32
	order  []world.Identity
	refs   []uint32
	plan   []section
	custom []world.CustomSection
	ents   []world.Entity
	rows   []byte
}

// section is one store of the view, with its catalog type ID.
type section struct {
	id    uint32
	index int
}

func (e *encoder) release() {
	clear(e.slots)
	e.slots = e.slots[:0]
	clear(e.owners)
	clear(e.order)
	e.order = e.order[:0]
	e.refs = e.refs[:0]
	e.plan = e.plan[:0]
	e.ents = e.ents[:0]
	e.rows = e.rows[:0]
	clear(e.custom)
	e.custom = e.custom[:0]
	encoders.Put(e)
}

func (e *encoder) encode(b []byte, view world.StateView, cat *wire.Catalog, extra Extra) ([]byte, error) {
	b = appendHeader(b, view, cat)
	b = e.appendEntities(b, view)

	b, err := e.appendTables(b, view, cat)
	if err != nil {
		return b, err
	}

	b, err = e.appendVars(b, view, cat)
	if err != nil {
		return b, err
	}

	b, err = e.appendTimers(b, view, cat)
	if err != nil {
		return b, err
	}

	b, err = e.appendOutboxes(b, view, cat)
	if err != nil {
		return b, err
	}

	b, err = e.appendCustom(b, view)
	if err != nil {
		return b, err
	}

	if view.InitPending() {
		b = appendVarintField(b, snapInitPending, 1)
	}

	return appendBytesField(b, snapSessionMemory, extra.SessionMemory), nil
}

func appendHeader(b []byte, view world.StateView, cat *wire.Catalog) []byte {
	hash := cat.SchemaHash()

	b, start := beginLen(b, snapHeader)
	b = appendVarintField(b, headerFormat, Format)
	b = appendVarintField(b, headerEpoch, uint64(cat.Epoch()))
	b = appendBytesField(b, headerSchemaHash, hash[:])
	b = appendVarintField(b, headerTick, uint64(view.Tick()))
	b = appendStringField(b, headerLockText, cat.LockText())
	b = appendVarintField(b, headerLockRevision, cat.RevisionNumber())
	b = appendVarintField(b, headerStreamEpoch, view.StreamEpoch())

	return endLen(b, start)
}

func (e *encoder) appendEntities(b []byte, view world.StateView) []byte {
	n := view.EntitySlots()
	e.slots = slices.Grow(e.slots, n)

	var parents, seqs bool

	for i := range n {
		slot := view.EntitySlot(i)
		e.slots = append(e.slots, slot)
		parents = parents || !slot.Parent.IsZero()
		seqs = seqs || slot.Seq != 0
		e.refs = append(e.refs, e.ownerRef(slot))
	}

	b, start := beginLen(b, snapEntities)

	if n > 0 {
		b = e.packedSlots(b, storeGenerations, func(s *world.EntitySlot) uint64 { return uint64(s.Generation) })
		b = e.packedSlots(b, storeStates, slotState)

		for _, owner := range e.order {
			b = appendRepeatedString(b, storeOwners, string(owner))
		}

		b = appendPacked32(b, storeOwnerRefs, e.refs)
	}

	b = appendPacked32(b, storeFree, view.FreeList())

	if parents {
		b = e.packedSlots(b, storeParentIndex, func(s *world.EntitySlot) uint64 { return uint64(s.Parent.Index()) })
		b = e.packedSlots(b, storeParentGen, func(s *world.EntitySlot) uint64 { return uint64(s.Parent.Generation()) })
	}

	if seqs {
		b = e.packedSlots(b, storeSpawnSeqs, func(s *world.EntitySlot) uint64 { return s.Seq })
	}

	b = appendVarintField(b, storeSpawnSeq, view.SpawnSeq())

	return endLen(b, start)
}

// ownerRef returns the owner_refs entry of slot, numbering owners in the order slots first use
// them.
func (e *encoder) ownerRef(slot world.EntitySlot) uint32 {
	if !slot.Alive || slot.Owner == "" {
		return 0
	}

	ref, ok := e.owners[slot.Owner]
	if !ok {
		e.order = append(e.order, slot.Owner)
		ref = uint32(len(e.order)) //nolint:gosec // fewer owners than slots, which fit in uint32
		e.owners[slot.Owner] = ref
	}

	return ref
}

func slotState(s *world.EntitySlot) uint64 {
	switch {
	case s.Alive:
		return slotAlive
	case s.Retired:
		return slotRetired
	default:
		return slotFree
	}
}

// packedSlots appends a packed column with one varint per slot.
func (e *encoder) packedSlots(b []byte, num protowire.Number, value func(*world.EntitySlot) uint64) []byte {
	b, start := beginLen(b, num)
	for i := range e.slots {
		b = protowire.AppendVarint(b, value(&e.slots[i]))
	}

	return endLen(b, start)
}

// appendPacked32 appends a packed column of uint32, leaving it out when empty.
func appendPacked32(b []byte, num protowire.Number, values []uint32) []byte {
	if len(values) == 0 {
		return b
	}

	b, start := beginLen(b, num)
	for _, v := range values {
		b = protowire.AppendVarint(b, uint64(v))
	}

	return endLen(b, start)
}

// sortPlan fills e.plan with the type ID of each of n stores and sorts it by ID.
func (e *encoder) sortPlan(n int, cat *wire.Catalog, entry func(i int) *world.SchemaEntry) error {
	e.plan = e.plan[:0]

	for i := range n {
		se := entry(i)

		ce, ok := cat.ByName(se.Name)
		if !ok || world.Kind(ce.Kind) != se.Kind {
			return fmt.Errorf("%w: the %s %s", ErrNotBound, se.Kind, se.Name)
		}

		e.plan = append(e.plan, section{id: ce.ID, index: i})
	}

	slices.SortFunc(e.plan, func(x, y section) int { return cmp.Compare(x.id, y.id) })

	return nil
}

func codecOf(se *world.SchemaEntry) (world.Codec, error) {
	codec := se.Codec()
	if codec == nil {
		return nil, fmt.Errorf("%w: the %s %s", ErrNoCodec, se.Kind, se.Name)
	}

	return codec, nil
}

func (e *encoder) appendTables(b []byte, view world.StateView, cat *wire.Catalog) ([]byte, error) {
	err := e.sortPlan(view.Tables(), cat, func(i int) *world.SchemaEntry { return view.Table(i).Entry() })
	if err != nil {
		return b, err
	}

	for _, s := range e.plan {
		table := view.Table(s.index)

		n := table.Len()
		if n == 0 {
			continue
		}

		codec, err := codecOf(table.Entry())
		if err != nil {
			return b, err
		}

		var col, start int

		b, start = beginLen(b, snapTables)
		b = appendVarintField(b, tableType, uint64(s.id))

		// One pass over the rows: entities aside for the columns, values straight into a
		// scratch buffer, so that the table's storage is walked once.
		e.ents = e.ents[:0]
		e.rows = e.rows[:0]

		for i := range n {
			ent, ptr := table.Row(i)
			e.ents = append(e.ents, ent)
			e.rows, col = beginLen(e.rows, tableRows)
			e.rows = codec.Append(e.rows, ptr)
			e.rows = endLen(e.rows, col)
		}

		b, col = beginLen(b, tableIndexes)
		for _, ent := range e.ents {
			b = protowire.AppendVarint(b, uint64(ent.Index()))
		}

		b = endLen(b, col)

		b, col = beginLen(b, tableGenerations)
		for _, ent := range e.ents {
			b = protowire.AppendVarint(b, uint64(ent.Generation()))
		}

		b = endLen(b, col)
		b = append(b, e.rows...)

		b = endLen(b, start)
	}

	return b, nil
}

func (e *encoder) appendVars(b []byte, view world.StateView, cat *wire.Catalog) ([]byte, error) {
	err := e.sortPlan(view.Vars(), cat, func(i int) *world.SchemaEntry { return view.Var(i).Entry() })
	if err != nil {
		return b, err
	}

	for _, s := range e.plan {
		v := view.Var(s.index)

		codec, err := codecOf(v.Entry())
		if err != nil {
			return b, err
		}

		var col, start int

		b, start = beginLen(b, snapSingletons)
		b = appendVarintField(b, singletonType, uint64(s.id))
		b, col = beginLen(b, singletonValue)
		b = codec.Append(b, v.Ptr())

		if len(b) == col {
			// Leave the empty value out, as proto3 does.
			b = b[:col-2]
		} else {
			b = endLen(b, col)
		}

		b = endLen(b, start)
	}

	return b, nil
}

func (e *encoder) appendTimers(b []byte, view world.StateView, cat *wire.Catalog) ([]byte, error) {
	err := e.sortPlan(view.TimerStores(), cat, func(i int) *world.SchemaEntry { return view.TimerStore(i).Entry() })
	if err != nil {
		return b, err
	}

	for _, s := range e.plan {
		timers := view.TimerStore(s.index)

		n := timers.Len()
		if n == 0 {
			continue
		}

		if _, err := codecOf(timers.Entry()); err != nil {
			return b, err
		}

		var col, start int

		b, start = beginLen(b, snapTimers)
		b = appendVarintField(b, timerType, uint64(s.id))

		b, col = beginLen(b, timerFireTicks)
		for i := range n {
			b = protowire.AppendVarint(b, uint64(timers.Item(i).FireTick))
		}

		b = endLen(b, col)

		b, col = beginLen(b, timerSeqs)
		for i := range n {
			b = protowire.AppendVarint(b, timers.Item(i).Seq)
		}

		b = endLen(b, col)

		for i := range n {
			b = protowire.AppendTag(b, timerPayloads, protowire.BytesType)
			b = protowire.AppendBytes(b, timers.Item(i).Payload)
		}

		b = endLen(b, start)
	}

	return b, nil
}

func (e *encoder) appendOutboxes(b []byte, view world.StateView, cat *wire.Catalog) ([]byte, error) {
	err := e.sortPlan(view.Outboxes(), cat, func(i int) *world.SchemaEntry { return view.Outbox(i).Entry() })
	if err != nil {
		return b, err
	}

	for _, s := range e.plan {
		outbox := view.Outbox(s.index)

		n := outbox.Len()
		if n == 0 {
			continue
		}

		if _, err := codecOf(outbox.Entry()); err != nil {
			return b, err
		}

		b = appendOutbox(b, s.id, outbox)
	}

	return b, nil
}

func appendOutbox(b []byte, id uint32, outbox world.OutboxView) []byte {
	n := outbox.Len()

	var col int

	b, start := beginLen(b, snapOutboxes)
	b = appendVarintField(b, outboxType, uint64(id))

	b, col = beginLen(b, outboxEpochs)
	for i := range n {
		b = protowire.AppendVarint(b, outbox.Message(i).ID.Epoch)
	}

	b = endLen(b, col)

	b, col = beginLen(b, outboxTicks)
	for i := range n {
		b = protowire.AppendVarint(b, uint64(outbox.Message(i).ID.Tick))
	}

	b = endLen(b, col)

	b, col = beginLen(b, outboxSeqs)
	for i := range n {
		b = protowire.AppendVarint(b, uint64(outbox.Message(i).ID.Seq))
	}

	b = endLen(b, col)

	for i := range n {
		b = appendRepeatedString(b, outboxAddresses, string(outbox.Message(i).To))
	}

	for i := range n {
		b = protowire.AppendTag(b, outboxPayloads, protowire.BytesType)
		b = protowire.AppendBytes(b, outbox.Message(i).Payload)
	}

	return endLen(b, start)
}

func (e *encoder) appendCustom(b []byte, view world.StateView) ([]byte, error) {
	for i := range view.Customs() {
		custom := view.Custom(i)

		section, err := custom.Save()
		if err != nil {
			return b, fmt.Errorf("snapshot: save snapshotter %s: %w", custom.Name(), err)
		}

		section.Name = custom.Name()
		e.custom = append(e.custom, section)
	}

	slices.SortFunc(e.custom, func(x, y world.CustomSection) int { return cmp.Compare(x.Name, y.Name) })

	var start int

	for _, section := range e.custom {
		b, start = beginLen(b, snapCustom)
		b = appendStringField(b, customName, section.Name)
		b = appendVarintField(b, customVersion, uint64(section.Version))
		b = appendBytesField(b, customPayload, section.Data)
		b = endLen(b, start)
	}

	return b, nil
}
