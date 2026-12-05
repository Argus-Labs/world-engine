package wire

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// A snapshot is a worldengine.cardinal.v2.Snapshot message (proto/worldengine/cardinal/v2/
// snapshot.proto), written here straight to wire bytes. The numbers below are that message's
// field numbers.
const (
	snapshotFormat = 1

	snapshotHeaderField     = 1
	snapshotEntitiesField   = 2
	snapshotTablesField     = 3
	snapshotSingletonsField = 4
	snapshotQueuesField     = 5
	snapshotInitField       = 6

	headerFormatField = 1
	headerEpochField  = 2
	headerHashField   = 3
	headerTickField   = 4

	storeGenerationsField = 1
	storeStatesField      = 2
	storeOwnersField      = 3
	storeOwnerRefsField   = 4
	storeFreeField        = 5
	storeParentIndexField = 6
	storeParentGenField   = 7
	storeSpawnSeqsField   = 8
	storeSpawnSeqField    = 9

	tableTypeField        = 1
	tableIndexesField     = 2
	tableGenerationsField = 3
	tableRowsField        = 4

	singletonTypeField  = 1
	singletonValueField = 2

	queueTypeField      = 1
	queueItemsField     = 2
	queuePostTicksField = 3
	queuePostSeqsField  = 4
	queueAddressesField = 5

	slotFree    = 1
	slotAlive   = 2
	slotRetired = 3

	entityIndexShift = 32
)

var (
	// ErrSnapshot reports bytes that are not a snapshot this build can load.
	ErrSnapshot = errors.New("wire: invalid snapshot")
	// ErrSchemaMismatch reports a snapshot that was written under another lock than the one the
	// shard is bound to. An error that wraps it wraps ErrSnapshot too.
	ErrSchemaMismatch = errors.New("wire: the snapshot was written under another schema")
	// ErrNotBound reports state that holds a type the catalog does not know: the catalog was
	// bound to another shard.
	ErrNotBound = errors.New("wire: the catalog was not bound to this shard")
)

// EncodeState returns the encoding of a shard's whole state: the snapshot. See AppendState.
func EncodeState(c *Catalog, view cardinal.StateView) ([]byte, error) {
	return AppendState(nil, c, view)
}

// AppendState appends the encoding of a shard's whole state to dst. The encoding is a function of
// the state alone: two shards with the same digest write the same bytes.
//
// It writes the tick number, every entity slot with its generation, liveness, owner, parent and
// spawn number (dead slots too), the free list in order, the spawn counter, every table's rows in
// dense order, every singleton, every queue's items front first, every outbox's unacknowledged
// messages oldest first with their IDs and destinations, and whether the Init systems are due,
// under a header naming the lock's epoch and schema hash. Call it between ticks. It fails only
// when the catalog was not bound to the view's shard.
func AppendState(dst []byte, c *Catalog, view cardinal.StateView) ([]byte, error) {
	b, start := BeginMessage(dst, snapshotHeaderField)
	b = putVarint(b, headerFormatField, snapshotFormat)
	b = putVarint(b, headerEpochField, uint64(c.epoch))
	b = putRawBytes(b, headerHashField, c.hash[:])
	b = AppendUint(b, headerTickField, uint64(view.Tick()))
	b = EndMessage(b, start)

	b = appendEntityStore(b, view)

	b, err := appendTables(b, c, view)
	if err != nil {
		return dst, err
	}

	b, err = appendSingletons(b, c, view)
	if err != nil {
		return dst, err
	}

	b, err = appendQueues(b, c, view)
	if err != nil {
		return dst, err
	}

	return AppendBool(b, snapshotInitField, view.InitPending()), nil
}

