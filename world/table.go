package world

import (
	"fmt"
	"iter"
	"reflect"
	"slices"
	"unsafe"
)

const (
	pageShift = 6
	pageSize  = 1 << pageShift // rows per page: pointers stay valid while the table grows
	pageMask  = pageSize - 1
)

// Per-row flags. All of them are zero between ticks.
const (
	rowTomb    uint8 = 1 << iota // deleted this tick: absent to reads, removed at commit
	rowTouched                   // written this tick: has a tick-start shadow, or is new
	rowSysMut                    // taken through Mut by the running command system
	rowUrgent                    // marked urgent this tick
	rowListed                    // deleted at some point this tick: has its entry in tombs
)

// Row is one row of a table: its entity and a pointer to its value, whose type is the table's
// SchemaEntry.Type. The pointer is for reading only.
type Row struct {
	Entity Entity
	Ptr    unsafe.Pointer
}

// tableBase is the part of a table that does not depend on the row type.
//
// Rows live in a dense array in insertion order. A row's dense index does not change during a
// tick: Delete only flags the row, and rows are compacted by swap-remove when the tick commits.
// The dense order is state, because it is the order All visits rows in.
type tableBase struct {
	entry *SchemaEntry
	index uint16
	plan  *typePlan
	tx    *txState
	ents  *entityStore
	seed  uint64

	dense       []Entity
	flags       []uint8
	rowHash     []uint64 // each row's value hash as of the last commit
	slotToDense []int32  // by entity index; -1 when the entity has no row
	pagePtrs    []unsafe.Pointer

	held       []int32 // dense indexes taken through Mut by this command system
	contiguous bool    // held is a single run in dense order
	vacant     []int32 // held slots freed by rollback, highest index first

	tombs  []Entity // rows deleted this tick, each once, in the order they were first deleted
	urgent []int32  // rows marked urgent this tick
	len0   int      // len(dense) when the tick started
	live   int      // rows that are not deleted
	live0  int
	acc    uint64 // digest accumulator: the sum of every row's term
	dirty  bool   // something was written this tick

	inserted  []Row
	updated   []Row
	deleted   []Entity
	urgentOut []Entity
}

// find returns the dense index of e's row, or -1 when e has no row a read may see.
func (t *tableBase) find(e Entity) int32 {
	idx := e.Index()
	if int(idx) >= len(t.slotToDense) {
		return -1
	}

	d := t.slotToDense[idx]
	if d < 0 || t.dense[d] != e || t.flags[d]&rowTomb != 0 {
		return -1
	}

	return d
}

// rowPtr returns a pointer to the row at dense index d.
func (t *tableBase) rowPtr(d int) unsafe.Pointer {
	return unsafe.Add(t.pagePtrs[d>>pageShift], uintptr(d&pageMask)*t.plan.size)
}

func (t *tableBase) growSlots(idx uint32) {
	need := int(idx) + 1
	if need <= len(t.slotToDense) {
		return
	}

	grown := make([]int32, max(need, len(t.slotToDense)*2, pageSize))
	n := copy(grown, t.slotToDense)

	for i := n; i < len(grown); i++ {
		grown[i] = -1
	}

	t.slotToDense = grown
}

// tombstone hides the row at d. A row deleted, set again and deleted again keeps the place in
// tombs its first delete gave it, so tombs lists each deleted row once.
func (t *tableBase) tombstone(d int32, e Entity) {
	f := t.flags[d]
	kind := undoRetomb

	if f&rowListed == 0 {
		t.tombs = append(t.tombs, e)
		kind = undoTombstone
	}

	t.flags[d] = f | rowTomb | rowListed
	t.live--
	t.dirty = true

	if t.tx.inSavepoint {
		t.tx.logUndo(kind, t.index, uint32(d)) //nolint:gosec // G115: d is a dense index.
	}
}

