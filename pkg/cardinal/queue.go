package cardinal

import (
	"fmt"
	"iter"
	"math/bits"
	"reflect"
	"slices"
	"unsafe"
)

// A queue's digest must follow pushes at the back and pops at the front without rehashing what
// stays, and must depend on the queued items and their order alone. It is a polynomial in
// queueRadix over the items' hashes, front item highest: pushing multiplies by the radix and adds,
// popping subtracts the front term.
//
// The arithmetic is modulo the prime 2^61-1, not modulo 2^64. Modulo a power of two the low bits
// of such a polynomial do not depend on the order of the items, and there are two orders of the
// same items (a Thue-Morse pattern and its complement) that collide for every radix. Modulo a
// prime the numbers form a field: two different queues of n items collide for at most n radixes
// out of 2^61. The radix has an inverse, which is what lets the power of the front term be stepped
// back down.
const (
	queuePrime    uint64 = 1<<61 - 1
	queueRadix    uint64 = hashK1 % queuePrime
	queueRadixInv uint64 = 0x1f430ac876c193c7
)

// reducePrime brings x into [0, queuePrime). 2^61 is 1 modulo the prime, so the bits above bit 60
// are added back in at the bottom.
func reducePrime(x uint64) uint64 {
	x = x&queuePrime + x>>61
	if x >= queuePrime {
		x -= queuePrime
	}

	return x
}

// mulPrime multiplies two numbers below queuePrime, modulo it.
func mulPrime(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)

	// The product is below 2^122, so hi is below 2^58 and the sum below 2^62.
	return reducePrime(lo&queuePrime + (hi<<3 | lo>>61))
}

// queuePush returns the polynomial and the power after an item with this term joins the back.
func queuePush(hash, pow, term uint64) (uint64, uint64) {
	return reducePrime(mulPrime(hash, queueRadix) + term), mulPrime(pow, queueRadix)
}

// queuePop returns the polynomial and the power after the front item, with this term, leaves.
func queuePop(hash, pow, term uint64) (uint64, uint64) {
	pow = mulPrime(pow, queueRadixInv)

	return reducePrime(hash + queuePrime - mulPrime(term, pow)), pow
}

// QueueChange is what a committed tick did to one queue. Applied to the queue as it was when the
// tick started (drop Popped items from the front, then append the pushed ones) it gives the queue
// as it is now. An item pushed and drained in the same tick is in neither count. Queue contents
// are state for snapshots and the digest; they are never sent to clients.
type QueueChange struct {
	Name  string
	Entry *SchemaEntry
	// Popped is how many of the items queued when the tick started were consumed, from the front.
	Popped int
	// Pushed is how many items the tick added at the back that are still queued.
	Pushed int

	first unsafe.Pointer
	size  uintptr
}

// At returns a pointer to pushed item i, whose type is Entry.Type, oldest first. It is for reading
// only, and is valid until the next tick.
func (c QueueChange) At(i int) unsafe.Pointer {
	if i < 0 || i >= c.Pushed {
		panic("cardinal: QueueChange.At: index out of range")
	}

	return unsafe.Add(c.first, uintptr(i)*c.size)
}

// anyQueue is a queue whose item type the caller does not know.
type anyQueue interface {
	// A savepoint cuts the pushes made since it opened.
	outBuffer
	base() *queueBase
	// begin is called when the queue's draining system starts: it may take what is queued now.
	begin()
	// cursor and setCursor save and restore how much the drainer has taken, for a savepoint.
	cursor() int
	setCursor(n int)
	commit(report bool)
	// commitReset empties the queue as a reset of the run does.
	commitReset(report bool)
	abort()
	checkpoint() queueCheckpoint
	clearItems()
	// appendItem appends a zero item and returns a pointer to it; appendCopy appends a copy of src.
	appendItem() unsafe.Pointer
	appendCopy(src unsafe.Pointer)
	pushAny(v any) error
	// settle recomputes the digest from the items, after a Load.
	settle()
	// window returns a pointer to the front item and the number queued.
	window() (unsafe.Pointer, int)
	scratch() (hash, pow uint64)
}

// queueBase is the part of a queue that does not depend on the item type.
type queueBase struct {
	entry *SchemaEntry
	plan  *typePlan
	seed  uint64
	// hash is the polynomial over the queued items; pow is queueRadix to the number of them.
	hash, pow uint64
	// drained is set once a system holds Drain for the queue.
	drained bool

	popped, pushed int
	pushedAt       unsafe.Pointer
}

// digest returns the queue's part of the shard digest. pow stands for the length.
func (q *queueBase) digest() uint64 {
	return fold(q.hash^fold(q.pow^q.seed, hashK1), hashK3)
}