func appendEntityStore(b []byte, view cardinal.StateView) []byte {
	b, start := BeginMessage(b, snapshotEntitiesField)
	n := view.EntitySlots()

	if n > 0 {
		var col int

		b, col = BeginMessage(b, storeGenerationsField)
		for i := range n {
			b = protowire.AppendVarint(b, uint64(view.EntitySlot(i).Generation))
		}

		b = EndMessage(b, col)

		b, col = BeginMessage(b, storeStatesField)
		for i := range n {
			b = append(b, slotState(view.EntitySlot(i)))
		}

		b = EndMessage(b, col)
		b = appendOwners(b, view, n)
	}

	if free := view.FreeList(); len(free) > 0 {
		var col int

		b, col = BeginMessage(b, storeFreeField)
		for _, index := range free {
			b = protowire.AppendVarint(b, uint64(index))
		}

		b = EndMessage(b, col)
	}

	if n > 0 {
		b = appendLineage(b, view, n)
	}

	b = AppendUint(b, storeSpawnSeqField, view.SpawnSeq())

	return EndMessage(b, start)
}

// appendLineage writes each slot's parent, as an index column and a generation column, and each
// slot's spawn number. A column that would hold nothing but zeros is left out.
func appendLineage(b []byte, view cardinal.StateView, n int) []byte {
	var parents, seqs bool

	for i := range n {
		slot := view.EntitySlot(i)
		parents = parents || !slot.Parent.IsZero()
		seqs = seqs || slot.Seq != 0
	}

	var col int

	if parents {
		b, col = BeginMessage(b, storeParentIndexField)
		for i := range n {
			b = protowire.AppendVarint(b, uint64(view.EntitySlot(i).Parent.Index()))
		}

		b = EndMessage(b, col)

		b, col = BeginMessage(b, storeParentGenField)
		for i := range n {
			b = protowire.AppendVarint(b, uint64(view.EntitySlot(i).Parent.Generation()))
		}

		b = EndMessage(b, col)
	}

	if seqs {
		b, col = BeginMessage(b, storeSpawnSeqsField)
		for i := range n {
			b = protowire.AppendVarint(b, view.EntitySlot(i).Seq)
		}

		b = EndMessage(b, col)
	}

	return b
}

func slotState(slot cardinal.EntitySlot) byte {
	switch {
	case slot.Alive:
		return slotAlive
	case slot.Retired:
		return slotRetired
	default:
		return slotFree
	}
}

// appendOwners writes the distinct owners, in the order slots first use them, and each slot's
// reference into that list.
func appendOwners(b []byte, view cardinal.StateView, n int) []byte {
	refs := make(map[cardinal.Identity]uint64)

	for i := range n {
		owner := view.EntitySlot(i).Owner
		if _, seen := refs[owner]; owner == "" || seen {
			continue
		}

		refs[owner] = uint64(len(refs)) + 1
		b = PutString(b, storeOwnersField, owner)
	}

	b, col := BeginMessage(b, storeOwnerRefsField)
	for i := range n {
		// The empty owner is not in the map, so it gets reference 0.
		b = protowire.AppendVarint(b, refs[view.EntitySlot(i).Owner])
	}

	return EndMessage(b, col)
}

// stateItem is one table, singleton, queue or outbox to write, with its place in the catalog.
type stateItem struct {
	entry  *Entry
	table  cardinal.TableView
	queue  cardinal.QueueView
	outbox cardinal.OutboxView
	ptr    unsafe.Pointer
}

func appendTables(b []byte, c *Catalog, view cardinal.StateView) ([]byte, error) {
	items := make([]stateItem, 0, view.Tables())

	for i := range view.Tables() {
		table := view.Table(i)

		entry, ok := c.ByType(table.Entry().Type)
		if !ok || entry.Kind != KindComponent {
			return nil, fmt.Errorf("%w: table %s", ErrNotBound, table.Entry().Name)
		}

		if table.Len() > 0 {
			items = append(items, stateItem{entry: entry, table: table})
		}
	}

	// In type-ID order, so the bytes do not depend on the order modules were registered in.
	slices.SortFunc(items, func(x, y stateItem) int { return cmp.Compare(x.entry.ID, y.entry.ID) })

	for _, item := range items {
		var start int

		b, start = BeginMessage(b, snapshotTablesField)
		b = putVarint(b, tableTypeField, uint64(item.entry.ID))
		b = appendKeys(b, item.table.Entities(), tableIndexesField, tableGenerationsField)

		for i := range item.table.Len() {
			_, ptr := item.table.Row(i)

			var row int

			b, row = BeginMessage(b, tableRowsField)
			b = item.entry.Codec.Append(b, ptr)
			b = EndMessage(b, row)
		}

		b = EndMessage(b, start)
	}

	return b, nil
}

