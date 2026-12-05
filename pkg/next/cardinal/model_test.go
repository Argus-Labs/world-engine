package cardinal_test

import (
	"cmp"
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
// It knows nothing of pages, flags, shadows, undo logs, linked lists or hashes. An entity's
// children are found by looking at every entity and sorting the ones that name it as their parent.

// fzA is a plain-data component.
type fzA struct{ V int64 }

// fzB is a component that holds a string, a List and a float.
type fzB struct {
	Name  string
	Items cardinal.List[int32]
	F     float64
}

// fzState is a singleton the fuzz systems write. It belongs to the run: a reset zeroes it.
type fzState struct {
	N   int64
	Log cardinal.List[int64]
}

// fzSigLog is a singleton the sink system overwrites with the signals it received this tick.
type fzSigLog struct {
	Seen cardinal.List[int64]
}

// fzKeep is a PerShard singleton: a reset leaves it alone. Inits counts the runs of the Init
// system, the one at genesis included.
type fzKeep struct {
	N     int64
	Inits int64
}

// fzJob is the item of the run's queue, fzShardJob of the PerShard one.
type fzJob struct{ V int64 }

type fzShardJob struct{ V int64 }

type fzSig struct{ V int64 }

type fzEv struct {
	V int64
	E cardinal.Entity
}

// fzMail and fzParcel are the messages of the two outboxes. A parcel holds a string and a List, so
// an outbox entry is not always plain bytes.
type fzMail struct{ V int64 }

type fzParcel struct {
	V     int64
	Label string
	Items cardinal.List[int32]
}

// parcelValue derives a parcel from one number.
func parcelValue(v int64) fzParcel {
	p := fzParcel{V: v, Label: "p" + strconv.FormatInt(v%3, 10)}

	for i := range v & 3 {
		p.Items.Append(int32(v - i))
	}

	return p
}

// sameParcel reports whether p is the parcel parcelValue derives from v.
func sameParcel(p fzParcel, v int64) bool {
	want := parcelValue(v)

	return p.V == want.V && p.Label == want.Label &&
		slices.Equal(slices.Collect(p.Items.Values()), slices.Collect(want.Items.Values()))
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
	opSpawnChild
	opPush
	opDrain
	opReset
	opKeepSet
	opFloatB
	opPost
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
	opExpectFamily
	opExpectOf
	opExpectRemoved
	opExpectOwned
)

// fzOp is one operation, with every argument already concrete: the model predicts entity IDs, so
// an op can name an entity spawned earlier in the same tick.
type fzOp struct {
	Kind uint8
	P    uint8 // pointer slot, queue number, owner number, or 1 for "present" in an expectation
	E    cardinal.Entity
	V    int64
	W    int64
}

const (
	outcomeOK uint8 = iota
	outcomeReject
	outcomeError
	outcomePanic
	// outcomeSwallow: the command's function panics, and its system recovers the panic and carries
	// on. The command did not return, so the tick must abort all the same.
	outcomeSwallow
)

// outcomeFor picks a command's outcome from a fuzz byte. One command in four aborts its tick.
func outcomeFor(b byte) uint8 {
	switch b % 8 {
	case 0, 1, 2:
		return outcomeOK
	case 3, 4:
		return outcomeReject
	case 5:
		return outcomeError
	case 6:
		return outcomePanic
	default:
		return outcomeSwallow
	}
}

// What a tick's AbortError carries for each way a fuzz system makes a tick abort.
const (
	fzOpPanic        = "fuzz: op panic"
	fzCommandPanic   = "fuzz: command panic"
	fzRecoveredPanic = "cardinal: a panic inside Cmds.Each was recovered by the system"
)

const (
	fzPtrSlots = 4
	fzOwner    = cardinal.Identity("fuzz")
	fzOwner2   = cardinal.Identity("p:fuzz2")
	fzQueues   = 2 // queue 0 belongs to the run, queue 1 to the shard
	fzOutboxes = 2 // outbox 0 carries fzMail, outbox 1 fzParcel

	// What the Init system builds: see fzModel.init.
	fzInitA     = 1000
	fzInitB     = 3
	fzInitState = 77
	fzInitJob   = 500
)

// fzOwners are the identities a spawn picks its owner from, by fzOp.P.
var fzOwners = [...]cardinal.Identity{fzOwner, fzOwner2, ""}

// fzAddrs are the addresses a post picks its destination from. The core does not look inside an
// address, so one of them is empty.
var fzAddrs = [...]cardinal.Address{"fz.one", "fz.two", ""}

// fzPostTarget packs an outbox number and an address number into fzOp.P.
func fzPostTarget(box, addr uint8) uint8 {
	return box%fzOutboxes + fzOutboxes*(addr%uint8(len(fzAddrs)))
}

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

// fzPre2 is the second system's script before its Each.
type fzPre2 struct {
	Ops cardinal.List[fzOp]
}

// fzUnknown is registered nowhere.
type fzUnknown struct{}

// fzNaNs are NaNs with different bits: the one Go's [math.NaN] returns, the one amd64 computes, the
// one arm64 computes, a signalling one, and one with a payload and its sign set. To a shard they
// are all the same value.
var fzNaNs = [...]uint64{
	0x7ff8000000000001, 0xfff8000000000000, 0x7ff8000000000000, 0x7ff4000000000000, 0xfff800000000beef,
}

// fzNaN returns a NaN whose bits depend on v and on flavour. Two flavours never give the same bits
// for the same v. The two shards of the harness run with different flavours, so every NaN one of
// them holds has other bits in the other, while the model says their states are the same.
func fzNaN(v int64, flavour int) float64 {
	n := uint64(len(fzNaNs))

	return math.Float64frombits(fzNaNs[(uint64(v)%n+uint64(flavour))%n])
}

// fzFloat derives a float from one number: both zeros, both infinities, plain numbers, and a NaN
// three times in eight.
func fzFloat(v int64, flavour int) float64 {
	switch uint64(v) % 8 {
	case 0:
		return 0
	case 1:
		return math.Copysign(0, -1)
	case 2:
		return math.Inf(1)
	case 3:
		return math.Inf(-1)
	case 4:
		return float64(v) / 8
	default:
		return fzNaN(v/8, flavour)
	}
}

// bValue is the fzB the model and the first shard derive from a number.
func bValue(v int64) fzB { return bValueFor(v, 0) }

// bValueFor derives a fzB from one number, covering the cases the comparison of two rows must get
// right: negative zero, NaN, an empty list. flavour picks the bits of a NaN: see fzNaN.
func bValueFor(v int64, flavour int) fzB {
	b := fzB{Name: "n" + strconv.FormatInt(v%4, 10), F: float64(v % 3)}

	switch {
	case v%7 == 0:
		b.F = math.Copysign(0, -1)
	case v%11 == 0:
		b.F = fzNaN(v, flavour)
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

// equal compares two rows as a shard must: a float by its bits, so that the two zeros differ,
// except that a NaN is the same value whatever its bits.
func (b mB) equal(o mB) bool {
	sameFloat := math.Float64bits(b.f) == math.Float64bits(o.f) || (math.IsNaN(b.f) && math.IsNaN(o.f))

	return b.name == o.name && slices.Equal(b.items, o.items) && sameFloat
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
	// tombs lists this tick's deletes, in order. A row deleted twice is in it twice.
	tombs []cardinal.Entity
	// gone holds the value each row deleted this tick last held.
	gone map[cardinal.Entity]V
}

func newMTable[V any](copyRow func(V) V) mTable[V] {
	return mTable[V]{rows: map[cardinal.Entity]V{}, gone: map[cardinal.Entity]V{}, copyRow: copyRow}
}

func (t *mTable[V]) clone() mTable[V] {
	c := mTable[V]{
		rows:    make(map[cardinal.Entity]V, len(t.rows)),
		gone:    make(map[cardinal.Entity]V, len(t.gone)),
		copyRow: t.copyRow,
		order:   slices.Clone(t.order),
		tombs:   slices.Clone(t.tombs),
	}

	for e, row := range t.rows {
		c.rows[e] = t.copyRow(row)
	}

	for e, row := range t.gone {
		c.gone[e] = t.copyRow(row)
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
	if row, ok := t.rows[e]; ok {
		delete(t.rows, e)

		t.gone[e] = row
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
	clear(t.gone)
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

// removed returns the rows deleted this tick that are still deleted, each once, in the order they
// were first deleted, with the value each last held.
func (t *mTable[V]) removed() iter.Seq2[cardinal.Entity, V] {
	return func(yield func(cardinal.Entity, V) bool) {
		seen := map[cardinal.Entity]bool{}

		for _, e := range t.tombs {
			if _, back := t.rows[e]; back || seen[e] {
				continue
			}

			seen[e] = true

			if !yield(e, t.gone[e]) {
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

// valuesHash folds a list of numbers into one number that depends on their order and count.
func valuesHash(values []int64) int64 {
	h := uint64(14695981039346656037) ^ uint64(len(values))
	for _, v := range values {
		h = (h ^ uint64(v)) * 1099511628211
	}

	return int64(h)
}

// pairHash folds a sequence of entities, each with a number, into one number.
func pairHash[V any](rows iter.Seq2[cardinal.Entity, V], number func(V) int64) int64 {
	h := uint64(14695981039346656037)
	for e, v := range rows {
		h = (h ^ uint64(e)) * 1099511628211
		h = (h ^ uint64(number(v))) * 1099511628211
	}

	return int64(h)
}

type mSlot struct {
	gen   uint32
	alive bool
	dying bool
	owner cardinal.Identity
	// parent is the entity this one was spawned under, and seq its number in spawn order.
	parent cardinal.Entity
	seq    uint64
}

type mPtr struct {
	e   cardinal.Entity
	inc uint64
	ok  bool
}

// mPost is one message an outbox holds. Its body is the one derived from v.
type mPost struct {
	id cardinal.OutboxID
	to cardinal.Address
	v  int64
}

// fzModel is the reference state.
type fzModel struct {
	slots   []mSlot
	free    []uint32
	freeTop int
	dying   []uint32
	seq     uint64

	a      mTable[mRow]
	b      mTable[mB]
	urgent map[cardinal.Entity]bool

	stateN   int64
	stateLog []int64
	sigLog   []int64
	keepN    int64
	inits    int64

	// queues holds each queue front first. limit is how much of it the draining system may take
	// this tick, and taken how much it has.
	queues [fzQueues][]int64
	limit  [fzQueues]int
	taken  [fzQueues]int

	// reset is set once the running tick has asked for a reset; initPending once one committed.
	reset       bool
	initPending bool

	// tick is the number of the last tick that committed.
	tick cardinal.TickNum
	// outbox holds each outbox's messages in the order they were posted, the running tick's last.
	// posted is how many messages the running tick has posted so far, in both outboxes together,
	// and acks the IDs its acknowledgements name.
	outbox [fzOutboxes][]mPost
	posted uint32
	acks   []cardinal.OutboxID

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

	for i := range c.queues {
		c.queues[i] = slices.Clone(m.queues[i])
	}

	for i := range c.outbox {
		c.outbox[i] = slices.Clone(m.outbox[i])
	}

	c.acks = slices.Clone(m.acks)

	return &c
}

func (m *fzModel) alive(e cardinal.Entity) bool {
	idx := int(e.Index())
	return idx < len(m.slots) && m.slots[idx].gen == e.Generation() && m.slots[idx].alive && !m.slots[idx].dying
}

func (m *fzModel) entity(idx int) cardinal.Entity {
	return cardinal.Entity(uint64(idx)<<32 | uint64(m.slots[idx].gen))
}

// spawn creates a root entity owned by fzOwner.
func (m *fzModel) spawn() cardinal.Entity {
	return m.spawnAs(fzOwner, 0)
}

// spawnChild creates a child of parent with parent's owner, or nothing when parent is not alive.
func (m *fzModel) spawnChild(parent cardinal.Entity) cardinal.Entity {
	if !m.alive(parent) {
		return 0
	}

	return m.spawnAs(m.slots[parent.Index()].owner, parent)
}

// spawnAs takes the most recently freed slot, or a new one. Slots freed this tick are not on the
// free list yet, so an ID is never reused inside a tick.
func (m *fzModel) spawnAs(owner cardinal.Identity, parent cardinal.Entity) cardinal.Entity {
	var idx uint32

	if m.freeTop > 0 {
		m.freeTop--
		idx = m.free[m.freeTop]
	} else {
		idx = uint32(len(m.slots))
		m.slots = append(m.slots, mSlot{gen: 1})
	}

	m.seq++

	slot := &m.slots[idx]
	slot.alive, slot.owner, slot.parent, slot.seq = true, owner, parent, m.seq

	return m.entity(int(idx))
}

// matching returns the live entities keep accepts, in spawn order.
func (m *fzModel) matching(keep func(slot *mSlot) bool) []cardinal.Entity {
	var found []int

	for i := range m.slots {
		if slot := &m.slots[i]; slot.alive && !slot.dying && keep(slot) {
			found = append(found, i)
		}
	}

	slices.SortFunc(found, func(x, y int) int { return cmp.Compare(m.slots[x].seq, m.slots[y].seq) })

	out := make([]cardinal.Entity, len(found))
	for i, idx := range found {
		out[i] = m.entity(idx)
	}

	return out
}

// children returns e's live children in spawn order.
func (m *fzModel) children(e cardinal.Entity) []cardinal.Entity {
	if !m.alive(e) {
		return nil
	}

	return m.matching(func(slot *mSlot) bool { return slot.parent == e })
}

// ownedBy returns the live entities id owns in spawn order. The empty identity owns nothing.
func (m *fzModel) ownedBy(id cardinal.Identity) []cardinal.Entity {
	if id == "" {
		return nil
	}

	return m.matching(func(slot *mSlot) bool { return slot.owner == id })
}

func (m *fzModel) parent(e cardinal.Entity) cardinal.Entity {
	if !m.alive(e) {
		return 0
	}

	return m.slots[e.Index()].parent
}

// lastParent returns the parent of e, which may have been destroyed earlier in the tick.
func (m *fzModel) lastParent(e cardinal.Entity) cardinal.Entity {
	idx := int(e.Index())
	if idx >= len(m.slots) || m.slots[idx].gen != e.Generation() || !m.slots[idx].alive {
		return 0
	}

	return m.slots[idx].parent
}

// ownerNumber returns which of fzOwners owns e. An entity that is not alive has no owner.
func (m *fzModel) ownerNumber(e cardinal.Entity) uint8 {
	if !m.alive(e) {
		return uint8(slices.Index(fzOwners[:], ""))
	}

	return uint8(slices.Index(fzOwners[:], m.slots[e.Index()].owner))
}

// rowsOf returns the rows of t held by parent's live children, in spawn order.
func rowsOf[V any](m *fzModel, t *mTable[V], parent cardinal.Entity) iter.Seq2[cardinal.Entity, V] {
	return func(yield func(cardinal.Entity, V) bool) {
		for _, child := range m.children(parent) {
			if row, ok := t.rows[child]; ok && !yield(child, row) {
				return
			}
		}
	}
}

// destroy takes e and then each of its children in spawn order, each with its own subtree.
func (m *fzModel) destroy(e cardinal.Entity) {
	if !m.alive(e) {
		return
	}

	children := m.children(e)

	m.slots[e.Index()].dying = true
	m.dying = append(m.dying, e.Index())
	m.a.del(e)
	m.b.del(e)

	for _, child := range children {
		m.destroy(child)
	}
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

// drain takes up to count items the draining system may still take from queue i.
func (m *fzModel) drain(i, count int) []int64 {
	n := min(count, m.limit[i]-m.taken[i])
	if n <= 0 {
		return nil
	}

	out := m.queues[i][m.taken[i] : m.taken[i]+n]
	m.taken[i] += n

	return out
}

// post adds a message to an outbox under the next ID of the running tick.
func (m *fzModel) post(box int, to cardinal.Address, v int64) {
	id := cardinal.OutboxID{Tick: m.tick + 1, Seq: m.posted}
	m.posted++
	m.outbox[box] = append(m.outbox[box], mPost{id: id, to: to, v: v})
}

// settleOutbox ends a tick for the outboxes. An acknowledgement removes the message it names,
// unless the tick that carries it is the tick that posted the message. What the tick posted stays.
// A reset changes none of this.
func (m *fzModel) settleOutbox() {
	now := m.tick + 1

	for _, id := range m.acks {
		if id.Tick == now {
			continue
		}

		for i := range m.outbox {
			m.outbox[i] = slices.DeleteFunc(m.outbox[i], func(p mPost) bool { return p.id == id })
		}
	}

	m.acks, m.posted = nil, 0
}

// init is what the Init system does: a root with a fzA row, a child of it with a fzB row, the
// run's singleton, one queued job, and a count of its runs in the shard's own singleton.
func (m *fzModel) init() {
	root := m.spawn()
	m.setA(root, fzInitA)
	m.setB(m.spawnChild(root), modelB(bValue(fzInitB)))

	m.stateN = fzInitState
	m.queues[0] = append(m.queues[0], fzInitJob)
	m.inits++
}

// commit ends a tick: deleted rows are removed, slots destroyed during the tick are freed in
// destroy order with the next generation, drained items leave their queue, acknowledged messages
// leave their outbox, and the tick's buffers are consumed. A tick that asked for a reset ends with
// the run's state wiped instead.
func (m *fzModel) commit() {
	m.settleOutbox()
	m.tick++

	for i := range m.queues {
		m.queues[i] = m.queues[i][m.taken[i]:]
		m.taken[i], m.limit[i] = 0, 0
	}

	if m.reset {
		m.wipe()
		m.initPending = true

		return
	}

	m.a.commit()
	m.b.commit()

	m.free = m.free[:m.freeTop]

	for _, idx := range m.dying {
		gen := m.slots[idx].gen
		m.slots[idx] = mSlot{gen: gen + 1}
		m.free = append(m.free, idx)
	}

	m.dying = nil
	m.freeTop = len(m.free)
	m.sigLog = m.sigs
	m.sigs, m.evs = nil, nil
	clear(m.urgent)
}

// wipe leaves what a new shard has before its Init system runs, and what belongs to the shard.
func (m *fzModel) wipe() {
	m.slots, m.free, m.dying = nil, nil, nil
	m.freeTop, m.seq = 0, 0
	m.a, m.b = newMTable(cloneRow), newMTable(cloneB)
	m.stateN, m.stateLog, m.sigLog = 0, nil, nil
	m.queues[0] = nil
	m.sigs, m.evs = nil, nil
	m.reset = false
	clear(m.urgent)
}

// commitSetup ends an out-of-tick edit, which runs no system and so consumes no signals, and is
// not a tick.
func (m *fzModel) commitSetup() {
	sigLog, tick := m.sigLog, m.tick
	m.commit()
	m.sigLog, m.tick = sigLog, tick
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

// diffAlive lists the entities that became alive and that stopped being alive across a tick. A
// reset leaves fewer slots than there were, and IDs that are alive again under the same number
// only by coincidence: across a reset every entity that was alive is destroyed and none is
// spawned.
func diffAlive(before, after *fzModel, reset bool) ([]cardinal.Entity, []cardinal.Entity) {
	var spawned, destroyed []cardinal.Entity

	for i := range max(len(before.slots), len(after.slots)) {
		was := i < len(before.slots) && before.slots[i].alive
		is := !reset && i < len(after.slots) && after.slots[i].alive
		same := was && is && before.slots[i].gen == after.slots[i].gen

		if is && !same {
			spawned = append(spawned, after.entity(i))
		}

		if was && !same {
			destroyed = append(destroyed, before.entity(i))
		}
	}

	return spawned, destroyed
}

// queueDiff is what a ChangeSet should say about one queue: how many of the items it held when
// the tick started are gone from the front, and which items it gained at the back.
type queueDiff struct {
	popped int
	pushed []int64
}

// diffQueue compares a queue before and after a tick in which taken items were drained and which
// did or did not wipe it.
func diffQueue(before, after []int64, taken int, wiped bool) queueDiff {
	popped := min(taken, len(before))
	if wiped {
		popped = len(before)
	}

	return queueDiff{popped: popped, pushed: after[len(before)-popped:]}
}

// postedBy returns the messages the model holds that the given tick posted, in posting order.
func postedBy(m *fzModel, tick cardinal.TickNum) []mPost {
	var out []mPost

	for i := range m.outbox {
		for _, p := range m.outbox[i] {
			if p.id.Tick == tick {
				out = append(out, p)
			}
		}
	}

	slices.SortFunc(out, func(x, y mPost) int { return x.id.Compare(y.id) })

	return out
}

// ackedBetween returns the IDs of the messages before holds and after does not, in ID order.
func ackedBetween(before, after *fzModel) []cardinal.OutboxID {
	var out []cardinal.OutboxID

	for i := range before.outbox {
		for _, p := range before.outbox[i] {
			if !slices.ContainsFunc(after.outbox[i], func(q mPost) bool { return q.id == p.id }) {
				out = append(out, p.id)
			}
		}
	}

	slices.SortFunc(out, cardinal.OutboxID.Compare)

	return out
}