// cascade hides e's row, if it has one, because e was destroyed.
func (t *tableBase) cascade(e Entity) {
	if d := t.find(e); d >= 0 {
		t.tombstone(d, e)
	}
}

// markUrgent records that e's row must not wait for the table's SyncEvery interval.
func (t *tableBase) markUrgent(e Entity) {
	d := t.find(e)
	if d < 0 || t.flags[d]&rowUrgent != 0 {
		return
	}

	t.flags[d] |= rowUrgent
	t.urgent = append(t.urgent, d)
	t.dirty = true

	if t.tx.inSavepoint {
		t.tx.logUndo(undoUrgent, t.index, uint32(d))
	}
}

func (t *tableBase) clearSysMut() {
	for _, d := range t.held {
		t.flags[d] &^= rowSysMut
	}

	t.held = t.held[:0]
	t.vacant = t.vacant[:0]
}

// scratchRow returns a pointer to a zero row that belongs to no table.
func (t *tableBase) scratchRow() unsafe.Pointer {
	return reflect.New(t.entry.Type).UnsafePointer()
}

// digest returns the table's part of the world digest.
func (t *tableBase) digest() uint64 {
	return fold(t.acc^fold(uint64(len(t.dense))^t.seed, hashK0), hashK3)
}

// scratchAcc recomputes the digest accumulator from the rows.
func (t *tableBase) scratchAcc() uint64 {
	var acc uint64

	for d, e := range t.dense {
		acc += rowTerm(rowKey(t.seed, d, e), t.plan.hash(hashK0, t.rowPtr(d)))
	}

	return acc
}

// rehash recomputes every row hash and the accumulator, after a Load.
func (t *tableBase) rehash() {
	t.acc = 0

	for d, e := range t.dense {
		h := t.plan.hash(hashK0, t.rowPtr(d))
		t.rowHash[d] = h
		t.acc += rowTerm(rowKey(t.seed, d, e), h)
	}
}

// reportDeleted lists the rows that existed when the tick started and are deleted now.
func (t *tableBase) reportDeleted() {
	for _, e := range t.tombs {
		d := t.slotToDense[e.Index()]
		if d >= 0 && int(d) < t.len0 && t.dense[d] == e && t.flags[d]&rowTomb != 0 {
			t.deleted = append(t.deleted, e)
		}
	}
}

// resolvePtrs fills in row pointers once compaction has settled where rows live.
func (t *tableBase) resolvePtrs(rows []Row) {
	for i := range rows {
		rows[i].Ptr = t.rowPtr(int(t.slotToDense[rows[i].Entity.Index()]))
	}
}

// change returns the table's entry in the ChangeSet, and whether it has anything to report.
func (t *tableBase) change() (TableChange, bool) {
	if len(t.inserted) == 0 && len(t.updated) == 0 && len(t.deleted) == 0 && len(t.urgentOut) == 0 {
		return TableChange{}, false
	}

	return TableChange{
		Name:       t.entry.Name,
		Visibility: t.entry.Visibility,
		Entry:      t.entry,
		Inserted:   t.inserted,
		Updated:    t.updated,
		Deleted:    t.deleted,
		Urgent:     t.urgentOut,
	}, true
}

// anyTable is a table whose row type the caller does not know.
type anyTable interface {
	base() *tableBase
	captureHeld()
	restoreHeld()
	undo(kind undoKind, d int32)
	dropImages()
	commit(report bool)
	// commitReset ends a tick that resets the run: the table is left empty.
	commitReset(report bool)
	abort()
	setAny(e Entity, v any) error
	checkpoint() tableCheckpoint
	clearRows()
	// appendRow appends a zero row for e and returns a pointer to it.
	appendRow(e Entity) unsafe.Pointer
	// appendCopy appends a row for e copied from src, which must point at a value of the row type.
	appendCopy(e Entity, src unsafe.Pointer)
}

// shadowRec is a row's value when the tick started.
type shadowRec[T any] struct {
	val   T
	dense int32
}

