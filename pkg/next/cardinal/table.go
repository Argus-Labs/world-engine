package cardinal

import (
	"fmt"
	"iter"
	"reflect"
)

const (
	pageShift = 6
	pageSize  = 1 << pageShift // 64 rows per page: stable pointers without per-row heap allocs.
	pageMask  = pageSize - 1
)

type dirtyState uint8

const (
	dirtyNone dirtyState = iota
	dirtyUpsert
	dirtyDelete
	dirtyInserted
)

type dirtySlot struct {
	epoch  uint64
	entity Entity
	state  dirtyState
}

type tableUndoKind uint8

const (
	tableUndoUpdate tableUndoKind = iota
	tableUndoInsert
	tableUndoTombstone
	tableUndoUntombstone
	tableUndoFlushRemove
)

type tableUndo[T any] struct {
	kind                 tableUndoKind
	entity               Entity
	denseIdx             int32
	oldVal               T
	prevDirty            dirtySlot
	removedWasTombstoned bool
	swappedEntity        Entity
	swappedFromIdx       int32
}

type tableMark struct {
	undoLen      int
	tombstoneLen int
	dirtyLen     int
}

type anyTable interface {
	name() string
	visibility() Visibility
	elemType() reflect.Type
	beginTick(epoch uint64)
	cascadeDelete(e Entity, recordUndo bool)
	flushSystem()
	commitTick() (TableChanges, bool)
	rollbackTick()
	savepointMark() tableMark
	rollbackTo(m tableMark)
	setRaw(e Entity, v any) error
}

// table stores one component type T in a paged sparse set.
//
// Iteration order: dense insertion order with deterministic swap-remove when deletes are
// flushed at the end of a system. Order is not sorted by Entity ID, but is 100% deterministic
// across runs and replays for identical inputs.
//
// Pointer stability: values live in fixed-size heap pages (*[64]T) that never move or
// reallocate, and deletes are tombstoned until the system returns. Therefore a *T returned
// by Write[T].Mut remains valid for the entire duration of the system even if new rows are
// inserted into the same table.
type table[T any] struct {
	wireName       string
	vis            Visibility
	goType         reflect.Type
	hasRefs        bool
	entities       *entityStore
	denseEntities  []Entity
	pages          []*[pageSize]T
	slotToDense    []int32
	tombstoned     []bool
	tombstoneList  []Entity
	dirty          []dirtySlot
	dirtySlots     []uint32
	commitUpserted []Entity
	commitDeleted  []Entity
	tickEpoch      uint64
	undo           []tableUndo[T]
	recording      bool
}

func newTable[T any](wireName string, vis Visibility, es *entityStore) *table[T] {
	goType := reflect.TypeFor[T]()

	return &table[T]{
		wireName:      wireName,
		vis:           vis,
		goType:        goType,
		hasRefs:       typeHasRefs(goType),
		entities:      es,
		denseEntities: make([]Entity, 0, 64),
		pages:         make([]*[pageSize]T, 0, 4),
		slotToDense:   make([]int32, 0, 256),
		tombstoned:    make([]bool, 0, 64),
		tombstoneList: make([]Entity, 0, 16),
		dirty:         make([]dirtySlot, 0, 256),
		dirtySlots:    make([]uint32, 0, 64),
		undo:          make([]tableUndo[T], 0, 64),
	}
}

func (t *table[T]) name() string           { return t.wireName }
func (t *table[T]) visibility() Visibility { return t.vis }
func (t *table[T]) elemType() reflect.Type { return t.goType }

func (t *table[T]) beginTick(epoch uint64) {
	t.tickEpoch = epoch
	t.recording = true
	t.undo = t.undo[:0]
	t.dirtySlots = t.dirtySlots[:0]
}

func (t *table[T]) ensureSlot(idx uint32) {
	need := int(idx) + 1
	if need > len(t.slotToDense) {
		oldLen := len(t.slotToDense)
		grown := make([]int32, max(need, oldLen*2, 64))
		copy(grown, t.slotToDense)

		for i := oldLen; i < len(grown); i++ {
			grown[i] = -1
		}

		t.slotToDense = grown
	}

	if need > len(t.dirty) {
		grown := make([]dirtySlot, max(need, len(t.dirty)*2, 64))
		copy(grown, t.dirty)
		t.dirty = grown
	}
}

