package cardinal

import (
	"fmt"
	"iter"
	"math"
	"reflect"
	"slices"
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
	// seq is the entity's number in spawn order: every spawn takes the next one. It is what makes
	// "in spawn order" a property of the state, so a restored shard iterates as the original did.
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

// entityStore allocates entity IDs and holds what is known of an entity apart from its rows: its
// owner and its parent. Its slots, their generations, owners, parents and spawn numbers, and the
// order of the free list are all state: the next spawn's ID and the order children are visited in
// depend on them, so they are part of the digest, of View and of Load.
//
// During a tick nothing is freed or unlinked: a destroyed entity is only marked, and a spawn takes
// a slot freed in an earlier tick or a new one. So an ID is never reused inside a tick, a loop
// over an entity's children is not disturbed by destroying them, and undoing a tick is a matter of
// unmarking the destroyed and dropping the spawned, newest first.
type entityStore struct {
	slots []entitySlot
	// free is a stack. During a tick spawns move freeTop down instead of popping, so the popped
	// entries stay in place above it and an abort only has to move freeTop back.
	free    []uint32
	freeTop int
	slots0  int // len(slots) when the tick started

	// seq counts the spawns so far; seq0 is its value when the tick started.
	seq, seq0 uint64

	spawned   []uint32 // slots spawned into this tick, in order
	destroyed []uint32 // slots marked dying this tick, in order

	// owners indexes the live entities by owner. The empty identity owns nothing and has no list.
	// The map is only ever looked up by key, never ranged over where the order could show.
	owners    map[Identity]*ownedList
	ownerPool []*ownedList

	acc    uint64 // digest accumulator over slots and the free list
	tx     *txState
	tables []anyTable

	spawnedOut   []Entity
	destroyedOut []Entity
}

func newEntityStore(tx *txState) *entityStore {
	return &entityStore{tx: tx, owners: make(map[Identity]*ownedList)}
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

	return makeEntity(link-1, es.slots[link-1].gen)
}

// spawn creates a root entity.
func (es *entityStore) spawn(owner Identity) Entity {
	return es.spawnInto(owner, 0)
}

// spawnChild creates a child of parent with parent's owner. It spawns nothing when parent is not
// alive.
func (es *entityStore) spawnChild(parent Entity) Entity {
	if !es.alive(parent) {
		es.tx.deadWrites++
		return 0
	}

	return es.spawnInto(es.slots[parent.Index()].owner, parent.Index()+1)
}

// spawnInto takes the slot on top of the free list, or a new one when the list is empty, and
// links it under parent, a slot index plus one or zero.
func (es *entityStore) spawnInto(owner Identity, parent uint32) Entity {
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

	es.seq++

	slot := &es.slots[idx]
	slot.state = slotAlive
	slot.fresh = true
	slot.owner = owner
	slot.seq = es.seq

	es.link(idx, parent)
	es.spawned = append(es.spawned, idx)

	if es.tx.inSavepoint {
		es.tx.logUndo(undoSpawn, 0, idx)
	}

	return makeEntity(idx, slot.gen)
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

// undoSpawn reverses the most recent spawn, which took slot idx. Being the most recent, it is the
// last of its parent's children and of its owner's entities.
func (es *entityStore) undoSpawn(idx uint32) {
	es.spawned = es.spawned[:len(es.spawned)-1]
	es.unlink(idx, true)
	es.seq--

	if int(idx) >= es.slots0 {
		// A new slot is appended only when the free list is empty, so it is the last one.
		es.slots[idx] = entitySlot{}
		es.slots = es.slots[:idx]

		return
	}

	es.slots[idx] = entitySlot{gen: es.slots[idx].gen}
	es.freeTop++
}

// destroy marks e and every descendant of e dying, and hides their rows in every table at once.
// Descendants go depth-first, children in spawn order: e, its first child, that child's subtree,
// its second child, and so on. That order is the order their slots are freed in and their rows
// removed in when the tick commits, so it is part of what the next state is.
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

	if es.tx.inSavepoint {
		es.tx.logUndo(undoDestroy, 0, idx)
	}

	e := makeEntity(idx, slot.gen)
	for _, tbl := range es.tables {
		tbl.base().cascade(e)
	}
}

// undoDestroy reverses the most recent mark. The rows it hid were logged after it, so they are
// already back.
func (es *entityStore) undoDestroy(idx uint32) {
	es.destroyed = es.destroyed[:len(es.destroyed)-1]
	es.slots[idx].state = slotAlive
}

// children yields the live children of e in spawn order. Children spawned while the loop runs are
// not visited; destroying a child during it is safe.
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
// body spawns and destroys; the bounds checks cover a body that rolls a spawn back.
func (es *entityStore) walk(link, stop uint32, owned bool, yield func(Entity) bool) {
	for link != 0 && int(link) <= len(es.slots) {
		if slot := &es.slots[link-1]; slot.state == slotAlive && !yield(makeEntity(link-1, slot.gen)) {
			return
		}

		if link == stop || int(link) > len(es.slots) {
			return
		}

		if owned {
			link = es.slots[link-1].nextOwned
		} else {
			link = es.slots[link-1].nextSibling
		}
	}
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
			es.acc -= freeSlotTerm(idx, slot.gen)
		}

		if slot.state == slotAlive {
			es.acc += slot.term(idx)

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

// release frees a dying slot and takes it off the lists it is on.
func (es *entityStore) release(idx uint32, report bool) {
	slot := &es.slots[idx]

	if !slot.fresh {
		// A slot's term does not change between its spawn and now: owner, parent and seq are fixed.
		slot.state = slotAlive
		es.acc -= slot.term(idx)

		if report {
			es.destroyedOut = append(es.destroyedOut, makeEntity(idx, slot.gen))
		}
	}

	// A parent that is not alive is being released too, with all its children: its list is not
	// worth keeping straight, and it may already have been reset.
	es.unlink(idx, slot.parent != 0 && es.slots[slot.parent-1].state == slotAlive)

	gen := slot.gen
	*slot = entitySlot{gen: gen, state: slotRetired}

	// At the last generation the next would wrap to a value an old Entity could still hold, so
	// the slot is retired instead.
	if gen != math.MaxUint32 {
		slot.gen++
		slot.state = slotFree
		es.acc += freeTerm(len(es.free), idx)
		es.free = append(es.free, idx)
	}

	es.acc += slot.term(idx)
}

// commitReset empties the store: no slots, no free list, spawn numbering back at the start. The
// next entity spawned gets the ID the first entity of a new shard gets. With report set it lists
// every entity that was alive when the tick started as destroyed.
func (es *entityStore) commitReset(report bool) {
	if report {
		es.spawnedOut = es.spawnedOut[:0]
		es.destroyedOut = es.destroyedOut[:0]

		for idx := range es.slots {
			if slot := &es.slots[idx]; !slot.fresh && (slot.state == slotAlive || slot.state == slotDying) {
				es.destroyedOut = append(es.destroyedOut, makeEntity(uint32(idx), slot.gen))
			}
		}
	}

	es.clear()
}

// clear empties the store.
func (es *entityStore) clear() {
	clear(es.slots)
	es.slots = es.slots[:0]
	es.free = es.free[:0]
	es.seq = 0
	es.acc = 0
	es.clearOwners()
	es.endTick()
}

func (es *entityStore) clearOwners() {
	//cardinal:allow maprange every list is zeroed before it is pooled, so the pool's order carries no state
	for _, list := range es.owners {
		*list = ownedList{}
		es.ownerPool = append(es.ownerPool, list)
	}

	clear(es.owners)
}

// abort puts the store back as it was when the tick started.
func (es *entityStore) abort() {
	for _, idx := range es.destroyed {
		if int(idx) < es.slots0 {
			es.slots[idx].state = slotAlive
		}
	}

	// Newest first, so each is the last on its lists when it is taken off them.
	for _, idx := range slices.Backward(es.spawned) {
		es.unlink(idx, true)

		if int(idx) < es.slots0 {
			es.slots[idx] = entitySlot{gen: es.slots[idx].gen}
		}
	}

	clear(es.slots[es.slots0:])
	es.slots = es.slots[:es.slots0]
	es.seq = es.seq0
	es.endTick()
}

func (es *entityStore) endTick() {
	es.spawned = es.spawned[:0]
	es.destroyed = es.destroyed[:0]
	es.freeTop = len(es.free)
	es.slots0 = len(es.slots)
	es.seq0 = es.seq
}

// rebuildOwners rebuilds the owner index from the slots' owner links, after a restore.
func (es *entityStore) rebuildOwners() {
	es.clearOwners()

	for i := range es.slots {
		slot := &es.slots[i]
		if slot.state != slotAlive || slot.owner == "" || (slot.prevOwned != 0 && slot.nextOwned != 0) {
			continue
		}

		list := es.owners[slot.owner]
		if list == nil {
			list = es.newOwnedList()
			es.owners[slot.owner] = list
		}

		self := uint32(i) + 1

		if slot.prevOwned == 0 {
			list.head = self
		}

		if slot.nextOwned == 0 {
			list.tail = self
		}
	}
}

// digest returns the entity store's part of the shard digest.
func (es *entityStore) digest() uint64 {
	h := fold(es.acc^fold(uint64(len(es.slots))^hashK0, hashK1), fold(uint64(len(es.free))^hashK2, hashK3))
	return mix(h, es.seq)
}

// scratchAcc recomputes acc from the slots and the free list.
func (es *entityStore) scratchAcc() uint64 {
	var acc uint64

	for i := range es.slots {
		acc += es.slots[i].term(uint32(i))
	}

	for pos, idx := range es.free {
		acc += freeTerm(pos, idx)
	}

	return acc
}

// term is the slot's contribution to the entity digest: everything about it that is state.
func (s *entitySlot) term(idx uint32) uint64 {
	// One word at a time, with a multiply between: two inputs XORed together before the first
	// multiply would let them trade bits without the hash noticing.
	h := mix(mix(hashK2, uint64(idx)), uint64(s.gen)<<8|uint64(s.state))
	h = mix(mix(h, uint64(s.parent)), s.seq)

	return fold(hashString(h, string(s.owner)), hashK3)
}

// freeSlotTerm is the term of a free slot.
func freeSlotTerm(idx, gen uint32) uint64 {
	slot := entitySlot{gen: gen}
	return slot.term(idx)
}

// freeTerm is one free-list entry's contribution to the entity digest, tagged with its position.
func freeTerm(pos int, idx uint32) uint64 {
	//nolint:gosec // G115: pos is a non-negative index.
	return fold(fold(uint64(pos)^hashK3, hashK0)^uint64(idx), hashK1)
}

// load replaces the entity store with the source's. It checks that the slots and the free list
// agree (the free list holds exactly the slots that are neither alive nor retired, each once) and
// that the parent links describe a forest a shard could have built: every parent is alive, was
// spawned before its child and has the same owner, and no two entities share a spawn number.
func (es *entityStore) load(src StateSource) error {
	n := src.EntitySlots()
	if n < 0 {
		return fmt.Errorf("%w: %d entity slots", ErrInvalidState, n)
	}

	es.slots = slices.Grow(es.slots[:0], n)[:n]
	es.clearOwners()

	order := make([]uint32, 0, n)
	freeSlots := 0

	for i := range n {
		in := src.EntitySlot(i)
		slot := entitySlot{gen: in.Generation}

		switch {
		case in.Generation == 0 || (in.Alive && in.Retired):
			return fmt.Errorf("%w: entity slot %d is malformed", ErrInvalidState, i)
		case in.Alive:
			slot.state, slot.owner, slot.seq = slotAlive, in.Owner, in.Seq

			order = append(order, uint32(i))
		case in.Owner != "" || !in.Parent.IsZero() || in.Seq != 0:
			return fmt.Errorf("%w: entity slot %d holds no entity but has an owner, a parent or a spawn number",
				ErrInvalidState, i)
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
	if err := es.loadLinks(src, order); err != nil {
		return err
	}

	es.acc = es.scratchAcc()
	es.endTick()

	return nil
}

func (es *entityStore) loadFree(free []uint32, freeSlots int) error {
	es.free = append(es.free[:0], free...)
	if len(es.free) != freeSlots {
		return fmt.Errorf("%w: free list has %d entries for %d free slots", ErrInvalidState, len(es.free), freeSlots)
	}

	// With the counts equal, every entry naming a distinct free slot means every free slot is named.
	for _, idx := range es.free {
		if int(idx) >= len(es.slots) || es.slots[idx].state != slotFree || es.slots[idx].fresh {
			return fmt.Errorf("%w: free list entry %d is not a free slot, or is repeated", ErrInvalidState, idx)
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
		switch sa, sb := es.slots[a].seq, es.slots[b].seq; {
		case sa < sb:
			return -1
		case sa > sb:
			return 1
		default:
			return 0
		}
	})

	var last uint64

	for _, idx := range order {
		slot := &es.slots[idx]
		if slot.seq <= last || slot.seq > es.seq {
			return fmt.Errorf("%w: entity slot %d has spawn number %d, which is zero, repeated or not yet issued",
				ErrInvalidState, idx, slot.seq)
		}

		last = slot.seq

		var link uint32

		if parent := src.EntitySlot(int(idx)).Parent; !parent.IsZero() {
			// A parent spawned first is already linked, and cannot be its own descendant.
			if !es.alive(parent) || es.slots[parent.Index()].seq >= slot.seq ||
				es.slots[parent.Index()].owner != slot.owner {
				return fmt.Errorf("%w: entity slot %d names %s as its parent, which is not alive, "+
					"was spawned after it or has another owner", ErrInvalidState, idx, parent)
			}

			link = parent.Index() + 1
		}

		es.link(idx, link)
	}

	return nil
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
// in Shard.DroppedWrites.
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
// number of children e has, whatever the size of the shard. Destroying children during the loop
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
	field.Set(reflect.ValueOf(Entities{store: b.shard.ents}))

	return nil
}