// table stores one component type.
type table[T any] struct {
	tableBase

	pages []*[pageSize]T
	// shadow holds the tick-start value of every row written this tick, in first-write order.
	shadow []shadowRec[T]
	// images holds row values saved for the open savepoint, newest last.
	images []T
}

func newTable[T any](entry *SchemaEntry, index int, plan *typePlan, tx *txState, ents *entityStore) *table[T] {
	return &table[T]{
		entry: entry,
		index: uint16(index), //nolint:gosec // G115: registration caps the table count.
		plan:  plan,
		tx:    tx,
		ents:  ents,
		seed:  nameSeed(entry.Name),
	}
}

func (t *table[T]) base() *tableBase { return &t.tableBase }

func (t *table[T]) ptr(d int32) *T {
	return &t.pages[d>>pageShift][d&pageMask]
}

func (t *table[T]) get(e Entity) (T, bool) {
	d := t.find(e)
	if d < 0 {
		var zero T
		return zero, false
	}

	return *t.ptr(d), true
}

func (t *table[T]) all() iter.Seq2[Entity, T] {
	return func(yield func(Entity, T) bool) {
		// Rows appended while the loop runs are not visited.
		n := len(t.dense)
		for d := 0; d < n && d < len(t.dense); d++ {
			if t.flags[d]&rowTomb != 0 {
				continue
			}

			if !yield(t.dense[d], *t.ptr(int32(d))) {
				return
			}
		}
	}
}

// of yields the rows held by parent's live children, in the order the children were spawned. It
// follows parent's list of children, so it costs time in their number and none in the table's
// size.
func (t *table[T]) of(parent Entity) iter.Seq2[Entity, T] {
	return func(yield func(Entity, T) bool) {
		es := t.ents
		if !es.alive(parent) {
			return
		}

		slot := &es.slots[parent.Index()]

		// As in entityStore.walk: the list is not unlinked during a tick, so stop stays on it.
		for link, stop := slot.firstChild, slot.lastChild; link != 0 && int(link) <= len(es.slots); {
			if child := &es.slots[link-1]; child.state == slotAlive {
				e := makeEntity(link-1, child.gen)
				if d := t.find(e); d >= 0 && !yield(e, *t.ptr(d)) {
					return
				}
			}

			if link == stop || int(link) > len(es.slots) {
				return
			}

			link = es.slots[link-1].nextSibling
		}
	}
}

// removed yields the rows deleted so far this tick and still deleted, in the order they were
// first deleted, each with the value it held when it was last deleted.
func (t *table[T]) removed() iter.Seq2[Entity, T] {
	return func(yield func(Entity, T) bool) {
		// Rows deleted while the loop runs are not visited.
		n := len(t.tombs)
		for i := 0; i < n && i < len(t.tombs); i++ {
			e := t.tombs[i]

			d := t.slotToDense[e.Index()]
			if d < 0 || t.dense[d] != e || t.flags[d]&rowTomb == 0 {
				continue // set again since
			}

			if !yield(e, *t.ptr(d)) {
				return
			}
		}
	}
}

// mut returns a pointer to e's row for writing, or nil when e has no row.
func (t *table[T]) mut(e Entity) *T {
	d := t.find(e)
	if d < 0 {
		return nil
	}

	p := t.ptr(d)
	if f := t.flags[d]; f&rowTouched == 0 || (f&rowSysMut == 0 && t.tx.track) {
		t.noteWrite(d, p, true)
	}

	return p
}

// update calls f with a pointer to e's row and reports whether e has one. The row is saved the
// way set saves it, not the way mut does: the pointer dies when f returns, so the savepoints of
// later commands need not save the row again, and a command loop pays one image per row it writes
// instead of one per row per command.
func (t *table[T]) update(e Entity, f func(*T)) bool {
	d := t.find(e)
	if d < 0 {
		return false
	}

	p := t.ptr(d)
	if fl := t.flags[d]; fl&rowTouched == 0 || (fl&rowSysMut == 0 && t.tx.inSavepoint) {
		t.noteWrite(d, p, false)
	}

	// Deferred, so that a panic the system recovers from does not leave Each refused.
	t.tx.updating++
	defer t.tx.endUpdate()

	f(p)

	return true
}