func (t *table[T]) ensurePage(denseIdx int32) {
	pageIdx := int(denseIdx) >> pageShift
	for len(t.pages) <= pageIdx {
		t.pages = append(t.pages, new([pageSize]T))
	}
}

func (t *table[T]) valPtr(denseIdx int32) *T {
	return &t.pages[denseIdx>>pageShift][denseIdx&pageMask]
}

// lookup returns the dense index of e if e is alive and holds a non-tombstoned row in t.
// Pure read: safe for concurrent Read[T] systems.
func (t *table[T]) lookup(e Entity) (int32, bool) {
	if !t.entities.isLive(e) {
		return -1, false
	}

	idx := entityIndex(e)
	if int(idx) >= len(t.slotToDense) {
		return -1, false
	}

	denseIdx := t.slotToDense[idx]
	if denseIdx < 0 || t.denseEntities[denseIdx] != e || t.tombstoned[denseIdx] {
		return -1, false
	}

	return denseIdx, true
}

func (t *table[T]) get(e Entity) (T, bool) {
	denseIdx, ok := t.lookup(e)
	if !ok {
		var zero T
		return zero, false
	}

	return *t.valPtr(denseIdx), true
}

func (t *table[T]) has(e Entity) bool {
	_, ok := t.lookup(e)
	return ok
}

func (t *table[T]) count() int {
	n := 0

	for i, e := range t.denseEntities {
		if !t.tombstoned[i] && t.entities.isLive(e) {
			n++
		}
	}

	return n
}

func (t *table[T]) all() iter.Seq2[Entity, T] {
	return func(yield func(Entity, T) bool) {
		n := len(t.denseEntities)
		for i := range n {
			if t.tombstoned[i] {
				continue
			}

			e := t.denseEntities[i]
			if !t.entities.isLive(e) {
				continue
			}

			if !yield(e, *t.valPtr(int32(i))) {
				return
			}
		}
	}
}

func (t *table[T]) markDirty(e Entity, next dirtyState) dirtySlot {
	if !t.recording {
		return dirtySlot{}
	}

	idx := entityIndex(e)
	t.ensureSlot(idx)
	prev := t.dirty[idx]

	cur := prev
	if cur.epoch != t.tickEpoch {
		cur = dirtySlot{epoch: t.tickEpoch, entity: e, state: dirtyNone}
		t.dirtySlots = append(t.dirtySlots, idx)
	}

	cur.entity = e

	switch next {
	case dirtyInserted:
		if cur.state == dirtyDelete {
			cur.state = dirtyUpsert
		} else {
			cur.state = dirtyInserted
		}
	case dirtyUpsert:
		if cur.state != dirtyInserted {
			cur.state = dirtyUpsert
		}
	case dirtyDelete:
		if cur.state == dirtyInserted {
			cur.state = dirtyNone
		} else {
			cur.state = dirtyDelete
		}
	case dirtyNone:
		cur.state = dirtyNone
	}

	t.dirty[idx] = cur

	return prev
}

func (t *table[T]) mut(e Entity) *T {
	denseIdx, ok := t.lookup(e)
	if !ok {
		return nil
	}

	ptr := t.valPtr(denseIdx)
	prevDirty := t.markDirty(e, dirtyUpsert)

	if t.recording {
		t.undo = append(t.undo, tableUndo[T]{
			kind:      tableUndoUpdate,
			entity:    e,
			denseIdx:  denseIdx,
			oldVal:    cloneValue(*ptr, t.hasRefs),
			prevDirty: prevDirty,
		})
	}

	return ptr
}

