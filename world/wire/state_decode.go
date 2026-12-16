package wire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"

	"github.com/argus-labs/world-engine/world"
)

// Snapshot is a decoded snapshot. It implements [world.StateSource] and
// [world.OutboxSource]: pass it to [world.World.Load]. Rows, singleton values, queue items
// and outbox messages are decoded as Load asks for them, so an error in their bytes surfaces from
// Load, which then leaves the shard as it was. Such an error wraps [ErrSnapshot] and names the
// table, row and entity, the singleton, the queue and item, or the outbox and message. What Load
// itself finds wrong with a state the bytes do describe (a row for an entity that is not alive, a
// parent spawned after its child, an outbox whose message IDs are out of order) it reports under
// [world.ErrInvalidState].
//
// A Snapshot keeps the bytes it was decoded from: do not change them while it is in use.
type Snapshot struct {
	catalog *Catalog
	epoch   uint32
	hash    []byte
	tick    world.TickNum
	init    bool

	slots    []world.EntitySlot
	free     []uint32
	spawnSeq uint64

	tables     map[uint32]*tableState
	singletons map[uint32][]byte
	// The queues and the outboxes, by type ID: the two share a section of the snapshot.
	queues map[uint32]*queueState
}

var (
	_ world.StateSource  = (*Snapshot)(nil)
	_ world.OutboxSource = (*Snapshot)(nil)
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
	ticks     []world.TickNum
	seqs      []uint32
	addresses []world.Address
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
// the world.lock that version was built with, which the host keeps with the snapshot or takes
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
	if written == nil {
		return nil, fmt.Errorf("%w: %w: there is no lock", ErrSnapshot, ErrSchemaMismatch)
	}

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

	var sawHeader, sawEntities bool

	for r.Next() {
		switch r.Num() {
		case snapshotHeaderField:
			if sawHeader {
				r.fail("snapshot has more than one header")
				continue
			}

			sawHeader = true

			s.readHeader(&r)
		case snapshotEntitiesField:
			if sawEntities {
				r.fail("snapshot has more than one entity store")
				continue
			}

			sawEntities = true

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
			s.tick = ReadUint[world.TickNum](&r)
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
	owners                  []world.Identity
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
			cols.owners = append(cols.owners, ReadString[world.Identity](r))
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

	s.slots = make([]world.EntitySlot, len(cols.generations))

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
func (c *storeColumns) slot(i int) world.EntitySlot {
	slot := world.EntitySlot{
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
			queue.addresses = append(queue.addresses, ReadString[world.Address](&r))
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
func entityOf(index, generation uint32) world.Entity {
	return world.Entity(uint64(index)<<entityIndexShift | uint64(generation))
}

// Tick returns the number of the last tick the state includes.
func (s *Snapshot) Tick() world.TickNum {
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

// InitPending implements [world.StateSource].
func (s *Snapshot) InitPending() bool {
	return s.init
}

// SpawnSeq implements [world.StateSource].
func (s *Snapshot) SpawnSeq() uint64 {
	return s.spawnSeq
}

// EntitySlots implements [world.StateSource].
func (s *Snapshot) EntitySlots() int {
	return len(s.slots)
}

// EntitySlot implements [world.StateSource].
func (s *Snapshot) EntitySlot(i int) world.EntitySlot {
	return s.slots[i]
}

// FreeList implements [world.StateSource].
func (s *Snapshot) FreeList() []uint32 {
	return s.free
}

// LoadTable implements [world.StateSource]: it decodes the table's rows into the loader, in
// dense order.
func (s *Snapshot) LoadTable(entry *world.SchemaEntry, into *world.TableLoader) error {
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

		if err := bound.Codec.DecodeStored(row, into.Append(e)); err != nil {
			return fmt.Errorf("%w: table %s, row %d (%s): %w", ErrSnapshot, entry.Name, i, e, err)
		}
	}

	return nil
}

// LoadSingleton implements [world.StateSource].
func (s *Snapshot) LoadSingleton(entry *world.SchemaEntry, into *world.SingletonLoader) error {
	bound, ok := s.catalog.ByType(entry.Type)
	if !ok {
		return fmt.Errorf("%w: singleton %s", ErrNotBound, entry.Name)
	}

	value, ok := s.singletons[bound.ID]
	if !ok {
		return nil
	}

	if err := bound.Codec.DecodeStored(value, into.Ptr()); err != nil {
		return fmt.Errorf("%w: singleton %s: %w", ErrSnapshot, entry.Name, err)
	}

	return nil
}

// LoadQueue implements [world.StateSource]: it decodes the queue's items into the loader, front
// first.
func (s *Snapshot) LoadQueue(entry *world.SchemaEntry, into *world.QueueLoader) error {
	bound, ok := s.catalog.ByType(entry.Type)
	if !ok {
		return fmt.Errorf("%w: queue %s", ErrNotBound, entry.Name)
	}

	queue, ok := s.queues[bound.ID]
	if !ok {
		return nil
	}

	for i, item := range queue.items {
		if err := bound.Codec.DecodeStored(item, into.Append()); err != nil {
			return fmt.Errorf("%w: queue %s, item %d: %w", ErrSnapshot, entry.Name, i, err)
		}
	}

	return nil
}

// LoadOutbox implements [world.OutboxSource]: it decodes the outbox's messages into the loader,
// oldest first, each under the ID and with the destination the snapshot holds for it.
func (s *Snapshot) LoadOutbox(entry *world.SchemaEntry, into *world.OutboxLoader) error {
	bound, ok := s.catalog.ByType(entry.Type)
	if !ok || bound.Kind != KindOutbox {
		return fmt.Errorf("%w: outbox %s", ErrNotBound, entry.Name)
	}

	queue, ok := s.queues[bound.ID]
	if !ok {
		return nil
	}

	for i, item := range queue.items {
		id := world.OutboxID{Tick: queue.ticks[i], Seq: queue.seqs[i]}

		if err := bound.Codec.DecodeStored(item, into.Append(id, queue.addresses[i])); err != nil {
			return fmt.Errorf("%w: outbox %s, message %d (%s): %w", ErrSnapshot, entry.Name, i, id, err)
		}
	}

	return nil
}