// noteWrite is called before the row at d is written. The first write of a tick copies the row
// into the shadow log. Inside a command the row's current value is saved for rollback, unless the
// savepoint already holds it. handOut says the caller is about to give out a pointer, which a
// command system may keep and write through in a later command.
func (t *table[T]) noteWrite(d int32, p *T, handOut bool) {
	f := t.flags[d]
	if f&rowTouched == 0 {
		t.shadow = append(t.shadow, shadowRec[T]{val: *p, dense: d})
		f |= rowTouched
		t.flags[d] = f
		t.dirty = true
	}

	tx := t.tx

	if f&rowSysMut != 0 {
		return
	}

	if tx.inSavepoint {
		t.pushImage(d, p)
	}

	if handOut && tx.track {
		if len(t.held) == 0 && len(t.vacant) == 0 {
			tx.sysMut = append(tx.sysMut, t.index)
		}

		t.hold(d)
	}
}

func (t *tableBase) hold(d int32) {
	if len(t.held) == 0 {
		t.contiguous = true
	} else if d != t.held[len(t.held)-1]+1 {
		t.contiguous = false
	}

	t.flags[d] |= rowSysMut
	t.held = append(t.held, d)
}

func (t *table[T]) pushImage(d int32, p *T) {
	if len(t.images) == 0 {
		t.tx.imaged = append(t.tx.imaged, t.index)
	}

	t.images = append(t.images, *p)
	t.tx.rowImages++
	t.tx.logUndo(undoImage, t.index, uint32(d)) //nolint:gosec // G115: d is a dense index.
}

// The images of rows held at command entry form the bottom of the stack.
// Their dense indexes are stable until commit, so the held list itself is
// their undo log. Only writes made inside the command need individual entries.
func (t *table[T]) captureHeld() {
	if len(t.held) == 0 {
		return
	}

	t.tx.imaged = append(t.tx.imaged, t.index)
	t.tx.rowImages += uint64(len(t.held))
	t.images = slices.Grow(t.images, len(t.held))[:len(t.held)]

	// A system walking a table in order can copy a page at a time. A
	// single row is cheaper to assign directly.
	if t.contiguous && len(t.held) > 1 {
		dst := t.images
		for d := int(t.held[0]); len(dst) != 0; {
			n := copy(dst, t.pages[d>>pageShift][d&pageMask:])
			dst = dst[n:]
			d += n
		}

		return
	}

	for i, d := range t.held {
		t.images[i] = *t.ptr(d)
	}
}

// After undoing the command's writes, the images left are exactly those
// taken at entry. Slots freed by undoInsert are tracked separately until
// another insert reuses their address.
func (t *table[T]) restoreHeld() {
	for i := range t.images {
		*t.ptr(t.held[i]) = t.images[i]
	}

	// Only pointers taken inside this command can refer to an undone insert.
	n := len(t.images)
	later := slices.DeleteFunc(t.held[n:], func(d int32) bool { return int(d) >= len(t.dense) })
	t.held = t.held[:n+len(later)]
}

func (t *table[T]) dropImages() {
	if t.plan.pointers {
		clear(t.images)
	}

	t.images = t.images[:0]
}

// set inserts or replaces e's row.
func (t *table[T]) set(e Entity, v T) {
	idx := e.Index()
	if int(idx) < len(t.slotToDense) {
		if d := t.slotToDense[idx]; d >= 0 && t.dense[d] == e {
			t.overwrite(d, e, v)
			return
		}
	}

	t.insert(e, v)
}