func (t *table[T]) set(e Entity, v T) {
	if !t.entities.isLive(e) {
		return
	}

	idx := entityIndex(e)
	t.ensureSlot(idx)
	denseIdx := t.slotToDense[idx]

	if denseIdx >= 0 && t.denseEntities[denseIdx] == e {
		ptr := t.valPtr(denseIdx)
		if t.tombstoned[denseIdx] {
			prevDirty := t.markDirty(e, dirtyUpsert)
			if t.recording {
				t.undo = append(t.undo, tableUndo[T]{
					kind:      tableUndoUntombstone,
					entity:    e,
					denseIdx:  denseIdx,
					oldVal:    cloneValue(*ptr, t.hasRefs),
					prevDirty: prevDirty,
				})
			}

			t.tombstoned[denseIdx] = false
			*ptr = v

			return
		}

		prevDirty := t.markDirty(e, dirtyUpsert)
		if t.recording {
			t.undo = append(t.undo, tableUndo[T]{
				kind:      tableUndoUpdate,
				entity:    e,
				denseIdx:  denseIdx,
				oldVal:    cloneValue(*ptr, t.hasRefs),
				prevDirty: prevDirty,
			})
		}

		*ptr = v

		return
	}

	// Insert a new row at the tail of the dense arrays.
	//nolint:gosec // G115: dense table row count fits in int32.
	newIdx := int32(len(t.denseEntities))
	t.ensurePage(newIdx)
	t.denseEntities = append(t.denseEntities, e)
	t.tombstoned = append(t.tombstoned, false)
	t.slotToDense[idx] = newIdx
	*t.valPtr(newIdx) = v

	prevDirty := t.markDirty(e, dirtyInserted)
	if t.recording {
		t.undo = append(t.undo, tableUndo[T]{
			kind:      tableUndoInsert,
			entity:    e,
			denseIdx:  newIdx,
			prevDirty: prevDirty,
		})
	}
}

func (t *table[T]) del(e Entity) {
	denseIdx, ok := t.lookup(e)
	if !ok {
		return
	}

	prevDirty := t.markDirty(e, dirtyDelete)
	if t.recording {
		t.undo = append(t.undo, tableUndo[T]{
			kind:      tableUndoTombstone,
			entity:    e,
			denseIdx:  denseIdx,
			prevDirty: prevDirty,
		})
	}

	t.tombstoned[denseIdx] = true
	t.tombstoneList = append(t.tombstoneList, e)
}

func (t *table[T]) setRaw(e Entity, v any) error {
	typed, ok := v.(T)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %T", ErrInvalidType, t.wireName, v)
	}

	t.set(e, typed)

	return nil
}

// swapRemove physically removes denseIdx by moving the last dense entry into its slot.
func (t *table[T]) swapRemove(denseIdx int32, recordUndo bool, prevDirty dirtySlot) {
	//nolint:gosec // G115: dense index fits in int32.
	lastIdx := int32(len(t.denseEntities) - 1)
	removedEntity := t.denseEntities[denseIdx]
	removedVal := *t.valPtr(denseIdx)
	removedTomb := t.tombstoned[denseIdx]

	var swappedEntity Entity
	if denseIdx != lastIdx {
		swappedEntity = t.denseEntities[lastIdx]
		t.denseEntities[denseIdx] = swappedEntity
		*t.valPtr(denseIdx) = *t.valPtr(lastIdx)
		t.tombstoned[denseIdx] = t.tombstoned[lastIdx]
		t.slotToDense[entityIndex(swappedEntity)] = denseIdx
	}

	var zero T

	*t.valPtr(lastIdx) = zero
	t.denseEntities = t.denseEntities[:lastIdx]
	t.tombstoned = t.tombstoned[:lastIdx]
	t.slotToDense[entityIndex(removedEntity)] = -1

	if recordUndo {
		t.undo = append(t.undo, tableUndo[T]{
			kind:                 tableUndoFlushRemove,
			entity:               removedEntity,
			denseIdx:             denseIdx,
			oldVal:               removedVal,
			prevDirty:            prevDirty,
			removedWasTombstoned: removedTomb,
			swappedEntity:        swappedEntity,
			swappedFromIdx:       lastIdx,
		})
	}
}

