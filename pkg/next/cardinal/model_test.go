package cardinal_test

import (
	"iter"
	"maps"
	"math"
	"slices"
	"strconv"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// This file holds the reference model the fuzzer checks the shard against. The model is the
// simplest thing that could be right: plain Go maps from entity to row, deep-copied when a tick
// starts and when a command's savepoint opens, and put back whole on a rejection or an abort.
// It knows nothing of pages, flags, shadows, undo logs or hashes.

// fzA is a plain-data component.
type fzA struct{ V int64 }

// fzB is a component that holds a string, a List and a float.
type fzB struct {
	Name  string
	Items cardinal.List[int32]
	F     float64
}

// fzState is a singleton the fuzz systems write.
type fzState struct {
	N   int64
	Log cardinal.List[int64]
}

// fzSigLog is a singleton the sink system overwrites with the signals it received this tick.
type fzSigLog struct {
	Seen cardinal.List[int64]
}

type fzSig struct{ V int64 }

type fzEv struct {
	V int64
	E cardinal.Entity
}

// Operation kinds. The expect kinds read state inside the tick and panic on a mismatch, so they
// check what a system sees mid-tick, not only what is left afterwards.
const (
	opSpawn uint8 = iota
	opDestroy
	opSetA
	opSetB
	opMutB
	opTakeA
	opWriteA
	opDeleteA
	opDeleteB
	opSignal
	opEmit
	opStateSet
	opStateTake
	opStateWrite
	opUrgentA
	opPanic
	// The Update kinds come last, so the kinds above keep their values and the fuzz corpus, which
	// fzKinds decodes, means what it meant before they existed.
	opUpdateA      // Update fzA: set V
	opUpdateB      // Update fzB: what opMutB does, through a pointer that dies with the callback
	opUpdateNested // Update fzA, and inside it Update fzB and fzA of the same entity again
)

const (
	opExpectA uint8 = iota + 100
	opExpectB
	opExpectAlive
	opExpectLen
	opExpectOrder
)

// fzOp is one operation, with every argument already concrete: the model predicts entity IDs, so
// an op can name an entity spawned earlier in the same tick.
type fzOp struct {
	Kind uint8
	P    uint8 // pointer slot, or 1 for "present" in an expectation
	E    cardinal.Entity
	V    int64
	W    int64
}

const (
	outcomeOK uint8 = iota
	outcomeReject
	outcomeError
	outcomePanic
	outcomes
)

const (
	fzPtrSlots = 4
	fzOwner    = cardinal.Identity("fuzz")
)

// fzCmd is handled by the first fuzz system, fzCmd2 by the second.
type fzCmd struct {
	Ops     cardinal.List[fzOp]
	Outcome uint8
}

type fzCmd2 struct {
	Ops     cardinal.List[fzOp]
	Outcome uint8
}

type fzPre struct {
	Ops      cardinal.List[fzOp]
	SkipEach bool
}

type fzPost struct {
	Ops cardinal.List[fzOp]
}

// fzUnknown is registered nowhere.
type fzUnknown struct{}

// bValue derives a fzB from one number, covering the cases a bitwise comparison must get right:
// negative zero, NaN, an empty list.
func bValue(v int64) fzB {
	b := fzB{Name: "n" + strconv.FormatInt(v%4, 10), F: float64(v % 3)}

	switch {
	case v%7 == 0:
		b.F = math.Copysign(0, -1)
	case v%11 == 0:
		b.F = math.NaN()
	}

	for i := range v % 5 {
		b.Items.Append(int32(v + i))
	}

	return b
}

// mB is the model's copy of a fzB: a plain slice instead of a List.
type mB struct {
	name  string
	items []int32
	f     float64
}

func modelB(b fzB) mB {
	return mB{name: b.Name, items: slices.Collect(b.Items.Values()), f: b.F}
}

func (b mB) equal(o mB) bool {
	return b.name == o.name && slices.Equal(b.items, o.items) && math.Float64bits(b.f) == math.Float64bits(o.f)
}

func cloneB(b mB) mB {
	b.items = slices.Clone(b.items)
	return b
}

// mRow is a fzA row with the incarnation it was inserted as: a pointer taken from Mut is good
// only for the incarnation it was taken from.
type mRow struct {
	v   int64
	inc uint64
}

// equalRow compares what a reader sees of two rows.
func equalRow(a, b mRow) bool { return a.v == b.v }

// cloneRow copies a row, which holds no references.
func cloneRow(r mRow) mRow { return r }

// mTable is the model of one component table.
type mTable[V any] struct {
	rows map[cardinal.Entity]V
	// copyRow deep-copies one row.
	copyRow func(V) V
	// order is the order All visits rows in. A row deleted this tick keeps its place until the
	// tick ends, so setting it again puts it back where it was.
	order []cardinal.Entity
	// tombs lists this tick's deletes, in order.
	tombs []cardinal.Entity
}

func newMTable[V any](copyRow func(V) V) mTable[V] {
	return mTable[V]{rows: map[cardinal.Entity]V{}, copyRow: copyRow}
}

func (t *mTable[V]) clone() mTable[V] {
	c := mTable[V]{
		rows:    make(map[cardinal.Entity]V, len(t.rows)),
		copyRow: t.copyRow,
		order:   slices.Clone(t.order),
		tombs:   slices.Clone(t.tombs),
	}

	for e, row := range t.rows {
		c.rows[e] = t.copyRow(row)
	}

	return c
}

func (t *mTable[V]) set(e cardinal.Entity, v V) {
	if _, ok := t.rows[e]; !ok && !slices.Contains(t.order, e) {
		t.order = append(t.order, e)
	}

	t.rows[e] = v
}

func (t *mTable[V]) del(e cardinal.Entity) {
	if _, ok := t.rows[e]; ok {
		delete(t.rows, e)
		t.tombs = append(t.tombs, e)
	}
}

// commit removes the rows that are still deleted, in the order they were deleted: each one's
// place is taken by the last row.
func (t *mTable[V]) commit() {
	for _, e := range t.tombs {
		if _, back := t.rows[e]; back {
			continue
		}

		at := slices.Index(t.order, e)
		if at < 0 {
			continue
		}

		last := len(t.order) - 1
		t.order[at] = t.order[last]
		t.order = t.order[:last]
	}

	t.tombs = nil
}

// visible returns the entities All visits, in order.
func (t *mTable[V]) visible() iter.Seq[cardinal.Entity] {
	return func(yield func(cardinal.Entity) bool) {
		for _, e := range t.order {
			if _, ok := t.rows[e]; ok && !yield(e) {
				return
			}
		}
	}
}

// orderHash folds a sequence of entities into one number that depends on their order.
func orderHash(entities iter.Seq[cardinal.Entity]) int64 {
	h := uint64(14695981039346656037)
	for e := range entities {
		h = (h ^ uint64(e)) * 1099511628211
	}

	return int64(h)
}

type mSlot struct {
	gen   uint32
	alive bool
	dying bool
	owner cardinal.Identity
}

type mPtr struct {
	e   cardinal.Entity
	inc uint64
	ok  bool
}

// fzModel is the reference state.
type fzModel struct {
	slots   []mSlot
	free    []uint32
	freeTop int
	dying   []uint32

	a      mTable[mRow]
	b      mTable[mB]
	urgent map[cardinal.Entity]bool

	stateN   int64
	stateLog []int64
	sigLog   []int64

	sigs []int64
	evs  []fzEv

	// nextInc is not part of the state: it only ever grows, across rollbacks too.
	nextInc *uint64
}

func newModel() *fzModel {
	return &fzModel{
		a:       newMTable(cloneRow),
		b:       newMTable(cloneB),
		urgent:  map[cardinal.Entity]bool{},
		nextInc: new(uint64),
	}
}

// clone deep-copies the model.
func (m *fzModel) clone() *fzModel {
	c := *m
	c.slots = slices.Clone(m.slots)
	c.free = slices.Clone(m.free)
	c.dying = slices.Clone(m.dying)
	c.a = m.a.clone()
	c.b = m.b.clone()
	c.urgent = maps.Clone(m.urgent)
	c.stateLog = slices.Clone(m.stateLog)
	c.sigLog = slices.Clone(m.sigLog)
	c.sigs = slices.Clone(m.sigs)
	c.evs = slices.Clone(m.evs)

	return &c
}

func (m *fzModel) alive(e cardinal.Entity) bool {
	idx := int(e.Index())
	return idx < len(m.slots) && m.slots[idx].gen == e.Generation() && m.slots[idx].alive && !m.slots[idx].dying
}

// spawn takes the most recently freed slot, or a new one. Slots freed this tick are not on the
// free list yet, so an ID is never reused inside a tick.
func (m *fzModel) spawn() cardinal.Entity {
	var idx uint32

	if m.freeTop > 0 {
		m.freeTop--
		idx = m.free[m.freeTop]
	} else {
		idx = uint32(len(m.slots))
		m.slots = append(m.slots, mSlot{gen: 1})
	}

	m.slots[idx].alive = true
	m.slots[idx].owner = fzOwner

	return cardinal.Entity(uint64(idx)<<32 | uint64(m.slots[idx].gen))
}

func (m *fzModel) destroy(e cardinal.Entity) {
	if !m.alive(e) {
		return
	}

	m.slots[e.Index()].dying = true
	m.dying = append(m.dying, e.Index())
	m.a.del(e)
	m.b.del(e)
}

func (m *fzModel) setA(e cardinal.Entity, v int64) {
	if !m.alive(e) {
		return
	}

	row, ok := m.a.rows[e]
	if !ok {
		*m.nextInc++
		row.inc = *m.nextInc
	}

	row.v = v
	m.a.set(e, row)
}

// growB is what opMutB and opUpdateB do to a fzB row, when there is one.
func (m *fzModel) growB(e cardinal.Entity, v int64) {
	if row, ok := m.b.rows[e]; ok {
		row.items = append(slices.Clone(row.items), int32(v))
		row.name += "+"
		m.b.rows[e] = row
	}
}

func (m *fzModel) setB(e cardinal.Entity, v mB) {
	if m.alive(e) {
		m.b.set(e, v)
	}
}

// commit ends a tick: deleted rows are removed, slots destroyed during the tick are freed in
// destroy order with the next generation, and the tick's buffers are consumed.
func (m *fzModel) commit() {
	m.a.commit()
	m.b.commit()

	m.free = m.free[:m.freeTop]

	for _, idx := range m.dying {
		slot := &m.slots[idx]
		slot.alive, slot.dying, slot.owner = false, false, ""
		slot.gen++

		m.free = append(m.free, idx)
	}

	m.dying = nil
	m.freeTop = len(m.free)
	m.sigLog = m.sigs
	m.sigs, m.evs = nil, nil
	clear(m.urgent)
}

// commitSetup ends an out-of-tick edit, which runs no system and so consumes no signals.
func (m *fzModel) commitSetup() {
	sigLog := m.sigLog
	m.commit()
	m.sigLog = sigLog
}

// tableDiff is what a ChangeSet should say about one table.
type tableDiff struct {
	inserted, updated, deleted, urgent []cardinal.Entity
}

func (d tableDiff) empty() bool {
	return len(d.inserted)+len(d.updated)+len(d.deleted)+len(d.urgent) == 0
}

// diffRows compares a table before and after a tick.
func diffRows[V any](before, after map[cardinal.Entity]V, equal func(V, V) bool) tableDiff {
	var d tableDiff

	for e, now := range after {
		was, existed := before[e]

		switch {
		case !existed:
			d.inserted = append(d.inserted, e)
		case !equal(was, now):
			d.updated = append(d.updated, e)
		}
	}

	for e := range before {
		if _, still := after[e]; !still {
			d.deleted = append(d.deleted, e)
		}
	}

	slices.Sort(d.inserted)
	slices.Sort(d.updated)
	slices.Sort(d.deleted)

	return d
}

// diffA is the expected change entry for fzA: the model's diff, plus the urgent marks on rows
// that still exist.
func diffA(before, after *fzModel, urgent map[cardinal.Entity]bool) tableDiff {
	d := diffRows(before.a.rows, after.a.rows, equalRow)

	for e := range urgent {
		if _, ok := after.a.rows[e]; ok {
			d.urgent = append(d.urgent, e)
		}
	}

	slices.Sort(d.urgent)

	return d
}

// diffAlive lists the entities that became alive and that stopped being alive across a tick.
func diffAlive(before, after *fzModel) ([]cardinal.Entity, []cardinal.Entity) {
	var spawned, destroyed []cardinal.Entity

	for i, slot := range after.slots {
		was := i < len(before.slots) && before.slots[i].alive
		same := was && before.slots[i].gen == slot.gen

		if slot.alive && !same {
			spawned = append(spawned, cardinal.Entity(uint64(i)<<32|uint64(slot.gen)))
		}

		if was && (!slot.alive || !same) {
			destroyed = append(destroyed, cardinal.Entity(uint64(i)<<32|uint64(before.slots[i].gen)))
		}
	}

	return spawned, destroyed
}