// appendKeys writes entities as two packed columns: their indexes and their generations.
func appendKeys(b []byte, entities []cardinal.Entity, indexField, generationField uint32) []byte {
	b, col := BeginMessage(b, indexField)
	for _, e := range entities {
		b = protowire.AppendVarint(b, uint64(e.Index()))
	}

	b = EndMessage(b, col)

	b, col = BeginMessage(b, generationField)
	for _, e := range entities {
		b = protowire.AppendVarint(b, uint64(e.Generation()))
	}

	return EndMessage(b, col)
}

func appendSingletons(b []byte, c *Catalog, view cardinal.StateView) ([]byte, error) {
	items := make([]stateItem, 0, view.Singletons())

	for i := range view.Singletons() {
		schemaEntry, ptr := view.Singleton(i)

		entry, ok := c.ByType(schemaEntry.Type)
		if !ok || entry.Kind != KindSingleton {
			return nil, fmt.Errorf("%w: singleton %s", ErrNotBound, schemaEntry.Name)
		}

		items = append(items, stateItem{entry: entry, ptr: ptr})
	}

	slices.SortFunc(items, func(x, y stateItem) int { return cmp.Compare(x.entry.ID, y.entry.ID) })

	for _, item := range items {
		var start, value int

		b, start = BeginMessage(b, snapshotSingletonsField)
		b = putVarint(b, singletonTypeField, uint64(item.entry.ID))
		b, value = BeginMessage(b, singletonValueField)
		b = item.entry.Codec.Append(b, item.ptr)
		b = EndField(b, singletonValueField, value)
		b = EndMessage(b, start)
	}

	return b, nil
}

// appendQueues writes the queues and the outboxes, which share a section of the snapshot: an
// outbox is written as a queue of its messages plus a column each for what a queue's item does
// not have, the tick and sequence number of the message's ID and its destination.
func appendQueues(b []byte, c *Catalog, view cardinal.StateView) ([]byte, error) {
	items := make([]stateItem, 0, view.Queues()+view.Outboxes())

	for i := range view.Queues() {
		queue := view.Queue(i)

		entry, ok := c.ByType(queue.Entry().Type)
		if !ok || entry.Kind != KindQueue {
			return nil, fmt.Errorf("%w: queue %s", ErrNotBound, queue.Entry().Name)
		}

		if queue.Len() > 0 {
			items = append(items, stateItem{entry: entry, queue: queue})
		}
	}

	for i := range view.Outboxes() {
		outbox := view.Outbox(i)

		entry, ok := c.ByType(outbox.Entry().Type)
		if !ok || entry.Kind != KindOutbox {
			return nil, fmt.Errorf("%w: outbox %s", ErrNotBound, outbox.Entry().Name)
		}

		if outbox.Len() > 0 {
			items = append(items, stateItem{entry: entry, outbox: outbox})
		}
	}

	slices.SortFunc(items, func(x, y stateItem) int { return cmp.Compare(x.entry.ID, y.entry.ID) })

	for _, item := range items {
		var start int

		b, start = BeginMessage(b, snapshotQueuesField)
		b = putVarint(b, queueTypeField, uint64(item.entry.ID))

		if item.entry.Kind == KindOutbox {
			b = appendOutbox(b, item.entry, item.outbox)
		} else {
			for i := range item.queue.Len() {
				var value int

				b, value = BeginMessage(b, queueItemsField)
				b = item.entry.Codec.Append(b, item.queue.Item(i))
				b = EndMessage(b, value)
			}
		}

		b = EndMessage(b, start)
	}

	return b, nil
}