func (t *table[T]) cascadeDelete(e Entity, recordUndo bool) {
	idx := entityIndex(e)
	if int(idx) >= len(t.slotToDense) {
		return
	}

	denseIdx := t.slotToDense[idx]
	if denseIdx < 0 || t.denseEntities[denseIdx] != e {
		return
	}

	var prevDirty dirtySlot
	if !t.tombstoned[denseIdx] {
		prevDirty = t.markDirty(e, dirtyDelete)
	} else {
		prevDirty = t.dirty[idx]
	}

	t.swapRemove(denseIdx, recordUndo, prevDirty)
}

func (t *table[T]) flushSystem() {
	if len(t.tombstoneList) == 0 {
		return
	}

	for _, e := range t.tombstoneList {
		idx := entityIndex(e)
		if int(idx) >= len(t.slotToDense) {
			continue
		}

		denseIdx := t.slotToDense[idx]
		if denseIdx < 0 || t.denseEntities[denseIdx] != e || !t.tombstoned[denseIdx] {
			continue
		}

		t.swapRemove(denseIdx, t.recording, t.dirty[idx])
	}

	t.tombstoneList = t.tombstoneList[:0]
}

func (t *table[T]) savepointMark() tableMark {
	return tableMark{
		undoLen:      len(t.undo),
		tombstoneLen: len(t.tombstoneList),
		dirtyLen:     len(t.dirtySlots),
	}
}

func (t *table[T]) rollbackTo(m tableMark) {
	for i := len(t.undo) - 1; i >= m.undoLen; i-- {
		u := t.undo[i]
		t.applyUndo(u)
	}

	t.undo = t.undo[:m.undoLen]
	if len(t.tombstoneList) > m.tombstoneLen {
		t.tombstoneList = t.tombstoneList[:m.tombstoneLen]
	}

	if len(t.dirtySlots) > m.dirtyLen {
		t.dirtySlots = t.dirtySlots[:m.dirtyLen]
	}
}

func (t *table[T]) applyUndo(u tableUndo[T]) {
	switch u.kind {
	case tableUndoUpdate:
		*t.valPtr(u.denseIdx) = u.oldVal
		t.dirty[entityIndex(u.entity)] = u.prevDirty
	case tableUndoInsert:
		var zero T

		*t.valPtr(u.denseIdx) = zero
		t.denseEntities = t.denseEntities[:u.denseIdx]
		t.tombstoned = t.tombstoned[:u.denseIdx]
		t.slotToDense[entityIndex(u.entity)] = -1
		t.dirty[entityIndex(u.entity)] = u.prevDirty
	case tableUndoTombstone:
		t.tombstoned[u.denseIdx] = false
		t.dirty[entityIndex(u.entity)] = u.prevDirty
	case tableUndoUntombstone:
		*t.valPtr(u.denseIdx) = u.oldVal
		t.tombstoned[u.denseIdx] = true
		t.dirty[entityIndex(u.entity)] = u.prevDirty
	case tableUndoFlushRemove:
		t.ensurePage(u.swappedFromIdx)
		t.denseEntities = append(t.denseEntities, 0)
		t.tombstoned = append(t.tombstoned, false)

		if u.denseIdx != u.swappedFromIdx {
			t.denseEntities[u.swappedFromIdx] = u.swappedEntity
			*t.valPtr(u.swappedFromIdx) = *t.valPtr(u.denseIdx)
			t.tombstoned[u.swappedFromIdx] = t.tombstoned[u.denseIdx]
			t.slotToDense[entityIndex(u.swappedEntity)] = u.swappedFromIdx
		}

		t.denseEntities[u.denseIdx] = u.entity
		*t.valPtr(u.denseIdx) = u.oldVal
		t.tombstoned[u.denseIdx] = u.removedWasTombstoned
		t.slotToDense[entityIndex(u.entity)] = u.denseIdx
		t.dirty[entityIndex(u.entity)] = u.prevDirty
	}
}

