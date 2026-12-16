package world

import "unsafe"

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