// appendOutbox writes the messages of an outbox that holds at least one: the bodies as a queue's
// items, then the three columns, each with one entry per message.
func appendOutbox(b []byte, entry *Entry, outbox cardinal.OutboxView) []byte {
	n := outbox.Len()

	for i := range n {
		var value int

		b, value = BeginMessage(b, queueItemsField)
		b = entry.Codec.Append(b, outbox.Message(i).Body)
		b = EndMessage(b, value)
	}

	b, col := BeginMessage(b, queuePostTicksField)
	for i := range n {
		b = protowire.AppendVarint(b, uint64(outbox.Message(i).ID.Tick))
	}

	b = EndMessage(b, col)

	b, col = BeginMessage(b, queuePostSeqsField)
	for i := range n {
		b = protowire.AppendVarint(b, uint64(outbox.Message(i).ID.Seq))
	}

	b = EndMessage(b, col)

	for i := range n {
		b = PutString(b, queueAddressesField, outbox.Message(i).To)
	}

	return b
}

// Snapshot is a decoded snapshot. It implements [cardinal.StateSource] and
// [cardinal.OutboxSource]: pass it to [cardinal.Shard.Load]. Rows, singleton values, queue items
// and outbox messages are decoded as Load asks for them, so an error in their bytes surfaces from
// Load, which then leaves the shard as it was. Such an error wraps [ErrSnapshot] and names the
// table, row and entity, the singleton, the queue and item, or the outbox and message. What Load
// itself finds wrong with a state the bytes do describe (a row for an entity that is not alive, a
// parent spawned after its child, an outbox whose message IDs are out of order) it reports under
// [cardinal.ErrInvalidState].
//
// A Snapshot keeps the bytes it was decoded from: do not change them while it is in use.
type Snapshot struct {
	catalog *Catalog
	epoch   uint32
	hash    []byte
	tick    cardinal.TickNum
	init    bool

	slots    []cardinal.EntitySlot
	free     []uint32
	spawnSeq uint64

	tables     map[uint32]*tableState
	singletons map[uint32][]byte
	// The queues and the outboxes, by type ID: the two share a section of the snapshot.
	queues map[uint32]*queueState
}

var (
	_ cardinal.StateSource  = (*Snapshot)(nil)
	_ cardinal.OutboxSource = (*Snapshot)(nil)
)

type tableState struct {
	indexes     []uint32
	generations []uint32
	rows        [][]byte
}

// queueState is one queue or one outbox as a snapshot holds it. Only an outbox has the three
// columns, with one entry per item: the item is that message's body.
type queueState struct {
	items     [][]byte
	ticks     []cardinal.TickNum
	seqs      []uint32
	addresses []cardinal.Address
}

// DecodeState reads a snapshot written by EncodeState under the lock the catalog is bound to. It
// checks the snapshot's framing and its header; row values are checked when the snapshot is
// loaded.
//
// The schema hash in the snapshot's header must be the catalog's. Any other snapshot is refused
// with an error wrapping [ErrSchemaMismatch], whatever its bytes look like: a table of another
// shard, or of this shard before its types changed, can decode without error into the wrong rows,
// and nothing below this check would notice. To load a snapshot an earlier version of the same
// shard wrote, use [DecodeStateFrom].
func DecodeState(c *Catalog, data []byte) (*Snapshot, error) {
	s, err := decodeSnapshot(c, data)
	if err != nil {
		return nil, err
	}

	if !s.SameSchema() || s.epoch != c.epoch {
		return nil, fmt.Errorf("%w: %w: its schema hash is %s at epoch %d and this shard's is %s at epoch %d",
			ErrSnapshot, ErrSchemaMismatch, shortHash(s.hash), s.epoch, shortHash(c.hash[:]), c.epoch)
	}

	if err := s.knownTo(c.lock); err != nil {
		return nil, err
	}

	return s, nil
}

