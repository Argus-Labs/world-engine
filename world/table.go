package world

import (
	"bytes"
	"iter"
	"unsafe"
)

const (
	pageShift = 6
	pageSize  = 1 << pageShift // rows per page: row pointers stay valid while the table grows
	pageMask  = pageSize - 1
)

// Per-row flags. All of them are zero between ticks.
const (
	rowTomb    uint8 = 1 << iota // deleted this tick: absent to reads, removed at commit
	rowTouched                   // written this tick
	rowListed                    // deleted at some point this tick: has its entry in tombs
)

// Table is a store of one row type keyed by [Entity], a paged dense sparse set. Rows live in a
// dense array in insertion order, which is the order All visits them in. Create one with
// [NewTable] inside a [Factory].
//
// Reads work at any time. Writes (Set, Update, Mut, Delete) work only inside a tick, a
// [World.Do] or a restore hook, and panic elsewhere. A row whose entity is destroyed is gone at
// once; a write for an entity that is not alive is dropped and counted in [World.DroppedWrites].
//
// A Private table is never diffed. A Public or Owner table reports what changed each tick in the
// [ChangeSet] for replication: rows written through Set, Update or Mut are reported as updated;
// when the row type holds a slice or a map ([SchemaEntry.HasRefFields]) every row is instead
// compared by its encoding at every commit, so that a write through an aliased slice or map, such
// as `p, _ := t.Get(e); p.Items[0] = x`, still reaches clients.
type Table[T any] struct {
	t *table[T]
}

// NewTable registers a table of T under the wire name name. It takes Private (the default),
// Public or Owner.
func NewTable[T any](reg *Registry, name string, opts ...Option) Table[T] {
	entry := register[T](reg, name, KindTable, opts)
	w := reg.w
	t := &table[T]{
		w:          w,
		entry:      entry,
		replicated: entry.Visibility != Private,
	}
	t.compare = t.replicated && entry.HasRefFields
	t.trackWrites = t.replicated && !t.compare

	if w.byName[name] == entry {
		w.tables = append(w.tables, t)
		w.ents.tables = append(w.ents.tables, t)
	}

	return Table[T]{t: t}
}

// Get returns a copy of e's row and whether e has one. A row type that holds a slice or a map
// shares that storage with the row.
func (tb Table[T]) Get(e Entity) (T, bool) {
	t := tb.t

	d := t.find(e)
	if d < 0 {
		var zero T
		return zero, false
	}

	return *t.ptr(d), true
}

// Has reports whether e has a row.
func (tb Table[T]) Has(e Entity) bool {
	return tb.t.find(e) >= 0
}

// Set inserts or replaces e's row.
func (tb Table[T]) Set(e Entity, v T) {
	t := tb.t
	t.w.checkWritable("Table.Set")

	if d, ok := t.slot(e); ok {
		if t.flags[d]&rowTomb != 0 {
			if !t.w.ents.alive(e) {
				t.w.droppedWrites++
				return
			}

			t.flags[d] &^= rowTomb
			t.live++
		}

		t.touch(d)
		*t.ptr(d) = v

		return
	}

	if !t.w.ents.alive(e) {
		t.w.droppedWrites++
		return
	}

	*t.ptr(t.appendSlot(e)) = v
}

// Update calls fn with a pointer to e's row and reports whether e has one. The pointer must not be
// kept past fn.
func (tb Table[T]) Update(e Entity, fn func(row *T)) bool {
	p := tb.Mut(e)
	if p == nil {
		return false
	}

	fn(p)

	return true
}

// Mut returns a pointer to e's row for writing, or nil when e has no row. The pointer is valid
// until the tick, Do or restore hook it was taken in ends: the commit moves rows.
func (tb Table[T]) Mut(e Entity) *T {
	t := tb.t
	t.w.checkWritable("Table.Mut")

	d := t.find(e)
	if d < 0 {
		return nil
	}

	t.touch(d)

	return t.ptr(d)
}

