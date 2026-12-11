package cardinal

import (
	"math"
	"reflect"
)

type slotState uint8

const (
	slotFree    slotState = iota // on the free list, or popped from it by an aborted spawn
	slotAlive                    // holds a live entity
	slotDying                    // destroyed this tick: not alive, freed at commit
	slotRetired                  // its generation would wrap: never used again
)

// entitySlot is one entry of the entity store. gen is the generation of the entity that holds the
// slot, or of the next one to take it when the slot is free.
type entitySlot struct {
	gen   uint32
	state slotState
	// fresh is set for a slot spawned into during the current tick.
	fresh bool
	owner Identity
}

// entityStore allocates entity IDs. Its slots, their generations and owners, and the order of the
// free list are all state: the next spawn's ID depends on them, so they are part of the digest,
// of View and of Load.
//
// During a tick nothing is freed: a destroyed entity is only marked, and a spawn takes a slot
// freed in an earlier tick or a new one. So an ID is never reused inside a tick, and undoing a
// tick is a matter of unmarking.
type entityStore struct {
	slots []entitySlot
	// free is a stack. During a tick spawns move freeTop down instead of popping, so the popped
	// entries stay in place above it and an abort only has to move freeTop back.
	free    []uint32
	freeTop int
	slots0  int // len(slots) when the tick started

	spawned   []uint32 // slots spawned into this tick, in order
	destroyed []uint32 // slots marked dying this tick, in order

	acc    uint64 // digest accumulator over slots and the free list
	tx     *txState
	tables []anyTable

	spawnedOut   []Entity
	destroyedOut []Entity
}

func newEntityStore(tx *txState) *entityStore {
	return &entityStore{tx: tx}
}

// alive reports whether e names a live entity.
func (es *entityStore) alive(e Entity) bool {
	idx := e.Index()
	if int(idx) >= len(es.slots) {
		return false
	}

	slot := &es.slots[idx]

	return slot.state == slotAlive && slot.gen == e.Generation()
}

func (es *entityStore) owner(e Entity) Identity {
	if !es.alive(e) {
		return ""
	}

	return es.slots[e.Index()].owner
}

// spawn takes the slot on top of the free list, or a new one when the list is empty.
func (es *entityStore) spawn(owner Identity) Entity {
	var idx uint32

	if es.freeTop > 0 {
		es.freeTop--
		idx = es.free[es.freeTop]
	} else {
		if len(es.slots) >= math.MaxUint32 {
			panic("cardinal: entity slots exhausted")
		}

		idx = uint32(len(es.slots)) //nolint:gosec // G115: checked against MaxUint32 above.
		es.slots = append(es.slots, entitySlot{gen: 1})
	}

	slot := &es.slots[idx]
	slot.state = slotAlive
	slot.fresh = true
	slot.owner = owner

	es.spawned = append(es.spawned, idx)

	if es.tx.inSavepoint {
		es.tx.logUndo(undoSpawn, 0, idx)
	}

	return makeEntity(idx, slot.gen)
}

// undoSpawn reverses the most recent spawn, which took slot idx.
func (es *entityStore) undoSpawn(idx uint32) {
	es.spawned = es.spawned[:len(es.spawned)-1]

	if int(idx) >= es.slots0 {
		// A new slot is appended only when the free list is empty, so it is the last one.
		es.slots = es.slots[:idx]
		return
	}

	es.slots[idx] = entitySlot{gen: es.slots[idx].gen}
	es.freeTop++
}

// destroy marks e dying and hides its rows in every table at once.
func (es *entityStore) destroy(e Entity) {
	if !es.alive(e) {
		return
	}

	idx := e.Index()
	es.slots[idx].state = slotDying
	es.destroyed = append(es.destroyed, idx)

	if es.tx.inSavepoint {
		es.tx.logUndo(undoDestroy, 0, idx)
	}

	for _, tbl := range es.tables {
		tbl.base().cascade(e)
	}
}

// undoDestroy reverses the most recent destroy. The rows it hid were logged after it, so they are
// already back.
func (es *entityStore) undoDestroy(idx uint32) {
	es.destroyed = es.destroyed[:len(es.destroyed)-1]
	es.slots[idx].state = slotAlive
}