// knownTo checks that every table, singleton, queue and outbox of the snapshot has the type ID of
// a type of that kind in the lock the snapshot was written under. Anything else is damage: left
// alone, the state it holds would be dropped without a word.
//
// Queues and outboxes share a section, and the lock says which of the two an entry is. An outbox
// must then have an ID and a destination for every message, and a queue must have none.
func (s *Snapshot) knownTo(written *Lock) error {
	kinds := make(map[uint32]Kind, len(written.Types))

	for i := range written.Types {
		if t := &written.Types[i]; t.Kind.Registered() {
			kinds[t.ID] = t.Kind
		}
	}

	check := func(id uint32, want Kind) error {
		switch kind, ok := kinds[id]; {
		case !ok:
			return fmt.Errorf("%w: it holds a %s with type ID %d, which its lock does not have", ErrSnapshot, want, id)
		case kind != want:
			return fmt.Errorf("%w: it holds a %s with type ID %d, which its lock has as a %s",
				ErrSnapshot, want, id, kind)
		}

		return nil
	}

	// In ascending ID order, so that the error for a damaged snapshot is always the same one.
	for _, id := range slices.Sorted(maps.Keys(s.tables)) {
		if err := check(id, KindComponent); err != nil {
			return err
		}
	}

	for _, id := range slices.Sorted(maps.Keys(s.singletons)) {
		if err := check(id, KindSingleton); err != nil {
			return err
		}
	}

	for _, id := range slices.Sorted(maps.Keys(s.queues)) {
		want := KindQueue
		if kinds[id] == KindOutbox {
			want = KindOutbox
		}

		if err := check(id, want); err != nil {
			return err
		}

		switch queue := s.queues[id]; {
		case want == KindQueue && len(queue.ticks) != 0:
			return fmt.Errorf("%w: the queue with type ID %d holds message IDs, which only an outbox has",
				ErrSnapshot, id)
		case want == KindOutbox && len(queue.ticks) != len(queue.items):
			return fmt.Errorf("%w: the outbox with type ID %d holds %d messages and the IDs of %d",
				ErrSnapshot, id, len(queue.items), len(queue.ticks))
		}
	}

	return nil
}

// DecodeStateFrom reads a snapshot that an earlier version of the same shard wrote: written is
// the cardinal.lock that version was built with, which the host keeps with the snapshot or takes
// from version control.
//
// Tables are found by type ID and fields by number, so a field added since then loads as zero, a
// renamed type or field loads under its new name, and a removed type or field is dropped. That is
// all the migration there is: a field whose type changed is a removed field and an added one.
//
// It returns an error wrapping [ErrSchemaMismatch] when written is not the lock the snapshot
// names in its header, or when the catalog's lock does not descend from written: every type ID
// and field number written knows must mean the same thing in the catalog's lock, or be retired
// there.
func DecodeStateFrom(c *Catalog, data []byte, written *Lock) (*Snapshot, error) {
	s, err := decodeSnapshot(c, data)
	if err != nil {
		return nil, err
	}

	if hash := written.Hash(); !bytes.Equal(s.hash, hash[:]) || s.epoch != written.Epoch {
		return nil, fmt.Errorf("%w: %w: its schema hash is %s at epoch %d and the lock given for it has %s at epoch %d",
			ErrSnapshot, ErrSchemaMismatch, shortHash(s.hash), s.epoch, shortHash(hash[:]), written.Epoch)
	}

	if err := c.lock.descendsFrom(written); err != nil {
		return nil, fmt.Errorf("%w: %w: %w", ErrSnapshot, ErrSchemaMismatch, err)
	}

	if err := s.knownTo(written); err != nil {
		return nil, err
	}

	return s, nil
}

// shortHash is the start of a schema hash, for an error message.
func shortHash(hash []byte) string {
	const shown = 6

	if len(hash) > shown {
		hash = hash[:shown]
	}

	return hex.EncodeToString(hash)
}

func decodeSnapshot(c *Catalog, data []byte) (*Snapshot, error) {
	s := &Snapshot{
		catalog:    c,
		tables:     make(map[uint32]*tableState),
		singletons: make(map[uint32][]byte),
		queues:     make(map[uint32]*queueState),
	}
	r := newLaxReader(data)

	var sawHeader bool

	for r.Next() {
		switch r.Num() {
		case snapshotHeaderField:
			sawHeader = true

			s.readHeader(&r)
		case snapshotEntitiesField:
			s.readEntityStore(&r)
		case snapshotTablesField:
			s.readTable(&r)
		case snapshotSingletonsField:
			s.readSingleton(&r)
		case snapshotQueuesField:
			s.readQueue(&r)
		case snapshotInitField:
			s.init = ReadBool[bool](&r)
		default:
			r.Skip()
		}
	}

	switch {
	case r.Err() != nil:
		return nil, fmt.Errorf("%w: %w", ErrSnapshot, r.Err())
	case !sawHeader:
		return nil, fmt.Errorf("%w: it has no header", ErrSnapshot)
	}

	return s, nil
}