// overwrite replaces the row at d, which is e's and may be deleted.
func (t *table[T]) overwrite(d int32, e Entity, v T) {
	f := t.flags[d]
	if f&rowTomb != 0 {
		if !t.ents.alive(e) {
			t.tx.deadWrites++
			return
		}

		f &^= rowTomb
		t.flags[d] = f
		t.live++
		t.dirty = true

		if t.tx.inSavepoint {
			t.tx.logUndo(undoUntombstone, t.index, uint32(d)) //nolint:gosec // G115: d is a dense index.
		}
	}

	p := t.ptr(d)
	if f&rowTouched == 0 || (f&rowSysMut == 0 && t.tx.inSavepoint) {
		t.noteWrite(d, p, false)
	}

	*p = v
}

// insert appends a row for e, which has none.
func (t *table[T]) insert(e Entity, v T) {
	if !t.ents.alive(e) {
		t.tx.deadWrites++
		return
	}

	d := t.appendSlot(e)
	t.flags[d] = rowTouched

	// A pointer to an undone insert can still reach this address.
	if n := len(t.vacant); n > 0 && t.vacant[n-1] == d {
		t.vacant = t.vacant[:n-1]
		t.hold(d)
	}

	*t.ptr(d) = v
	t.dirty = true

	if t.tx.inSavepoint {
		t.tx.logUndo(undoInsert, t.index, uint32(d)) //nolint:gosec // G115: d is a dense index.
	}
}

// appendSlot appends a zero row for e to the dense arrays and returns its index.
func (t *table[T]) appendSlot(e Entity) int32 {
	d := len(t.dense)
	if d>>pageShift == len(t.pages) {
		page := new([pageSize]T)
		t.pages = append(t.pages, page)
		t.pagePtrs = append(t.pagePtrs, unsafe.Pointer(page))
	}

	t.growSlots(e.Index())
	t.dense = append(t.dense, e)
	t.flags = append(t.flags, 0)
	t.rowHash = append(t.rowHash, 0)
	t.slotToDense[e.Index()] = int32(d) //nolint:gosec // G115: a table holds fewer than 2^31 rows.
	t.live++

	return int32(d) //nolint:gosec // G115: a table holds fewer than 2^31 rows.
}

func (t *table[T]) del(e Entity) {
	if d := t.find(e); d >= 0 {
		t.tombstone(d, e)
	}
}

// undo reverses one logged write to this table.
func (t *table[T]) undo(kind undoKind, d int32) {
	switch kind {
	case undoImage:
		last := len(t.images) - 1
		*t.ptr(d) = t.images[last]
		t.images = t.images[:last]

		if t.plan.pointers {
			clear(t.images[last : last+1])
		}
	case undoInsert:
		// Inserts unwind in reverse dense order, so the first address
		// that can be reused is always on top of this stack.
		if t.flags[d]&rowSysMut != 0 {
			t.vacant = append(t.vacant, d)
		}

		t.truncate(int(d))
	case undoTombstone:
		t.flags[d] &^= rowTomb | rowListed
		t.tombs = t.tombs[:len(t.tombs)-1]
		t.live++
	case undoRetomb:
		t.flags[d] &^= rowTomb
		t.live++
	case undoUntombstone:
		t.flags[d] |= rowTomb
		t.live--
	case undoUrgent:
		t.flags[d] &^= rowUrgent
		t.urgent = t.urgent[:len(t.urgent)-1]
	case undoSpawn, undoDestroy:
	}
}

// truncate drops every row from dense index n on. They must all be rows nothing has hashed yet.
func (t *table[T]) truncate(n int) {
	var zero T

	for d := n; d < len(t.dense); d++ {
		*t.ptr(int32(d)) = zero //nolint:gosec // G115: d is a dense index.
		t.slotToDense[t.dense[d].Index()] = -1

		if t.flags[d]&rowTomb == 0 {
			t.live--
		}
	}

	t.dense = t.dense[:n]
	t.flags = t.flags[:n]
	t.rowHash = t.rowHash[:n]
}