// Delete removes e's row, if it has one. It is gone to reads at once, and yielded by Removed for
// the rest of the tick.
func (tb Table[T]) Delete(e Entity) {
	t := tb.t
	t.w.checkWritable("Table.Delete")
	t.cascade(e)
}

// Len returns the number of rows.
func (tb Table[T]) Len() int {
	return tb.t.live
}

// All yields every row in dense order. Rows deleted during the loop are skipped once deleted; rows
// inserted during it are not visited.
func (tb Table[T]) All() iter.Seq2[Entity, T] {
	t := tb.t

	return func(yield func(Entity, T) bool) {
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

// Of yields the rows of parent's live children, in the order the children were spawned. It costs
// time in their number and none in the table's size.
func (tb Table[T]) Of(parent Entity) iter.Seq2[Entity, T] {
	t := tb.t

	return func(yield func(Entity, T) bool) {
		for child := range t.w.ents.children(parent) {
			if d := t.find(child); d >= 0 && !yield(child, *t.ptr(d)) {
				return
			}
		}
	}
}

// FirstOwnedBy returns the row of the first entity owner owns, in spawn order, that has one.
func (tb Table[T]) FirstOwnedBy(owner Identity) (Entity, T, bool) {
	t := tb.t

	for e := range t.w.ents.ownedBy(owner) {
		if d := t.find(e); d >= 0 {
			return e, *t.ptr(d), true
		}
	}

	var zero T

	return 0, zero, false
}

// Removed yields the rows deleted so far this tick and still deleted, destroyed entities' rows
// included, in the order they were first deleted, each with the value it held when deleted.
func (tb Table[T]) Removed() iter.Seq2[Entity, T] {
	t := tb.t

	return func(yield func(Entity, T) bool) {
		n := len(t.tombs)
		for i := 0; i < n && i < len(t.tombs); i++ {
			e := t.tombs[i]

			d, ok := t.slot(e)
			if !ok || t.flags[d]&rowTomb == 0 {
				continue // set again since
			}

			if !yield(e, *t.ptr(d)) {
				return
			}
		}
	}
}

// table stores the rows of one type.
type table[T any] struct {
	w     *World
	entry *SchemaEntry
	// replicated is set for a Public or Owner table, compare for one compared by encoding, and
	// trackWrites for one that reports the rows written.
	replicated, compare, trackWrites bool

	pages       []*[pageSize]T
	dense       []Entity
	flags       []uint8
	slotToDense []int32 // by entity index; -1 when the entity has no row

	tombs   []Entity // rows deleted this tick, each once, in the order they were first deleted
	marks   []int32  // rows whose flags were set this tick
	touched []int32  // rows that existed when the tick started and were written, for trackWrites
	// last holds each row's encoding as of the last commit, for compare.
	last    [][]byte
	scratch []byte
	len0    int // len(dense) when the tick started
	live    int // rows that are not deleted
	dirty   bool

	inserted []Row
	updated  []Row
	deleted  []Entity
}

func (t *table[T]) entryOf() *SchemaEntry { return t.entry }

func (t *table[T]) ptr(d int32) *T {
	return &t.pages[d>>pageShift][d&pageMask]
}

// slot returns the dense index of e's row, deleted or not.
func (t *table[T]) slot(e Entity) (int32, bool) {
	idx := e.Index()
	if int(idx) >= len(t.slotToDense) {
		return -1, false
	}

	d := t.slotToDense[idx]

	return d, d >= 0 && t.dense[d] == e
}

// find returns the dense index of e's row, or -1 when e has no row a read may see.
func (t *table[T]) find(e Entity) int32 {
	d, ok := t.slot(e)
	if !ok || t.flags[d]&rowTomb != 0 {
		return -1
	}

	return d
}

func (t *table[T]) setFlag(d int32, f uint8) {
	if t.flags[d] == 0 {
		t.marks = append(t.marks, d)
	}

	t.flags[d] |= f
	t.dirty = true
}

// touch notes a write to the row at d.
func (t *table[T]) touch(d int32) {
	if t.trackWrites && t.flags[d]&rowTouched == 0 {
		t.setFlag(d, rowTouched)

		if int(d) < t.len0 {
			t.touched = append(t.touched, d)
		}
	}
}

// cascade hides e's row, if it has one.
func (t *table[T]) cascade(e Entity) {
	d := t.find(e)
	if d < 0 {
		return
	}

	if t.flags[d]&rowListed == 0 {
		t.tombs = append(t.tombs, e)
	}

	t.setFlag(d, rowTomb|rowListed)
	t.live--
}

// appendSlot appends a zero row for e and returns its index.
func (t *table[T]) appendSlot(e Entity) int32 {
	d := len(t.dense)
	if d>>pageShift == len(t.pages) {
		t.pages = append(t.pages, new([pageSize]T))
	}

	if need := int(e.Index()) + 1; need > len(t.slotToDense) {
		grown := make([]int32, max(need, 2*len(t.slotToDense), pageSize))
		for i := copy(grown, t.slotToDense); i < len(grown); i++ {
			grown[i] = -1
		}

		t.slotToDense = grown
	}

	t.dense = append(t.dense, e)
	t.flags = append(t.flags, 0)

	if t.compare {
		t.last = append(t.last, nil)
	}

	t.slotToDense[e.Index()] = int32(d) //nolint:gosec // G115: a table holds fewer than 2^31 rows.
	t.live++
	t.dirty = true

	return int32(d) //nolint:gosec // G115: a table holds fewer than 2^31 rows.
}

// commit ends the tick for this table: it settles what changed and removes the deleted rows. With
// report set, a replicated table lists what changed for change.
func (t *table[T]) commit(report bool) {
	t.inserted = t.inserted[:0]
	t.updated = t.updated[:0]
	t.deleted = t.deleted[:0]
	report = report && t.replicated

	if t.compare {
		t.compareRows(report)
	} else if report {
		t.reportTouched()
	}

	t.touched = t.touched[:0]

	if !t.dirty {
		// Nothing moves: a compared table's updates already know where they are.
		t.resolvePtrs(t.updated)
		return
	}

	if report {
		t.reportInserted()
		t.reportDeleted()
	}

	for _, d := range t.marks {
		t.flags[d] &= rowTomb
	}

	t.marks = t.marks[:0]

	t.compact()

	if report {
		t.resolvePtrs(t.inserted)
		t.resolvePtrs(t.updated)
	}

	t.tombs = t.tombs[:0]
	t.len0 = len(t.dense)
	t.dirty = false
}

// compareRows encodes every row and compares it with its encoding as of the last commit. A row
// that existed then and encodes differently now is updated.
func (t *table[T]) compareRows(report bool) {
	for d := range t.dense {
		if t.flags[d]&rowTomb != 0 {
			continue
		}

		t.scratch = encode(t.entry, t.scratch[:0], t.ptr(int32(d)))
		if d < t.len0 && bytes.Equal(t.scratch, t.last[d]) {
			continue
		}

		t.last[d] = append(t.last[d][:0], t.scratch...)

		if report && d < t.len0 {
			t.updated = append(t.updated, Row{Entity: t.dense[d]})
		}
	}
}

func (t *table[T]) reportTouched() {
	for _, d := range t.touched {
		if t.flags[d]&rowTomb == 0 {
			t.updated = append(t.updated, Row{Entity: t.dense[d]})
		}
	}
}

func (t *table[T]) reportInserted() {
	for d := t.len0; d < len(t.dense); d++ {
		if t.flags[d]&rowTomb == 0 {
			t.inserted = append(t.inserted, Row{Entity: t.dense[d]})
		}
	}
}

// reportDeleted lists the rows that existed when the tick started and are deleted now.
func (t *table[T]) reportDeleted() {
	for _, e := range t.tombs {
		if d, ok := t.slot(e); ok && int(d) < t.len0 && t.flags[d]&rowTomb != 0 {
			t.deleted = append(t.deleted, e)
		}
	}
}

// compact removes the deleted rows by swap-remove, in the order they were first deleted.
func (t *table[T]) compact() {
	var zero T

	for _, e := range t.tombs {
		d, ok := t.slot(e)
		if !ok || t.flags[d]&rowTomb == 0 {
			continue // set again after the delete
		}

		last := int32(len(t.dense) - 1) //nolint:gosec // G115: a table holds fewer than 2^31 rows.
		if d != last {
			moved := t.dense[last]
			*t.ptr(d) = *t.ptr(last)
			t.dense[d] = moved
			t.flags[d] = t.flags[last]
			t.slotToDense[moved.Index()] = d

			if t.compare {
				t.last[d], t.last[last] = t.last[last], t.last[d]
			}
		}

		*t.ptr(last) = zero
		t.slotToDense[e.Index()] = -1
		t.dense = t.dense[:last]
		t.flags = t.flags[:last]

		if t.compare {
			t.last = t.last[:last]
		}
	}
}

// resolvePtrs fills in row pointers once compaction has settled where rows live.
func (t *table[T]) resolvePtrs(rows []Row) {
	for i := range rows {
		rows[i].Ptr = unsafe.Pointer(t.ptr(t.slotToDense[rows[i].Entity.Index()]))
	}
}

// commitReset ends a tick that reset the run: every row goes. With report set, a replicated table
// lists the rows that existed when the tick started as deleted.
func (t *table[T]) commitReset(report bool) {
	t.inserted = t.inserted[:0]
	t.updated = t.updated[:0]
	t.deleted = t.deleted[:0]

	if report && t.replicated {
		t.deleted = append(t.deleted, t.dense[:t.len0]...)
	}

	t.clearRows()
}

// change returns the table's entry in the ChangeSet, and whether it has anything to report.
func (t *table[T]) change() (TableChange, bool) {
	if len(t.inserted) == 0 && len(t.updated) == 0 && len(t.deleted) == 0 {
		return TableChange{}, false
	}

	return TableChange{
		Name:       t.entry.Name,
		Visibility: t.entry.Visibility,
		Entry:      t.entry,
		Inserted:   t.inserted,
		Updated:    t.updated,
		Deleted:    t.deleted,
	}, true
}

// clearRows empties the table.
func (t *table[T]) clearRows() {
	var zero T

	for d, e := range t.dense {
		*t.ptr(int32(d)) = zero
		t.slotToDense[e.Index()] = -1
	}

	clear(t.last)
	t.dense = t.dense[:0]
	t.flags = t.flags[:0]
	t.last = t.last[:0]
	t.tombs = t.tombs[:0]
	t.marks = t.marks[:0]
	t.touched = t.touched[:0]
	t.len0, t.live = 0, 0
	t.dirty = false
}

func (t *table[T]) length() int { return len(t.dense) }

func (t *table[T]) row(i int) (Entity, unsafe.Pointer) {
	return t.dense[i], unsafe.Pointer(t.ptr(int32(i))) //nolint:gosec // G115: i is a dense index.
}

func (t *table[T]) lookup(e Entity) (unsafe.Pointer, bool) {
	d := t.find(e)
	if d < 0 {
		return nil, false
	}

	return unsafe.Pointer(t.ptr(d)), true
}

func (t *table[T]) hasRow(e Entity) bool {
	_, ok := t.slot(e)
	return ok
}

func (t *table[T]) appendRow(e Entity) unsafe.Pointer {
	return unsafe.Pointer(t.ptr(t.appendSlot(e)))
}

// settleLoad ends a Load: the loaded rows are the table's state as of the last commit. A compared
// table has no encodings yet; the commit after the restore hooks takes them, reporting nothing.
func (t *table[T]) settleLoad() {
	t.len0 = len(t.dense)
	t.dirty = false
}

// anyTable is a table whose row type the caller does not know.
type anyTable interface {
	tableHider
	entryOf() *SchemaEntry
	commit(report bool)
	commitReset(report bool)
	change() (TableChange, bool)
	length() int
	row(i int) (Entity, unsafe.Pointer)
	lookup(e Entity) (unsafe.Pointer, bool)
	clearRows()
	hasRow(e Entity) bool
	appendRow(e Entity) unsafe.Pointer
	settleLoad()
}