// The read functions below each read one field of the snapshot message, which is the current
// field of parent, and leave any error in parent.

func (s *Snapshot) readHeader(parent *Reader) {
	r := parent.Message()

	var format uint32

	for r.Next() {
		switch r.Num() {
		case headerFormatField:
			format = ReadUint[uint32](&r)
		case headerEpochField:
			s.epoch = ReadUint[uint32](&r)
		case headerHashField:
			s.hash = r.Bytes()
		case headerTickField:
			s.tick = ReadUint[cardinal.TickNum](&r)
		default:
			r.Skip()
		}
	}

	if r.Err() == nil && format != snapshotFormat {
		r.fail(fmt.Sprintf("snapshot format %d is not supported", format))
	}

	parent.Fail(r.Err())
}

func (s *Snapshot) readEntityStore(parent *Reader) {
	r := parent.Message()
	parent.Fail(s.entityStore(&r))
}

// storeColumns is the entity store as a snapshot holds it: one entry per slot in each column.
type storeColumns struct {
	generations, refs       []uint32
	parentIndex, parentGens []uint32
	seqs                    []uint64
	states                  []uint8
	owners                  []cardinal.Identity
}

func (s *Snapshot) entityStore(r *Reader) error {
	var cols storeColumns

	for r.Next() {
		switch r.Num() {
		case storeGenerationsField:
			cols.generations = ReadUints(r, cols.generations)
		case storeStatesField:
			cols.states = ReadUints(r, cols.states)
		case storeOwnersField:
			cols.owners = append(cols.owners, ReadString[cardinal.Identity](r))
		case storeOwnerRefsField:
			cols.refs = ReadUints(r, cols.refs)
		case storeFreeField:
			s.free = ReadUints(r, s.free)
		case storeParentIndexField:
			cols.parentIndex = ReadUints(r, cols.parentIndex)
		case storeParentGenField:
			cols.parentGens = ReadUints(r, cols.parentGens)
		case storeSpawnSeqsField:
			cols.seqs = ReadUints(r, cols.seqs)
		case storeSpawnSeqField:
			s.spawnSeq = ReadUint[uint64](r)
		default:
			r.Skip()
		}
	}

	if r.Err() != nil {
		return r.Err()
	}

	if err := cols.check(); err != nil {
		return err
	}

	s.slots = make([]cardinal.EntitySlot, len(cols.generations))

	for i := range s.slots {
		s.slots[i] = cols.slot(i)
	}

	return nil
}

// check reports columns that do not describe the same slots.
func (c *storeColumns) check() error {
	n := len(c.generations)

	if len(c.states) != n || len(c.refs) != n {
		return fmt.Errorf("%w: the entity store's columns have %d, %d and %d entries",
			ErrMalformed, n, len(c.states), len(c.refs))
	}

	// A column of zeros is left out, so each of these is either absent or as long as the others.
	for _, col := range [...]struct {
		name string
		n    int
	}{{"parent index", len(c.parentIndex)}, {"parent generation", len(c.parentGens)}, {"spawn number", len(c.seqs)}} {
		if col.n != 0 && col.n != n {
			return fmt.Errorf("%w: the entity store has %d slots and %d entries in its %s column",
				ErrMalformed, n, col.n, col.name)
		}
	}

	if len(c.parentIndex) != len(c.parentGens) {
		return fmt.Errorf("%w: the entity store has one parent column without the other", ErrMalformed)
	}

	for i := range n {
		if int(c.refs[i]) > len(c.owners) || c.states[i] < slotFree || c.states[i] > slotRetired {
			return fmt.Errorf("%w: entity slot %d is invalid", ErrMalformed, i)
		}
	}

	return nil
}

// slot returns slot i of columns that passed check.
func (c *storeColumns) slot(i int) cardinal.EntitySlot {
	slot := cardinal.EntitySlot{
		Generation: c.generations[i],
		Alive:      c.states[i] == slotAlive,
		Retired:    c.states[i] == slotRetired,
	}

	if c.refs[i] > 0 {
		slot.Owner = c.owners[c.refs[i]-1]
	}

	if len(c.parentIndex) > 0 {
		slot.Parent = entityOf(c.parentIndex[i], c.parentGens[i])
	}

	if len(c.seqs) > 0 {
		slot.Seq = c.seqs[i]
	}

	return slot
}