// commit ends the tick for this table: it settles which rows changed, folds the changes into the
// digest, and removes the deleted rows. With report set it fills the lists change returns.
func (t *table[T]) commit(report bool) {
	if report {
		t.inserted = t.inserted[:0]
		t.updated = t.updated[:0]
		t.deleted = t.deleted[:0]
		t.urgentOut = t.urgentOut[:0]
	}

	if !t.dirty {
		return
	}

	t.commitNew(report)
	t.commitShadowed(report)

	for _, d := range t.urgent {
		f := t.flags[d]
		t.flags[d] = f &^ rowUrgent

		if report && f&rowTomb == 0 {
			t.urgentOut = append(t.urgentOut, t.dense[d])
		}
	}

	// Inserts and updates already know their addresses. Only swap-remove
	// can move them before the change set goes out.
	if len(t.tombs) > 0 {
		if report {
			t.reportDeleted()
		}

		t.compact()

		if report {
			t.resolvePtrs(t.inserted)
			t.resolvePtrs(t.updated)
		}
	}

	t.endTick()
}

// commitReset ends a tick that reset the run: every row goes. With report set, the rows that
// existed when the tick started are listed as deleted, whatever the tick did to them first, and
// nothing is listed as inserted or updated.
func (t *table[T]) commitReset(report bool) {
	if report {
		t.inserted = t.inserted[:0]
		t.updated = t.updated[:0]
		t.urgentOut = t.urgentOut[:0]
		t.deleted = append(t.deleted[:0], t.dense[:t.len0]...)
	}

	if t.plan.pointers {
		clear(t.shadow)
	}

	t.shadow = t.shadow[:0]
	t.clearRows()
}

// commitNew hashes the rows inserted this tick and adds them to the digest.
func (t *table[T]) commitNew(report bool) {
	for d := t.len0; d < len(t.dense); d++ {
		e := t.dense[d]
		ptr := unsafe.Pointer(t.ptr(int32(d))) //nolint:gosec // G115: d is a dense index.
		h := t.plan.hash(hashK0, ptr)
		t.rowHash[d] = h
		t.acc += rowTerm(rowKey(t.seed, d, e), h)
		t.flags[d] &= rowTomb

		if report && t.flags[d] == 0 {
			t.inserted = append(t.inserted, Row{Entity: e, Ptr: ptr})
		}
	}
}

// commitShadowed compares every row written this tick with its tick-start value. A row whose
// value is the same, bit for bit, did not change: it is not reported and its hash stands.
func (t *table[T]) commitShadowed(report bool) {
	for i := range t.shadow {
		rec := &t.shadow[i]
		d := rec.dense
		f := t.flags[d]
		t.flags[d] = f & rowTomb

		if f&rowTomb != 0 {
			continue
		}

		cur := t.ptr(d)
		if t.plan.equal(unsafe.Pointer(&rec.val), unsafe.Pointer(cur)) {
			continue
		}

		e := t.dense[d]
		key := rowKey(t.seed, int(d), e)
		h := t.plan.hash(hashK0, unsafe.Pointer(cur))
		t.acc += rowTerm(key, h) - rowTerm(key, t.rowHash[d])
		t.rowHash[d] = h

		if report {
			t.updated = append(t.updated, Row{Entity: e, Ptr: unsafe.Pointer(cur)})
		}
	}

	if t.plan.pointers {
		clear(t.shadow)
	}

	t.shadow = t.shadow[:0]
}

