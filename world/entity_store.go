package world

import (
	"cmp"
	"iter"
	"math"
	"slices"
)

type slotState uint8

const (
	slotFree    slotState = iota // on the free list
	slotAlive                    // holds a live entity
	slotDying                    // destroyed this tick: not alive, freed at commit
	slotRetired                  // its generation would wrap: never used again
)

// entitySlot is one entry of the entity store. gen is the generation of the entity that holds the
// slot, or of the next one to take it when the slot is free.
//
// The link fields are slot indexes plus one, with zero for none. They thread each live entity onto
// its parent's list of children and its owner's list of entities, both in spawn order. They are
// not state of their own: seq and parent determine them, and Load rebuilds them.
type entitySlot struct {
	gen   uint32
	state slotState
	// fresh is set for a slot spawned into during the current tick.
	fresh bool
	owner Identity
	// seq is the entity's number in spawn order, which makes "in spawn order" a property of the
	// state, so a restored world iterates as the original did.
	seq uint64
	// parent is the slot of the entity this one was spawned as a child of. It never changes.
	parent uint32

	firstChild, lastChild    uint32
	prevSibling, nextSibling uint32
	prevOwned, nextOwned     uint32
}

// ownedList is the list of live entities one identity owns, in spawn order.
type ownedList struct {
	head, tail uint32
}

// tableHider hides an entity's row when the entity is destroyed.
type tableHider interface {
	cascade(e Entity)
}

// entityStore allocates entity IDs and holds what is known of an entity apart from its rows.
//
// During a tick nothing is freed or unlinked: a destroyed entity is only marked dying, and a spawn
// takes a slot freed in an earlier tick or a new one. So an ID is never reused inside a tick, and
// a loop over an entity's children is not disturbed by destroying them.
type entityStore struct {
	slots []entitySlot
	// free is a stack: the last entry is the next slot reused.
	free []uint32
	// seq counts the spawns so far.
	seq uint64

	spawned   []uint32 // slots spawned into this tick, in order
	destroyed []uint32 // slots marked dying this tick, in order

	// owners indexes the live entities by owner. The empty identity owns nothing and has no list.
	owners    map[Identity]*ownedList
	ownerPool []*ownedList

	tables []tableHider

	spawnedOut   []Entity
	destroyedOut []Entity
}