func (s *Snapshot) readTable(parent *Reader) {
	r := parent.Message()

	var (
		id    uint32
		table tableState
	)

	for r.Next() {
		switch r.Num() {
		case tableTypeField:
			id = ReadUint[uint32](&r)
		case tableIndexesField:
			table.indexes = ReadUints(&r, table.indexes)
		case tableGenerationsField:
			table.generations = ReadUints(&r, table.generations)
		case tableRowsField:
			table.rows = append(table.rows, r.Bytes())
		default:
			r.Skip()
		}
	}

	if r.Err() == nil && (len(table.indexes) != len(table.rows) || len(table.generations) != len(table.rows)) {
		r.fail(fmt.Sprintf("table %d has %d rows for %d indexes and %d generations",
			id, len(table.rows), len(table.indexes), len(table.generations)))
	}

	parent.Fail(r.Err())

	// A table may be written in several pieces: they are one table, in order.
	if prev, ok := s.tables[id]; ok {
		prev.indexes = append(prev.indexes, table.indexes...)
		prev.generations = append(prev.generations, table.generations...)
		prev.rows = append(prev.rows, table.rows...)

		return
	}

	s.tables[id] = &table
}

func (s *Snapshot) readSingleton(parent *Reader) {
	r := parent.Message()

	var (
		id    uint32
		value []byte
	)

	for r.Next() {
		switch r.Num() {
		case singletonTypeField:
			id = ReadUint[uint32](&r)
		case singletonValueField:
			value = r.Bytes()
		default:
			r.Skip()
		}
	}

	s.singletons[id] = value

	parent.Fail(r.Err())
}

// readQueue reads one queue or one outbox. Whether the columns only an outbox has are there when
// they should be is for knownTo, which has the lock; here they must only agree with each other.
func (s *Snapshot) readQueue(parent *Reader) {
	r := parent.Message()

	var (
		id    uint32
		queue queueState
	)

	for r.Next() {
		switch r.Num() {
		case queueTypeField:
			id = ReadUint[uint32](&r)
		case queueItemsField:
			queue.items = append(queue.items, r.Bytes())
		case queuePostTicksField:
			queue.ticks = ReadUints(&r, queue.ticks)
		case queuePostSeqsField:
			queue.seqs = ReadUints(&r, queue.seqs)
		case queueAddressesField:
			queue.addresses = append(queue.addresses, ReadString[cardinal.Address](&r))
		default:
			r.Skip()
		}
	}

	if n := len(queue.ticks); r.Err() == nil &&
		(len(queue.seqs) != n || len(queue.addresses) != n || (n != 0 && n != len(queue.items))) {
		r.fail(fmt.Sprintf("outbox %d has %d messages for %d ticks, %d sequence numbers and %d addresses",
			id, len(queue.items), n, len(queue.seqs), len(queue.addresses)))
	}

	parent.Fail(r.Err())

	// A queue may be written in several pieces: they are one queue, in order.
	if prev, ok := s.queues[id]; ok {
		prev.items = append(prev.items, queue.items...)
		prev.ticks = append(prev.ticks, queue.ticks...)
		prev.seqs = append(prev.seqs, queue.seqs...)
		prev.addresses = append(prev.addresses, queue.addresses...)

		return
	}

	s.queues[id] = &queue
}

// entityOf returns the entity with the given slot index and generation.
func entityOf(index, generation uint32) cardinal.Entity {
	return cardinal.Entity(uint64(index)<<entityIndexShift | uint64(generation))
}

// Tick returns the number of the last tick the state includes.
func (s *Snapshot) Tick() cardinal.TickNum {
	return s.tick
}

// Epoch returns the protocol epoch of the lock the snapshot was written under.
func (s *Snapshot) Epoch() uint32 {
	return s.epoch
}

// SchemaHash returns the schema hash of the lock the snapshot was written under.
func (s *Snapshot) SchemaHash() []byte {
	return s.hash
}