// change returns the queue's entry in the ChangeSet, and whether it has anything to report.
func (q *queueBase) change() (QueueChange, bool) {
	if q.popped == 0 && q.pushed == 0 {
		return QueueChange{}, false
	}

	return QueueChange{
		Name: q.entry.Name, Entry: q.entry,
		Popped: q.popped, Pushed: q.pushed,
		first: q.pushedAt, size: q.plan.size,
	}, true
}

// queue is a persisted first-in, first-out list of T.
//
// items[head:] is the queue, front first. During a tick nothing is removed: a push appends, and
// the draining system moves a cursor over the items it was shown. The commit drops what the
// cursor passed; an abort cuts the appended items off and forgets the cursor.
type queue[T any] struct {
	queueBase

	items []T
	head  int
	// len0 is len(items) when the tick started.
	len0 int
	// limit is where the drainer's view ends: it may take items[head:limit]. It is len(items) as
	// of the moment its system started, so pushes made after that wait for the next tick.
	limit int
	// taken is how many items the drainer has taken this tick.
	taken int
}

func newQueue[T any](entry *SchemaEntry, plan *typePlan) *queue[T] {
	return &queue[T]{entry: entry, plan: plan, seed: nameSeed(entry.Name), pow: 1}
}

func (q *queue[T]) base() *queueBase { return &q.queueBase }
func (q *queue[T]) mark() int        { return len(q.items) }
func (q *queue[T]) begin()           { q.limit = len(q.items) }
func (q *queue[T]) cursor() int      { return q.taken }
func (q *queue[T]) setCursor(n int)  { q.taken = n }

func (q *queue[T]) truncate(n int) {
	if q.plan.pointers {
		clear(q.items[n:])
	}

	q.items = q.items[:n]
}

// term is one item's contribution to the queue's polynomial, below queuePrime.
func (q *queue[T]) term(item *T) uint64 {
	return reducePrime(fold(q.plan.hash(hashK0, unsafe.Pointer(item))^q.seed, hashK2))
}

// commit drops the items the drainer took and folds the tick's pops and pushes into the digest.
// With report set it fills what change returns.
func (q *queue[T]) commit(report bool) {
	if report {
		q.popped, q.pushed, q.pushedAt = 0, 0, nil
	}

	if q.taken == 0 && len(q.items) == q.len0 {
		q.endTick()
		return
	}

	// Items before front are consumed. Those among them that were pushed this tick came and went
	// inside the tick: they are neither popped nor pushed.
	front := q.head + q.taken
	popEnd := min(front, q.len0)
	pushStart := max(front, q.len0)

	for i := q.head; i < popEnd; i++ {
		q.hash, q.pow = queuePop(q.hash, q.pow, q.term(&q.items[i]))
	}

	for i := pushStart; i < len(q.items); i++ {
		q.hash, q.pow = queuePush(q.hash, q.pow, q.term(&q.items[i]))
	}

	popped, pushed := popEnd-q.head, len(q.items)-pushStart

	if q.plan.pointers {
		clear(q.items[q.head:front])
	}

	q.head = front
	q.compact()

	if report {
		q.popped, q.pushed = popped, pushed
		if pushed > 0 {
			q.pushedAt = unsafe.Pointer(&q.items[len(q.items)-pushed])
		}
	}

	q.endTick()
}

// compact moves the queue to the start of its buffer once the consumed part is at least half of
// it, so a queue that is drained as fast as it is filled reuses its buffer and each item is moved
// at most once on average.
func (q *queue[T]) compact() {
	if q.head == 0 || q.head*2 < len(q.items) {
		return
	}

	n := copy(q.items, q.items[q.head:])

	if q.plan.pointers {
		clear(q.items[n:])
	}

	q.items = q.items[:n]
	q.head = 0
}

func (q *queue[T]) commitReset(report bool) {
	if report {
		q.popped, q.pushed, q.pushedAt = q.len0-q.head, 0, nil
	}

	q.clearItems()
}

func (q *queue[T]) abort() {
	q.truncate(q.len0)
	q.endTick()
}

func (q *queue[T]) endTick() {
	q.len0 = len(q.items)
	q.limit = q.head
	q.taken = 0
}

func (q *queue[T]) clearItems() {
	clear(q.items)
	q.items = q.items[:0]
	q.head = 0
	q.hash, q.pow = 0, 1
	q.endTick()
}

func (q *queue[T]) appendItem() unsafe.Pointer {
	var zero T

	q.items = append(q.items, zero)

	return unsafe.Pointer(&q.items[len(q.items)-1])
}

