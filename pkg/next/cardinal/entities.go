package cardinal

import "reflect"

type entitySlot struct {
	gen        uint32
	alive      bool
	tombstoned bool
	owner      Identity
}

type entityUndoKind uint8

const (
	entityUndoSpawnNew entityUndoKind = iota
	entityUndoSpawnReuse
	entityUndoDestroy
	entityUndoFlushDestroy
)

type entityUndo struct {
	kind  entityUndoKind
	index uint32
	slot  entitySlot
}

type entityStore struct {
	slots       []entitySlot
	free        []uint32
	pendingFree []uint32
	tombstoned  []uint32
	undo        []entityUndo
	recording   bool
}

func newEntityStore() *entityStore {
	return &entityStore{
		slots:       make([]entitySlot, 0, 256),
		free:        make([]uint32, 0, 64),
		pendingFree: make([]uint32, 0, 64),
		tombstoned:  make([]uint32, 0, 32),
		undo:        make([]entityUndo, 0, 64),
	}
}

func (es *entityStore) spawn(owner Identity) Entity {
	if n := len(es.free); n > 0 {
		idx := es.free[n-1]
		es.free = es.free[:n-1]
		prev := es.slots[idx]

		if es.recording {
			es.undo = append(es.undo, entityUndo{
				kind:  entityUndoSpawnReuse,
				index: idx,
				slot:  prev,
			})
		}

		es.slots[idx] = entitySlot{
			gen:   prev.gen,
			alive: true,
			owner: owner,
		}

		return makeEntity(idx, prev.gen)
	}

	//nolint:gosec // G115: shard entity slot count fits in uint32.
	idx := uint32(len(es.slots))
	if es.recording {
		es.undo = append(es.undo, entityUndo{
			kind:  entityUndoSpawnNew,
			index: idx,
		})
	}

	es.slots = append(es.slots, entitySlot{
		gen:   1,
		alive: true,
		owner: owner,
	})

	return makeEntity(idx, 1)
}

func (es *entityStore) destroy(e Entity) {
	if e == 0 {
		return
	}

	idx := entityIndex(e)
	if int(idx) >= len(es.slots) {
		return
	}

	slot := &es.slots[idx]
	if !slot.alive || slot.tombstoned || slot.gen != entityGen(e) {
		return
	}

	if es.recording {
		es.undo = append(es.undo, entityUndo{
			kind:  entityUndoDestroy,
			index: idx,
			slot:  *slot,
		})
	}

	slot.tombstoned = true
	es.tombstoned = append(es.tombstoned, idx)
}

// destroyImmediate removes an entity outside a tick (host/test setup).
func (es *entityStore) destroyImmediate(e Entity, tables []anyTable) {
	if !es.isLive(e) {
		return
	}

	idx := entityIndex(e)
	for _, tbl := range tables {
		tbl.cascadeDelete(e, false)
	}

	slot := &es.slots[idx]
	slot.alive = false
	slot.tombstoned = false
	slot.owner = ""
	slot.gen = nextGen(slot.gen)

	es.free = append(es.free, idx)
}

// isLive reports whether e currently refers to a live, non-tombstoned entity.
// It performs only memory reads and is safe to call concurrently from parallel Read systems.
func (es *entityStore) isLive(e Entity) bool {
	if e == 0 {
		return false
	}

	idx := entityIndex(e)
	if int(idx) >= len(es.slots) {
		return false
	}

	slot := es.slots[idx]

	return slot.alive && !slot.tombstoned && slot.gen == entityGen(e)
}

func (es *entityStore) owner(e Entity) Identity {
	if !es.isLive(e) {
		return ""
	}

	return es.slots[entityIndex(e)].owner
}

type entityMark struct {
	undoLen      int
	tombstoneLen int
}

func (es *entityStore) mark() entityMark {
	return entityMark{
		undoLen:      len(es.undo),
		tombstoneLen: len(es.tombstoned),
	}
}

func (es *entityStore) rollbackTo(m entityMark) {
	for i := len(es.undo) - 1; i >= m.undoLen; i-- {
		u := es.undo[i]
		switch u.kind {
		case entityUndoSpawnNew:
			es.slots = es.slots[:u.index]
		case entityUndoSpawnReuse:
			es.slots[u.index] = u.slot
			es.free = append(es.free, u.index)
		case entityUndoDestroy:
			es.slots[u.index] = u.slot
		case entityUndoFlushDestroy:
			es.slots[u.index] = u.slot
		}
	}

	es.undo = es.undo[:m.undoLen]
	if len(es.tombstoned) > m.tombstoneLen {
		es.tombstoned = es.tombstoned[:m.tombstoneLen]
	}
}

// flushSystem applies tombstoned entity destroys after a system returns, cascading
// removal across every component table while preserving tick-level rollback info.
func (es *entityStore) flushSystem(tables []anyTable) {
	if len(es.tombstoned) == 0 {
		return
	}

	for _, idx := range es.tombstoned {
		slot := &es.slots[idx]
		if !slot.alive || !slot.tombstoned {
			continue
		}

		e := makeEntity(idx, slot.gen)
		for _, tbl := range tables {
			tbl.cascadeDelete(e, es.recording)
		}

		if es.recording {
			es.undo = append(es.undo, entityUndo{
				kind:  entityUndoFlushDestroy,
				index: idx,
				slot:  *slot,
			})
		}

		slot.alive = false
		slot.tombstoned = false
		slot.owner = ""

		es.pendingFree = append(es.pendingFree, idx)
	}

	es.tombstoned = es.tombstoned[:0]
}

// commitTick finalizes destroyed slots onto the freelist with bumped generations.
func (es *entityStore) commitTick() {
	for _, idx := range es.pendingFree {
		es.slots[idx].gen = nextGen(es.slots[idx].gen)
		es.free = append(es.free, idx)
	}

	es.pendingFree = es.pendingFree[:0]
	es.tombstoned = es.tombstoned[:0]
	es.undo = es.undo[:0]
	es.recording = false
}

// rollbackTick restores the entity store to the exact state before the tick began.
func (es *entityStore) rollbackTick() {
	es.rollbackTo(entityMark{undoLen: 0, tombstoneLen: 0})
	es.pendingFree = es.pendingFree[:0]
	es.tombstoned = es.tombstoned[:0]
	es.recording = false
}

func nextGen(g uint32) uint32 {
	g++
	if g == 0 {
		return 1
	}

	return g
}

// Entities spawns and destroys entities. Destroy cascades to every component table
// when the system returns, and tombstones the entity immediately within the system.
type Entities struct {
	store *entityStore
}

// Spawn creates a new entity owned by owner and returns its 64-bit generational ID.
func (en Entities) Spawn(owner Identity) Entity {
	return en.store.spawn(owner)
}

// Destroy marks e for destruction. Within the current system e immediately appears absent
// from every table; physical removal cascades across all tables when the system returns.
func (en Entities) Destroy(e Entity) {
	en.store.destroy(e)
}

// Alive reports whether e currently refers to a live entity.
func (en Entities) Alive(e Entity) bool {
	return en.store.isLive(e)
}

// Owner returns the owning Identity of e, or "" if e is not alive.
func (en Entities) Owner(e Entity) Identity {
	return en.store.owner(e)
}

//nolint:unparam // Implements fieldBinder interface.
func (Entities) bindField(b *systemBinder, field reflect.Value) error {
	b.access.exclusive = true
	b.hasEntities = true
	field.Set(reflect.ValueOf(Entities{store: b.shard.entities}))

	return nil
}