// SameSchema reports whether the snapshot was written under exactly the lock the catalog is
// bound to. It is false only for a snapshot from [DecodeStateFrom].
func (s *Snapshot) SameSchema() bool {
	return len(s.hash) == sha256.Size && [sha256.Size]byte(s.hash) == s.catalog.hash
}

// InitPending implements [cardinal.StateSource].
func (s *Snapshot) InitPending() bool {
	return s.init
}

// SpawnSeq implements [cardinal.StateSource].
func (s *Snapshot) SpawnSeq() uint64 {
	return s.spawnSeq
}

// EntitySlots implements [cardinal.StateSource].
func (s *Snapshot) EntitySlots() int {
	return len(s.slots)
}

// EntitySlot implements [cardinal.StateSource].
func (s *Snapshot) EntitySlot(i int) cardinal.EntitySlot {
	return s.slots[i]
}

// FreeList implements [cardinal.StateSource].
func (s *Snapshot) FreeList() []uint32 {
	return s.free
}

// LoadTable implements [cardinal.StateSource]: it decodes the table's rows into the loader, in
// dense order.
func (s *Snapshot) LoadTable(entry *cardinal.SchemaEntry, into *cardinal.TableLoader) error {
	bound, ok := s.catalog.ByType(entry.Type)
	if !ok {
		return fmt.Errorf("%w: table %s", ErrNotBound, entry.Name)
	}

	table, ok := s.tables[bound.ID]
	if !ok {
		return nil
	}

	for i, row := range table.rows {
		e := entityOf(table.indexes[i], table.generations[i])

		if err := bound.Codec.decodeStored(row, into.Append(e)); err != nil {
			return fmt.Errorf("%w: table %s, row %d (%s): %w", ErrSnapshot, entry.Name, i, e, err)
		}
	}

	return nil
}

// LoadSingleton implements [cardinal.StateSource].
func (s *Snapshot) LoadSingleton(entry *cardinal.SchemaEntry, into *cardinal.SingletonLoader) error {
	bound, ok := s.catalog.ByType(entry.Type)
	if !ok {
		return fmt.Errorf("%w: singleton %s", ErrNotBound, entry.Name)
	}

	value, ok := s.singletons[bound.ID]
	if !ok {
		return nil
	}

	if err := bound.Codec.decodeStored(value, into.Ptr()); err != nil {
		return fmt.Errorf("%w: singleton %s: %w", ErrSnapshot, entry.Name, err)
	}

	return nil
}

// LoadQueue implements [cardinal.StateSource]: it decodes the queue's items into the loader, front
// first.
func (s *Snapshot) LoadQueue(entry *cardinal.SchemaEntry, into *cardinal.QueueLoader) error {
	bound, ok := s.catalog.ByType(entry.Type)
	if !ok {
		return fmt.Errorf("%w: queue %s", ErrNotBound, entry.Name)
	}

	queue, ok := s.queues[bound.ID]
	if !ok {
		return nil
	}

	for i, item := range queue.items {
		if err := bound.Codec.decodeStored(item, into.Append()); err != nil {
			return fmt.Errorf("%w: queue %s, item %d: %w", ErrSnapshot, entry.Name, i, err)
		}
	}

	return nil
}

// LoadOutbox implements [cardinal.OutboxSource]: it decodes the outbox's messages into the loader,
// oldest first, each under the ID and with the destination the snapshot holds for it.
func (s *Snapshot) LoadOutbox(entry *cardinal.SchemaEntry, into *cardinal.OutboxLoader) error {
	bound, ok := s.catalog.ByType(entry.Type)
	if !ok || bound.Kind != KindOutbox {
		return fmt.Errorf("%w: outbox %s", ErrNotBound, entry.Name)
	}

	queue, ok := s.queues[bound.ID]
	if !ok {
		return nil
	}

	for i, item := range queue.items {
		id := cardinal.OutboxID{Tick: queue.ticks[i], Seq: queue.seqs[i]}

		if err := bound.Codec.decodeStored(item, into.Append(id, queue.addresses[i])); err != nil {
			return fmt.Errorf("%w: outbox %s, message %d (%s): %w", ErrSnapshot, entry.Name, i, id, err)
		}
	}

	return nil
}