func (q *queue[T]) appendCopy(src unsafe.Pointer) {
	q.items = append(q.items, *(*T)(src))
}

func (q *queue[T]) pushAny(v any) error {
	typed, ok := v.(T)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %T", ErrInvalidType, q.entry.Name, v)
	}

	q.items = append(q.items, typed)

	return nil
}

func (q *queue[T]) settle() {
	q.hash, q.pow = q.scratch()
	q.endTick()
}

// scratch recomputes the polynomial from the queued items.
func (q *queue[T]) scratch() (uint64, uint64) {
	hash, pow := uint64(0), uint64(1)

	for i := q.head; i < len(q.items); i++ {
		hash, pow = queuePush(hash, pow, q.term(&q.items[i]))
	}

	return hash, pow
}

func (q *queue[T]) window() (unsafe.Pointer, int) {
	n := len(q.items) - q.head
	if n == 0 {
		return nil, 0
	}

	return unsafe.Pointer(&q.items[q.head]), n
}

// queueCheckpoint is a copy of one queue's items.
type queueCheckpoint interface {
	restore(q anyQueue)
}

type queueCopy[T any] struct {
	items     []T
	hash, pow uint64
}

func (q *queue[T]) checkpoint() queueCheckpoint {
	return &queueCopy[T]{items: slices.Clone(q.items[q.head:]), hash: q.hash, pow: q.pow}
}

func (c *queueCopy[T]) restore(raw anyQueue) {
	q, ok := raw.(*queue[T])
	if !ok {
		panic("cardinal: checkpoint does not match the shard's queues")
	}

	q.clearItems()
	q.items = append(q.items, c.items...)
	q.hash, q.pow = c.hash, c.pow
	q.endTick()
}

// Push appends to a queue. A queue is the way to hand work to a later tick: unlike a signal it is
// state, so it survives the tick, a snapshot and a restart, and what is pushed is not lost if the
// draining system runs before the pusher.
type Push[T any] struct {
	q *queue[T]
}

// Push appends v at the back of the queue. The draining system sees it this tick if it is
// scheduled after the pushing system, and next tick otherwise.
func (p Push[T]) Push(v T) {
	p.q.items = append(p.q.items, v)
}

func (Push[T]) bindField(b *systemBinder, field reflect.Value) error {
	q, err := lookupQueue[T](b.shard)
	if err != nil {
		return err
	}

	b.access.addPush(q.entry)
	b.addOut(q)
	field.Set(reflect.ValueOf(Push[T]{q: q}))

	return nil
}

// Drain takes items off the front of a queue. Exactly one system holds Drain[T] for each queue.
type Drain[T any] struct {
	q *queue[T]
}

// All yields the items that were queued when the system started, front first, and takes each one
// off the queue as it yields it. Items pushed after the system started, by it or by a system
// scheduled later, are not shown until the next tick.
//
// Only what is yielded is taken. A system that returns without calling All, or leaves the loop
// early, leaves the rest queued for a later tick, in order; that is how a system waits out a pause
// or spreads a backlog over ticks. Calling All again continues after the last item taken. Inside
// Cmds.Each, a command that returns an error puts back what it took.
func (d Drain[T]) All() iter.Seq[T] {
	return func(yield func(T) bool) {
		q := d.q
		for q.head+q.taken < q.limit {
			v := q.items[q.head+q.taken]
			q.taken++

			if !yield(v) {
				return
			}
		}
	}
}

func (Drain[T]) bindField(b *systemBinder, field reflect.Value) error {
	q, err := lookupQueue[T](b.shard)
	if err != nil {
		return err
	}

	if b.init {
		return fmt.Errorf("%w: an Init system cannot hold Drain[%s]", ErrInvalidSystem, q.entry.Type.String())
	}

	if q.drained {
		return fmt.Errorf("%w: %s", ErrDuplicateQueueDrainer, q.entry.Name)
	}

	q.drained = true
	b.access.addDrain(q.entry)
	b.ctx.drains = append(b.ctx.drains, q)
	field.Set(reflect.ValueOf(Drain[T]{q: q}))

	return nil
}

func lookupQueue[T any](s *Shard) (*queue[T], error) {
	goType := reflect.TypeFor[T]()

	raw, ok := s.queuesByType[goType]
	if !ok {
		return nil, fmt.Errorf("%w: queue %s", ErrUndeclaredType, goType.String())
	}

	q, ok := raw.(*queue[T])
	if !ok {
		return nil, fmt.Errorf("%w: queue %s type mismatch", ErrInvalidType, goType.String())
	}

	return q, nil
}