// compact removes the deleted rows by swap-remove, in the order they were first deleted.
func (t *table[T]) compact() {
	var zero T

	for _, e := range t.tombs {
		d := t.slotToDense[e.Index()]
		if d < 0 || t.dense[d] != e || t.flags[d]&rowTomb == 0 {
			continue // set again after the delete
		}

		last := len(t.dense) - 1
		t.acc -= rowTerm(rowKey(t.seed, int(d), e), t.rowHash[d])

		if int(d) != last {
			moved := t.dense[last]
			h := t.rowHash[last]
			t.acc += rowTerm(rowKey(t.seed, int(d), moved), h) - rowTerm(rowKey(t.seed, last, moved), h)
			*t.ptr(d) = *t.ptr(int32(last)) //nolint:gosec // G115: last is a dense index.
			t.dense[d] = moved
			t.flags[d] = t.flags[last]
			t.rowHash[d] = h
			t.slotToDense[moved.Index()] = d
		}

		*t.ptr(int32(last)) = zero //nolint:gosec // G115: last is a dense index.
		t.slotToDense[e.Index()] = -1
		t.dense = t.dense[:last]
		t.flags = t.flags[:last]
		t.rowHash = t.rowHash[:last]
	}
}

// abort puts the table back as it was when the tick started.
func (t *table[T]) abort() {
	if !t.dirty {
		return
	}

	for i := range t.shadow {
		rec := &t.shadow[i]
		*t.ptr(rec.dense) = rec.val
		t.flags[rec.dense] = 0
	}

	if t.plan.pointers {
		clear(t.shadow)
	}

	t.shadow = t.shadow[:0]
	t.truncate(t.len0)

	for _, e := range t.tombs {
		if d := t.slotToDense[e.Index()]; d >= 0 && t.dense[d] == e {
			t.flags[d] = 0
		}
	}

	for _, d := range t.urgent {
		if int(d) < len(t.flags) {
			t.flags[d] = 0
		}
	}

	t.dropImages()
	t.held = t.held[:0]
	t.vacant = t.vacant[:0]
	t.live = t.live0
	t.endTick()
}

func (t *table[T]) endTick() {
	t.tombs = t.tombs[:0]
	t.urgent = t.urgent[:0]
	t.len0 = len(t.dense)
	t.live0 = t.live
	t.dirty = false
}

func (t *table[T]) setAny(e Entity, v any) error {
	typed, ok := v.(T)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %T", ErrInvalidType, t.entry.Name, v)
	}

	t.set(e, typed)

	return nil
}

func (t *table[T]) clearRows() {
	t.truncate(0)
	t.live = 0
	t.acc = 0
	t.endTick()
}

func (t *table[T]) appendRow(e Entity) unsafe.Pointer {
	return unsafe.Pointer(t.ptr(t.appendSlot(e)))
}

func (t *table[T]) appendCopy(e Entity, src unsafe.Pointer) {
	*t.ptr(t.appendSlot(e)) = *(*T)(src)
}

// Read is read-only access to a component table.
type Read[T any] struct {
	tbl *table[T]
}

// Get returns e's row, or (zero, false) if e has none.
func (r Read[T]) Get(e Entity) (T, bool) {
	return r.tbl.get(e)
}

// Has reports whether e has a row in the table.
func (r Read[T]) Has(e Entity) bool {
	return r.tbl.find(e) >= 0
}

// All iterates every row in dense order: insertion order, except that when a tick commits each
// deleted row's place is taken by the table's last row. The order is the same in every run. Rows
// deleted during the loop are skipped; rows inserted during it are not visited.
func (r Read[T]) All() iter.Seq2[Entity, T] {
	return r.tbl.all()
}

// Len returns the number of rows in the table. It is O(1).
func (r Read[T]) Len() int {
	return r.tbl.live
}

// Of yields the rows held by the live children of parent, in the order the children were spawned:
// the DoTs on a monster, the items in a bag. It costs time in the number of children parent has,
// whatever the size of the table. Destroying a child or deleting its row during the loop is safe;
// children spawned during it are not visited.
func (r Read[T]) Of(parent Entity) iter.Seq2[Entity, T] {
	return r.tbl.of(parent)
}

