package wire

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/world"
)

// A snapshot is a worldengine.world.v2.Snapshot message (proto/worldengine/world/v2/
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
func EncodeState(c *Catalog, view world.StateView) ([]byte, error) {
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
func AppendState(dst []byte, c *Catalog, view world.StateView) ([]byte, error) {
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

func appendEntityStore(b []byte, view world.StateView) []byte {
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
func appendLineage(b []byte, view world.StateView, n int) []byte {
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

func slotState(slot world.EntitySlot) byte {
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
func appendOwners(b []byte, view world.StateView, n int) []byte {
	refs := make(map[world.Identity]uint64)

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
	table  world.TableView
	queue  world.QueueView
	outbox world.OutboxView
	ptr    unsafe.Pointer
}

func appendTables(b []byte, c *Catalog, view world.StateView) ([]byte, error) {
	items := make([]stateItem, 0, view.Tables())

	for i := range view.Tables() {
		table := view.Table(i)

		entry, ok := c.byType[table.Entry().Type]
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
func appendKeys(b []byte, entities []world.Entity, indexField, generationField uint32) []byte {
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

func appendSingletons(b []byte, c *Catalog, view world.StateView) ([]byte, error) {
	items := make([]stateItem, 0, view.Singletons())

	for i := range view.Singletons() {
		schemaEntry, ptr := view.Singleton(i)

		entry, ok := c.byType[schemaEntry.Type]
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
func appendQueues(b []byte, c *Catalog, view world.StateView) ([]byte, error) {
	items := make([]stateItem, 0, view.Queues()+view.Outboxes())

	for i := range view.Queues() {
		queue := view.Queue(i)

		entry, ok := c.byType[queue.Entry().Type]
		if !ok || entry.Kind != KindQueue {
			return nil, fmt.Errorf("%w: queue %s", ErrNotBound, queue.Entry().Name)
		}

		if queue.Len() > 0 {
			items = append(items, stateItem{entry: entry, queue: queue})
		}
	}

	for i := range view.Outboxes() {
		outbox := view.Outbox(i)

		entry, ok := c.byType[outbox.Entry().Type]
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
func appendOutbox(b []byte, entry *Entry, outbox world.OutboxView) []byte {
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