func newEntityStore() *entityStore {
	return &entityStore{owners: make(map[Identity]*ownedList)}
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

// parent returns the entity e was spawned as a child of, or zero. A live entity's parent is live.
func (es *entityStore) parent(e Entity) Entity {
	if !es.alive(e) {
		return 0
	}

	link := es.slots[e.Index()].parent
	if link == 0 {
		return 0
	}

	return EntityFromSlot(link-1, es.slots[link-1].gen)
}

// spawn takes the slot on top of the free list, or a new one when the list is empty, and links it
// under parent, a slot index plus one or zero.
func (es *entityStore) spawn(owner Identity, parent uint32) Entity {
	var idx uint32

	if n := len(es.free); n > 0 {
		idx = es.free[n-1]
		es.free = es.free[:n-1]
	} else {
		if len(es.slots) >= math.MaxUint32 {
			panic("world: entity slots exhausted")
		}

		idx = uint32(len(es.slots)) //nolint:gosec // G115: checked against MaxUint32 above.
		es.slots = append(es.slots, entitySlot{gen: 1})
	}

	es.seq++

	slot := &es.slots[idx]
	slot.state = slotAlive
	slot.fresh = true
	slot.owner = owner
	slot.seq = es.seq

	es.link(idx, parent)
	es.spawned = append(es.spawned, idx)

	return EntityFromSlot(idx, slot.gen)
}

// link appends slot idx to the end of its parent's children and of its owner's entities. It is
// called in spawn order, which is what keeps both lists in that order.
func (es *entityStore) link(idx, parent uint32) {
	slot := &es.slots[idx]
	self := idx + 1

	if parent != 0 {
		p := &es.slots[parent-1]
		slot.parent = parent
		slot.prevSibling = p.lastChild

		if p.lastChild != 0 {
			es.slots[p.lastChild-1].nextSibling = self
		} else {
			p.firstChild = self
		}

		p.lastChild = self
	}

	if slot.owner == "" {
		return
	}

	list := es.owners[slot.owner]
	if list == nil {
		list = es.newOwnedList()
		es.owners[slot.owner] = list
	}

	slot.prevOwned = list.tail

	if list.tail != 0 {
		es.slots[list.tail-1].nextOwned = self
	} else {
		list.head = self
	}

	list.tail = self
}

func (es *entityStore) newOwnedList() *ownedList {
	if n := len(es.ownerPool); n > 0 {
		list := es.ownerPool[n-1]
		es.ownerPool = es.ownerPool[:n-1]

		return list
	}

	return &ownedList{}
}

// unlink takes slot idx off its owner's list and, when withParent is set, off its parent's list
// of children.
func (es *entityStore) unlink(idx uint32, withParent bool) {
	slot := &es.slots[idx]

	if withParent && slot.parent != 0 {
		p := &es.slots[slot.parent-1]

		if slot.prevSibling != 0 {
			es.slots[slot.prevSibling-1].nextSibling = slot.nextSibling
		} else {
			p.firstChild = slot.nextSibling
		}

		if slot.nextSibling != 0 {
			es.slots[slot.nextSibling-1].prevSibling = slot.prevSibling
		} else {
			p.lastChild = slot.prevSibling
		}
	}

	if slot.owner == "" {
		return
	}

	list := es.owners[slot.owner]

	if slot.prevOwned != 0 {
		es.slots[slot.prevOwned-1].nextOwned = slot.nextOwned
	} else {
		list.head = slot.nextOwned
	}

	if slot.nextOwned != 0 {
		es.slots[slot.nextOwned-1].prevOwned = slot.prevOwned
	} else {
		list.tail = slot.prevOwned
	}

	if list.head == 0 {
		delete(es.owners, slot.owner)
		es.ownerPool = append(es.ownerPool, list)
	}
}

// destroy marks e and every descendant of e dying, and hides their rows in every table at once.
// Descendants go depth-first, children in spawn order: e, its first child, that child's subtree,
// its second child, and so on.
func (es *entityStore) destroy(e Entity) {
	if !es.alive(e) {
		return
	}

	root := e.Index() + 1
	cur := root

	for {
		es.markDying(cur - 1)

		// A dying child was destroyed earlier this tick, and its whole subtree with it.
		next := es.aliveFrom(es.slots[cur-1].firstChild)
		for next == 0 && cur != root {
			next = es.aliveFrom(es.slots[cur-1].nextSibling)
			if next == 0 {
				cur = es.slots[cur-1].parent
			}
		}

		if next == 0 {
			return
		}

		cur = next
	}
}

// aliveFrom returns link, or the first sibling after it, that is alive, or zero.
func (es *entityStore) aliveFrom(link uint32) uint32 {
	for link != 0 && es.slots[link-1].state != slotAlive {
		link = es.slots[link-1].nextSibling
	}

	return link
}

// markDying marks the live entity in slot idx dying and hides its rows.
func (es *entityStore) markDying(idx uint32) {
	slot := &es.slots[idx]
	slot.state = slotDying

	es.destroyed = append(es.destroyed, idx)

	e := EntityFromSlot(idx, slot.gen)
	for _, tbl := range es.tables {
		tbl.cascade(e)
	}
}

// children yields the live children of e in spawn order.
func (es *entityStore) children(e Entity) iter.Seq[Entity] {
	return func(yield func(Entity) bool) {
		if !es.alive(e) {
			return
		}

		slot := &es.slots[e.Index()]
		es.walk(slot.firstChild, slot.lastChild, false, yield)
	}
}

// ownedBy yields the live entities id owns, in spawn order.
func (es *entityStore) ownedBy(id Identity) iter.Seq[Entity] {
	return func(yield func(Entity) bool) {
		if list := es.owners[id]; list != nil {
			es.walk(list.head, list.tail, true, yield)
		}
	}
}

// walk yields the live entities on a list from link to stop, following the owner links or the
// sibling links. The list is not unlinked during a tick, so stop is still on it however the loop
// body spawns and destroys.
func (es *entityStore) walk(link, stop uint32, owned bool, yield func(Entity) bool) {
	for link != 0 {
		if slot := &es.slots[link-1]; slot.state == slotAlive && !yield(EntityFromSlot(link-1, slot.gen)) {
			return
		}

		if link == stop {
			return
		}

		if owned {
			link = es.slots[link-1].nextOwned
		} else {
			link = es.slots[link-1].nextSibling
		}
	}
}

// commit frees the slots destroyed this tick, bumping their generations. With report set it also
// lists the entities that were spawned or destroyed, net of the tick: one that was spawned and
// destroyed in the same tick is in neither list.
func (es *entityStore) commit(report bool) {
	es.spawnedOut = es.spawnedOut[:0]
	es.destroyedOut = es.destroyedOut[:0]

	for _, idx := range es.spawned {
		if slot := &es.slots[idx]; report && slot.state == slotAlive {
			es.spawnedOut = append(es.spawnedOut, EntityFromSlot(idx, slot.gen))
		}
	}

	for _, idx := range es.destroyed {
		slot := &es.slots[idx]
		if report && !slot.fresh {
			es.destroyedOut = append(es.destroyedOut, EntityFromSlot(idx, slot.gen))
		}

		// A parent that is not alive is being released too: its list is not worth keeping straight.
		es.unlink(idx, slot.parent != 0 && es.slots[slot.parent-1].state == slotAlive)
		es.release(idx)
	}

	for _, idx := range es.spawned {
		es.slots[idx].fresh = false
	}

	es.spawned = es.spawned[:0]
	es.destroyed = es.destroyed[:0]
}

// release frees slot idx with the next generation, or retires it when the generation would wrap
// to a value an old Entity could still hold.
func (es *entityStore) release(idx uint32) {
	gen := es.slots[idx].gen
	if gen == math.MaxUint32 {
		es.slots[idx] = entitySlot{gen: gen, state: slotRetired}
		return
	}

	es.slots[idx] = entitySlot{gen: gen + 1, state: slotFree}
	es.free = append(es.free, idx)
}

// commitReset releases every slot that holds an entity, live or dying, with the next generation.
// Generations never restart, so no Entity from before the reset names one after it. With report
// set it lists every entity that was alive when the tick started as destroyed.
func (es *entityStore) commitReset(report bool) {
	es.spawnedOut = es.spawnedOut[:0]
	es.destroyedOut = es.destroyedOut[:0]

	// Highest index first, so that the lowest is on top of the free list and reused first.
	for i := len(es.slots) - 1; i >= 0; i-- {
		slot := &es.slots[i]
		if slot.state != slotAlive && slot.state != slotDying {
			continue
		}

		idx := uint32(i) //nolint:gosec // G115: a slot index fits in 32 bits.
		if report && !slot.fresh {
			es.destroyedOut = append(es.destroyedOut, EntityFromSlot(idx, slot.gen))
		}

		es.release(idx)
	}

	slices.Reverse(es.destroyedOut)
	es.clearOwners()
	es.spawned = es.spawned[:0]
	es.destroyed = es.destroyed[:0]
}

func (es *entityStore) clearOwners() {
	for _, list := range es.owners {
		*list = ownedList{}
		es.ownerPool = append(es.ownerPool, list)
	}

	clear(es.owners)
}

// load replaces the entity store with the source's. It checks that the slots and the free list
// agree (the free list holds exactly the slots that are neither alive nor retired, each once) and
// that the parent links describe a forest a world could have built: every parent is alive, was
// spawned before its child and has the same owner, and no two entities share a spawn number.
func (es *entityStore) load(src StateSource) error {
	n := src.EntitySlots()
	if n < 0 || n > math.MaxUint32 {
		return errorf(ErrInvalidState, "%d entity slots", n)
	}

	es.slots = slices.Grow(es.slots[:0], n)[:n]
	es.spawned = es.spawned[:0]
	es.destroyed = es.destroyed[:0]
	es.clearOwners()

	order := make([]uint32, 0, n)
	freeSlots := 0

	for i := range n {
		in := src.EntitySlot(i)
		slot := entitySlot{gen: in.Generation}

		switch {
		case in.Generation == 0 || (in.Alive && in.Retired):
			return errorf(ErrInvalidState, "entity slot %d is malformed", i)
		case in.Alive:
			slot.state, slot.owner, slot.seq = slotAlive, in.Owner, in.Seq

			order = append(order, uint32(i))
		case in.Owner != "" || !in.Parent.IsZero() || in.Seq != 0:
			return errorf(ErrInvalidState,
				"entity slot %d holds no entity but has an owner, a parent or a spawn number", i)
		case in.Retired:
			slot.state = slotRetired
		default:
			freeSlots++
		}

		es.slots[i] = slot
	}

	if err := es.loadFree(src.FreeList(), freeSlots); err != nil {
		return err
	}

	es.seq = src.SpawnSeq()

	return es.loadLinks(src, order)
}

func (es *entityStore) loadFree(free []uint32, freeSlots int) error {
	es.free = append(es.free[:0], free...)
	if len(es.free) != freeSlots {
		return errorf(ErrInvalidState, "free list has %d entries for %d free slots", len(es.free), freeSlots)
	}

	// With the counts equal, every entry naming a distinct free slot means every free slot is named.
	// The fresh flag marks the slots seen.
	for _, idx := range es.free {
		if int(idx) >= len(es.slots) || es.slots[idx].state != slotFree || es.slots[idx].fresh {
			return errorf(ErrInvalidState, "free list entry %d is not a free slot, or is repeated", idx)
		}

		es.slots[idx].fresh = true
	}

	for _, idx := range es.free {
		es.slots[idx].fresh = false
	}

	return nil
}

// loadLinks relinks the live slots, listed in order, in spawn order.
func (es *entityStore) loadLinks(src StateSource, order []uint32) error {
	slices.SortFunc(order, func(a, b uint32) int {
		return cmp.Compare(es.slots[a].seq, es.slots[b].seq)
	})

	var last uint64

	for _, idx := range order {
		slot := &es.slots[idx]
		if slot.seq <= last || slot.seq > es.seq {
			return errorf(
				ErrInvalidState,
				"entity slot %d has spawn number %d, which is zero, repeated or not yet issued",
				idx,
				slot.seq,
			)
		}

		last = slot.seq

		var link uint32

		if parent := src.EntitySlot(int(idx)).Parent; !parent.IsZero() {
			// A parent spawned first is already linked, and cannot be its own descendant.
			if !es.alive(parent) || es.slots[parent.Index()].seq >= slot.seq ||
				es.slots[parent.Index()].owner != slot.owner {
				return errorf(ErrInvalidState, "entity slot %d names %s as its parent, which is not alive, "+
					"was spawned after it or has another owner", idx, parent)
			}

			link = parent.Index() + 1
		}

		es.link(idx, link)
	}

	return nil
}