func (t *table[T]) commitTick() (TableChanges, bool) {
	t.recording = false
	t.undo = t.undo[:0]
	t.tombstoneList = t.tombstoneList[:0]

	if len(t.dirtySlots) == 0 {
		return TableChanges{}, false
	}

	t.commitUpserted = t.commitUpserted[:0]
	t.commitDeleted = t.commitDeleted[:0]

	for _, idx := range t.dirtySlots {
		ds := t.dirty[idx]
		if ds.epoch != t.tickEpoch {
			continue
		}

		switch ds.state {
		case dirtyUpsert, dirtyInserted:
			t.commitUpserted = append(t.commitUpserted, ds.entity)
		case dirtyDelete:
			t.commitDeleted = append(t.commitDeleted, ds.entity)
		case dirtyNone:
		}
	}

	t.dirtySlots = t.dirtySlots[:0]

	if len(t.commitUpserted) == 0 && len(t.commitDeleted) == 0 {
		return TableChanges{}, false
	}

	return TableChanges{
		Name:       t.wireName,
		Visibility: t.vis,
		Upserted:   t.commitUpserted,
		Deleted:    t.commitDeleted,
	}, true
}

func (t *table[T]) rollbackTick() {
	dirtyCopy := t.dirtySlots
	t.rollbackTo(tableMark{undoLen: 0, tombstoneLen: 0, dirtyLen: 0})

	for _, idx := range dirtyCopy {
		t.dirty[idx] = dirtySlot{}
	}

	t.dirtySlots = t.dirtySlots[:0]
	t.tombstoneList = t.tombstoneList[:0]
	t.recording = false
}

// Read is read-only access to a component table.
type Read[T any] struct {
	tbl *table[T]
}

// Get returns e's row in the table, or (zero, false) if e has no live row.
func (r Read[T]) Get(e Entity) (T, bool) {
	return r.tbl.get(e)
}

// Has reports whether e currently has a live row in the table.
func (r Read[T]) Has(e Entity) bool {
	return r.tbl.has(e)
}

// All iterates every live, non-tombstoned row in deterministic order.
func (r Read[T]) All() iter.Seq2[Entity, T] {
	return r.tbl.all()
}

// Len returns the number of live, non-tombstoned rows in the table.
func (r Read[T]) Len() int {
	return r.tbl.count()
}

func (Read[T]) bindField(b *systemBinder, field reflect.Value) error {
	tbl, err := lookupTable[T](b.shard)
	if err != nil {
		return err
	}

	b.access.addRead(resourceKey{kind: resComponent, typ: tbl.goType})
	field.Set(reflect.ValueOf(Read[T]{tbl: tbl}))

	return nil
}

// Write is read-write access to a component table.
type Write[T any] struct {
	Read[T]
}

// Mut returns a pointer to e's row valid until the system returns and marks the row dirty.
// Returns nil if e has no live row in the table.
func (w Write[T]) Mut(e Entity) *T {
	return w.tbl.mut(e)
}

// Set inserts or replaces e's row in the table and marks it dirty.
// If e is not alive, Set is a no-op.
func (w Write[T]) Set(e Entity, v T) {
	w.tbl.set(e, v)
}

// Delete tombstones e's row in the table. Subsequent reads in the same system see the row
// as absent; physical removal runs when the system returns, so deleting during All() is safe.
func (w Write[T]) Delete(e Entity) {
	w.tbl.del(e)
}

func (Write[T]) bindField(b *systemBinder, field reflect.Value) error {
	tbl, err := lookupTable[T](b.shard)
	if err != nil {
		return err
	}

	b.access.addWrite(resourceKey{kind: resComponent, typ: tbl.goType})
	b.addWriteTable(tbl)
	field.Set(reflect.ValueOf(Write[T]{Read[T]{tbl: tbl}}))

	return nil
}

func lookupTable[T any](s *Shard) (*table[T], error) {
	goType := reflect.TypeFor[T]()

	raw, ok := s.tablesByType[goType]
	if !ok {
		return nil, fmt.Errorf("%w: component %s", ErrUndeclaredType, goType.String())
	}

	tbl, ok := raw.(*table[T])
	if !ok {
		return nil, fmt.Errorf("%w: component %s type mismatch", ErrInvalidType, goType.String())
	}

	return tbl, nil
}
