package world

import (
	"iter"
	"reflect"
	"strconv"
)

const (
	entityGenBits = 32
	entityGenMask = 1<<entityGenBits - 1
)

// Entity is a generational 64-bit ID, index<<32 | generation. Generations start at 1, so the zero
// Entity is never valid. Both words always travel together: a client that truncates an Entity to
// 32 bits keeps the generation and collides on its second entity rather than on a later slot reuse.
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
// rows: whether it is alive, who owns it, and where it sits among parents and children.
type Entities struct {
	store *entityStore
}

// Spawn creates an entity owned by owner. Its ID is not reused until a later tick.
func (en Entities) Spawn(owner Identity) Entity {
	return en.store.spawn(owner)
}

// SpawnChild creates an entity that is a child of parent: it has parent's owner, it is destroyed
// when parent is, and it is found through Children and Read.Of. An entity's parent never changes.
//
// If parent is not alive, SpawnChild spawns nothing and returns the zero Entity, which no table
// accepts a row for: the effect a system meant to attach to a dead entity is dropped, and counted
// in World.DroppedWrites.
func (en Entities) SpawnChild(parent Entity) Entity {
	return en.store.spawnChild(parent)
}

// Destroy makes e and every descendant of e not alive at once: every row any of them holds is
// absent to every later read. Their rows are removed and their slots freed when the tick commits.
// Descendants go depth-first, children in spawn order. Destroying an entity that is not alive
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

// Parent returns the entity e was spawned as a child of. It returns the zero Entity if e is a
// root or is not alive.
func (en Entities) Parent(e Entity) Entity {
	return en.store.parent(e)
}

// Children yields the live children of e in the order they were spawned. It costs time in the
// number of children e has, whatever the size of the world. Destroying children during the loop
// is safe; children spawned during it are not visited.
func (en Entities) Children(e Entity) iter.Seq[Entity] {
	return en.store.children(e)
}

// OwnedBy yields the live entities id owns, children included, in the order they were spawned.
// The empty identity owns nothing.
func (en Entities) OwnedBy(id Identity) iter.Seq[Entity] {
	return en.store.ownedBy(id)
}

//nolint:unparam // Implements fieldBinder.
func (Entities) bindField(b *systemBinder, field reflect.Value) error {
	b.access.entities = true
	field.Set(reflect.ValueOf(Entities{store: b.world.ents}))

	return nil
}
