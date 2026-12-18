package world

import (
	"iter"
	"strconv"
)

const (
	entityGenBits = 32
	entityGenMask = 1<<entityGenBits - 1
)

// Entity is a generational 64-bit ID, index<<32 | generation. Generations start at 1, so the zero
// Entity is never valid. A slot's generation only ever goes up, across resets of the run too, so
// an Entity a client or another shard still holds never names a later entity.
type Entity uint64

// IsZero reports whether e is the invalid zero Entity.
func (e Entity) IsZero() bool {
	return e == 0
}

// Index returns the slot index, the high word.
func (e Entity) Index() uint32 {
	return uint32(e >> entityGenBits)
}

// Generation returns the slot's generation when e was spawned, the low word.
func (e Entity) Generation() uint32 {
	return uint32(e & entityGenMask)
}

// String prints index and generation as "12v3".
func (e Entity) String() string {
	return strconv.FormatUint(uint64(e.Index()), 10) + "v" + strconv.FormatUint(uint64(e.Generation()), 10)
}

// EntityFromSlot combines a slot index and generation into an Entity.
func EntityFromSlot(index, generation uint32) Entity {
	return Entity(uint64(index)<<entityGenBits | uint64(generation))
}

// Entities spawns and destroys entities, and answers what is known of an entity apart from its
// rows: whether it is alive, who owns it, and where it sits among parents and children. Reads work
// at any time; Spawn, SpawnChild and Destroy only inside a tick, a Do or a restore hook.
type Entities struct {
	w *World
}

// Spawn creates an entity owned by owner. Its ID is not reused until a later tick.
func (en Entities) Spawn(owner Identity) Entity {
	en.w.checkWritable("Entities.Spawn")
	return en.w.ents.spawn(owner, 0)
}

// SpawnChild creates an entity that is a child of parent: it has parent's owner, it is destroyed
// when parent is, and it is found through Children and Table.Of. An entity's parent never changes.
//
// If parent is not alive, SpawnChild spawns nothing and returns the zero Entity, which no table
// accepts a row for. It is counted in [World.DroppedWrites].
func (en Entities) SpawnChild(parent Entity) Entity {
	w := en.w
	w.checkWritable("Entities.SpawnChild")

	if !w.ents.alive(parent) {
		w.droppedWrites++
		return 0
	}

	return w.ents.spawn(w.ents.slots[parent.Index()].owner, parent.Index()+1)
}

// Destroy makes e and every descendant of e not alive at once: every row any of them holds is
// absent to every later read. Descendants go depth-first, children in spawn order. Then every
// hook registered with [Registry.OnDestroy] is called for each of them, in that order. Their rows
// are removed and their slots freed when the tick commits. Destroying an entity that is not alive
// does nothing.
func (en Entities) Destroy(e Entity) {
	w := en.w
	w.checkWritable("Entities.Destroy")

	es := w.ents
	start := len(es.destroyed)
	es.destroy(e)
	end := len(es.destroyed)

	if len(w.onDestroy) == 0 {
		return
	}

	for _, idx := range es.destroyed[start:end] {
		dead := EntityFromSlot(idx, es.slots[idx].gen)
		for _, hook := range w.onDestroy {
			hook(dead)
		}
	}
}

// Alive reports whether e currently refers to a live entity.
func (en Entities) Alive(e Entity) bool {
	return en.w.ents.alive(e)
}

// Owner returns the owning Identity of e, or "" if e is not alive.
func (en Entities) Owner(e Entity) Identity {
	return en.w.ents.owner(e)
}

// Parent returns the entity e was spawned as a child of. It returns the zero Entity if e is a
// root or is not alive.
func (en Entities) Parent(e Entity) Entity {
	return en.w.ents.parent(e)
}

// Children yields the live children of e in the order they were spawned. It costs time in the
// number of children e has, whatever the size of the world. Destroying children during the loop
// is safe; children spawned during it are not visited.
func (en Entities) Children(e Entity) iter.Seq[Entity] {
	return en.w.ents.children(e)
}

// OwnedBy yields the live entities id owns, children included, in the order they were spawned.
// The empty identity owns nothing.
func (en Entities) OwnedBy(id Identity) iter.Seq[Entity] {
	return en.w.ents.ownedBy(id)
}