// commit frees the slots destroyed this tick, bumping their generations, and folds every slot and
// free-list change into the digest. With report set it also lists the entities that were spawned
// or destroyed, net of the tick: one that was spawned and destroyed in the same tick is in
// neither list.
func (es *entityStore) commit(report bool) {
	if report {
		es.spawnedOut = es.spawnedOut[:0]
		es.destroyedOut = es.destroyedOut[:0]
	}

	if len(es.spawned) == 0 && len(es.destroyed) == 0 {
		return
	}

	for _, idx := range es.spawned {
		slot := &es.slots[idx]
		if int(idx) < es.slots0 {
			es.acc -= slotTerm(idx, slot.gen, slotFree, "")
		}

		if slot.state == slotAlive {
			es.acc += slotTerm(idx, slot.gen, slotAlive, slot.owner)

			if report {
				es.spawnedOut = append(es.spawnedOut, makeEntity(idx, slot.gen))
			}
		}
	}

	// The free-list entries the spawns took.
	for pos := es.freeTop; pos < len(es.free); pos++ {
		es.acc -= freeTerm(pos, es.free[pos])
	}

	es.free = es.free[:es.freeTop]

	for _, idx := range es.destroyed {
		es.release(idx, report)
	}

	for _, idx := range es.spawned {
		es.slots[idx].fresh = false
	}

	es.endTick()
}

// release frees a dying slot.
func (es *entityStore) release(idx uint32, report bool) {
	slot := &es.slots[idx]

	if !slot.fresh {
		es.acc -= slotTerm(idx, slot.gen, slotAlive, slot.owner)

		if report {
			es.destroyedOut = append(es.destroyedOut, makeEntity(idx, slot.gen))
		}
	}

	slot.owner = ""

	if slot.gen == math.MaxUint32 {
		// The next generation would wrap to a value an old Entity could still hold.
		slot.state = slotRetired
	} else {
		slot.gen++
		slot.state = slotFree
		es.acc += freeTerm(len(es.free), idx)
		es.free = append(es.free, idx)
	}

	es.acc += slotTerm(idx, slot.gen, slot.state, "")
}

// abort puts the store back as it was when the tick started.
func (es *entityStore) abort() {
	for _, idx := range es.destroyed {
		if int(idx) < es.slots0 {
			es.slots[idx].state = slotAlive
		}
	}

	for _, idx := range es.spawned {
		if int(idx) < es.slots0 {
			es.slots[idx] = entitySlot{gen: es.slots[idx].gen}
		}
	}

	clear(es.slots[es.slots0:])
	es.slots = es.slots[:es.slots0]
	es.endTick()
}

func (es *entityStore) endTick() {
	es.spawned = es.spawned[:0]
	es.destroyed = es.destroyed[:0]
	es.freeTop = len(es.free)
	es.slots0 = len(es.slots)
}

// digest returns the entity store's part of the shard digest.
func (es *entityStore) digest() uint64 {
	return fold(es.acc^fold(uint64(len(es.slots))^hashK0, hashK1), fold(uint64(len(es.free))^hashK2, hashK3))
}

// scratchAcc recomputes acc from the slots and the free list.
func (es *entityStore) scratchAcc() uint64 {
	var acc uint64

	for i := range es.slots {
		slot := &es.slots[i]
		acc += slotTerm(uint32(i), slot.gen, slot.state, slot.owner)
	}

	for pos, idx := range es.free {
		acc += freeTerm(pos, idx)
	}

	return acc
}

// slotTerm is one slot's contribution to the entity digest.
func slotTerm(idx, gen uint32, state slotState, owner Identity) uint64 {
	h := mix(hashK2^uint64(idx), uint64(gen)<<8|uint64(state))
	return fold(hashString(h, string(owner)), hashK3)
}

// freeTerm is one free-list entry's contribution to the entity digest, tagged with its position.
func freeTerm(pos int, idx uint32) uint64 {
	//nolint:gosec // G115: pos is a non-negative index.
	return fold(fold(uint64(pos)^hashK3, hashK0)^uint64(idx), hashK1)
}

// Entities spawns and destroys entities.
type Entities struct {
	store *entityStore
}

// Spawn creates an entity owned by owner. Its ID is not reused until a later tick.
func (en Entities) Spawn(owner Identity) Entity {
	return en.store.spawn(owner)
}

// Destroy makes e not alive at once: every row it holds is absent to every later read. Its rows
// are removed and its slot freed when the tick commits. Destroying an entity that is not alive
// does nothing.
func (en Entities) Destroy(e Entity) {
	en.store.destroy(e)
}

// Alive reports whether e currently refers to a live entity.
func (en Entities) Alive(e Entity) bool {
	return en.store.alive(e)
}

// Owner returns the owning Identity of e, or "" if e is not alive.
func (en Entities) Owner(e Entity) Identity {
	return en.store.owner(e)
}

//nolint:unparam // Implements fieldBinder.
func (Entities) bindField(b *systemBinder, field reflect.Value) error {
	b.access.entities = true
	field.Set(reflect.ValueOf(Entities{store: b.shard.ents}))

	return nil
}