// FirstOwnedBy returns the first live entity owned by id with a row in this
// table, the row, and whether one was found. Like [Entities.OwnedBy], it
// follows spawn order, includes children and only visits this owner's entities.
func (r Read[T]) FirstOwnedBy(id Identity) (Entity, T, bool) {
	for e := range r.tbl.ents.ownedBy(id) {
		if row, ok := r.Get(e); ok {
			return e, row, true
		}
	}

	var zero T

	return 0, zero, false
}

func (Read[T]) bindField(b *systemBinder, field reflect.Value) error {
	tbl, err := lookupTable[T](b.world)
	if err != nil {
		return err
	}

	b.access.addRead(tbl.entry)
	field.Set(reflect.ValueOf(Read[T]{tbl: tbl}))

	return nil
}

// Write is read-write access to a component table.
type Write[T any] struct {
	Read[T]
}

// Mut returns a pointer to e's row, valid until the system returns, or nil if e has no row.
// Calling Mut does not by itself mark the row changed: a row is reported in the tick's ChangeSet
// only if its value at commit differs from its value when the tick started.
//
// In a system that holds [Cmds], the savepoint of every command saves a copy of each row the
// system has taken through Mut so far, because the system may still write through the pointer.
// A command loop that takes Mut on a different row in each command therefore copies rows in
// proportion to the square of the number of commands. Use [Write.Update], or Get and Set, there.
func (w Write[T]) Mut(e Entity) *T {
	return w.tbl.mut(e)
}

// Update calls f with a pointer to e's row and reports whether e has a row; when it has none, f
// is not called. The pointer is good only until f returns: keep no copy of it.
//
// Inside a command, Update saves the row once for the command's savepoint, as Set does, and the
// savepoints of later commands do not save it again: in a command loop it costs what Get and Set
// cost, not what Mut costs. A rejected command undoes what f wrote, like any other write. Calling
// [Cmds.Each] from f panics.
func (w Write[T]) Update(e Entity, f func(row *T)) bool {
	return w.tbl.update(e, f)
}

// Set inserts or replaces e's row. If e is not alive, Set does nothing.
func (w Write[T]) Set(e Entity, v T) {
	w.tbl.set(e, v)
}

// Delete makes e's row absent to every later read, in this system and the ones after it. The row
// is physically removed when the tick commits, so deleting during All is safe.
func (w Write[T]) Delete(e Entity) {
	w.tbl.del(e)
}

// Urgent records that e's row must reach clients this tick even if the table is declared with
// SyncEvery. The mark lasts for the tick.
func (w Write[T]) Urgent(e Entity) {
	w.tbl.markUrgent(e)
}

func (Write[T]) bindField(b *systemBinder, field reflect.Value) error {
	tbl, err := lookupTable[T](b.world)
	if err != nil {
		return err
	}

	b.access.addWrite(tbl.entry)
	field.Set(reflect.ValueOf(Write[T]{Read[T]{tbl: tbl}}))

	return nil
}

// Removed reads the rows of a component table that were deleted earlier in the current tick, by
// Delete or because their entity was destroyed, by this system or one that ran before it. It is
// how a system reacts to a removal without the remover having to announce it: release what the
// row referred to, tell a client what ended.
type Removed[T any] struct {
	tbl *table[T]
}

// All yields each row deleted so far this tick with the value it last held, in the order the rows
// were first deleted. A row that was set again after its delete is not yielded. Rows deleted
// while the loop runs are not visited.
func (r Removed[T]) All() iter.Seq2[Entity, T] {
	return r.tbl.removed()
}

func (Removed[T]) bindField(b *systemBinder, field reflect.Value) error {
	tbl, err := lookupTable[T](b.world)
	if err != nil {
		return err
	}

	b.access.addRead(tbl.entry)
	field.Set(reflect.ValueOf(Removed[T]{tbl: tbl}))

	return nil
}

func lookupTable[T any](s *World) (*table[T], error) {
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
