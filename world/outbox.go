package world

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unsafe"
)

// Outbox declares a persisted message to other shards. Any system may hold Post[T] for it. A
// posted message is state from the commit of the tick that posted it until the host acknowledges
// it with an [OutboxAck]: it is in snapshots and the digest, and a [ChangeSet] lists it for the
// host, which publishes it once the tick is durable.
//
// What the outboxes may hold for one destination is bounded by Options.Outbox, when it sets
// limits: see [OutboxLimits].
//
// Nothing but an acknowledgement removes a message. In particular a reset of the run does not:
// an outbox always belongs to the world. A message is owed to
// another shard, not to the run that posted it. If a reset dropped it, a host that crashed after
// the reset was snapshotted and before the message was published would recover a world that no
// longer knew the message existed.
func Outbox[T any]() Part {
	return outboxPart[T]{}
}

type outboxPart[T any] struct{}

func (outboxPart[T]) part() {}

func (p outboxPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, plan, err := declare[T](b, module, KindOutbox, nil)
	if err != nil {
		return err
	}

	// An outbox always belongs to the world.
	entry.PerWorld = true

	box := newOutbox[T](entry, plan)
	b.world.outboxes = append(b.world.outboxes, box)
	b.world.outboxesByType[entry.Type] = box

	return nil
}

// OutboxID identifies a posted message among everything its shard has ever posted: the tick that
// posted it, and its number among that tick's posts, counted from 0 across every outbox in the
// order the posts were made. Only posts that committed are counted, so a tick's messages are
// numbered 0, 1, 2 and so on with no gap, and a shard that replays the same inputs gives every
// message the same ID. A host makes the ID unique beyond the shard by putting the shard's address
// and a number for the shard's durable history in front of it: "<shard>/<history>/<tick>/<seq>".
// The history number is the same on every restart and recovery of one log and differs for a log
// started afresh. That is enough as long as the host publishes a message only once its tick is
// durable: a durable tick is never run again with other inputs.
type OutboxID struct {
	Tick TickNum
	Seq  uint32
}

// String returns the ID as "<tick>/<seq>".
func (id OutboxID) String() string {
	return strconv.FormatUint(uint64(id.Tick), 10) + "/" + strconv.FormatUint(uint64(id.Seq), 10)
}

// Compare orders IDs by tick and then by sequence number, which is the order the messages were
// posted in.
func (id OutboxID) Compare(other OutboxID) int {
	return cmp.Or(cmp.Compare(id.Tick, other.Tick), cmp.Compare(id.Seq, other.Seq))
}

// ParseOutboxID parses the text String returns.
func ParseOutboxID(s string) (OutboxID, error) {
	tickText, seqText, ok := strings.Cut(s, "/")
	if !ok {
		return OutboxID{}, fmt.Errorf("%w: %q is not <tick>/<seq>", ErrInvalidOutboxID, s)
	}

	tick, err := strconv.ParseUint(tickText, 10, 64)
	if err != nil {
		return OutboxID{}, fmt.Errorf("%w: tick %q", ErrInvalidOutboxID, tickText)
	}

	const seqBits = 32

	seq, err := strconv.ParseUint(seqText, 10, seqBits)
	if err != nil {
		return OutboxID{}, fmt.Errorf("%w: sequence number %q", ErrInvalidOutboxID, seqText)
	}

	return OutboxID{Tick: TickNum(tick), Seq: uint32(seq)}, nil
}

// OutboxAck is the input a host sends, as [HostIdentity], to tell the world that the message with
// this ID has been handed to its destination and need not be kept. Like every input its body may
// be the value or a pointer to it.
//
// The entry leaves the outbox when the tick the input arrives in commits. An acknowledgement only
// ever removes an entry that was in the outbox when its tick started. Anything else is accepted
// and does nothing: an ID that was never posted, one already acknowledged, the same ID twice in
// one tick, the ID of a message posted by the very tick the input arrives in. A host may therefore
// send an acknowledgement again whenever it is unsure the first one took effect, and should: an
// acknowledgement in a tick that aborts is lost with the tick, as is one in a tick a crash kept
// from being logged. The message is acknowledged once its ID is in a [ChangeSet.OutboxAcked] or
// gone from the world's [StateView].
//
// Acknowledgements are inputs so that a journal records them: replaying the inputs removes the
// same entries at the same ticks. Any world accepts the input; one with no outbox ignores it.
type OutboxAck struct {
	ID OutboxID
}

// OutboxMessage is one posted message, as a [ChangeSet] and a [StateView] hand it out.
type OutboxMessage struct {
	ID OutboxID
	// To is the address the system posted the message to.
	To Address
	// Entry is the schema entry of the message's type.
	Entry *SchemaEntry
	// Body points at the message, of type Entry.Type, for an encoder. It is for reading only, and
	// is valid until the world is next ticked, edited or loaded.
	Body unsafe.Pointer
}

// Value boxes the message body. It allocates; encoders should use Body.
func (m OutboxMessage) Value() any {
	return reflect.NewAt(m.Entry.Type, m.Body).Elem().Interface()
}

// Posted is a posted message of type T with its ID and destination, for tests and tools.
type Posted[T any] struct {
	ID   OutboxID
	To   Address
	Body T
}

// PostedOf returns the messages of type T a ChangeSet lists as posted, in posting order, or nil
// when it lists none.
func PostedOf[T any](changes ChangeSet) []Posted[T] {
	goType := reflect.TypeFor[T]()

	var out []Posted[T]

	for _, msg := range changes.Outbox {
		if msg.Entry.Type == goType {
			out = append(out, Posted[T]{ID: msg.ID, To: msg.To, Body: *(*T)(msg.Body)})
		}
	}

	return out
}

// OutboxOf returns a copy of what outbox T holds: the messages posted and not yet acknowledged,
// oldest first. It returns nil when T is not a registered outbox.
func OutboxOf[T any](s *World) []Posted[T] {
	s.ready()

	box, err := lookupOutbox[T](s)
	if err != nil || len(box.items) == 0 {
		return nil
	}

	out := make([]Posted[T], len(box.items))
	for i := range box.items {
		item := &box.items[i]
		out[i] = Posted[T]{ID: item.id, To: item.to, Body: item.body}
	}

	return out
}

// Post posts messages to other shards through an outbox.
//
// A posted message is a promise the world keeps for the host: it becomes state when the tick
// commits and stays state until the host acknowledges it with an [OutboxAck]. The host publishes
// it only once the tick is durable, so a message never leaves a shard whose log could still lose
// the tick that posted it, and after a crash the recovered shard still holds every message that
// may not have gone out. Delivery is therefore at least once, and the receiver tells a repeat by
// the message's ID.
type Post[T any] struct {
	box   *outbox[T]
	tx    *txState
	limit *limiter
}

// To posts v to the shard at addr. The message is posted only if the tick commits; a command that
// returns an error takes back what it posted, and takes back the IDs with it, so the tick's
// messages are still numbered without a gap.
//
// It returns an error, and posts nothing, when the post would pass Options.Outbox:
// ErrMessageTooLarge for a message larger than one may be, ErrOutboxFull for a destination whose
// messages already fill the outbox. The answer depends on the state and the limits alone, so a
// replay gives the same one. A world without limits always posts.
func (p Post[T]) To(addr Address, v T) error {
	tx, box := p.tx, p.box
	box.items = append(box.items, outboxItem[T]{id: OutboxID{Tick: tx.tick, Seq: tx.posted}, to: addr, body: v})

	if p.limit != nil {
		item := &box.items[len(box.items)-1]

		msg := OutboxMessage{ID: item.id, To: addr, Entry: box.entry, Body: unsafe.Pointer(&item.body)}

		size, err := p.limit.admit(msg)
		if err != nil {
			box.truncate(len(box.items) - 1)

			return err
		}

		item.size = size
	}

	tx.posted++

	return nil
}

func (Post[T]) bindField(b *systemBinder, field reflect.Value) error {
	box, err := lookupOutbox[T](b.world)
	if err != nil {
		return err
	}

	if b.init {
		return fmt.Errorf("%w: an Init system cannot hold Post[%s]", ErrInvalidSystem, box.entry.Type.String())
	}

	b.access.addPost(box.entry)
	b.addOut(box)
	field.Set(reflect.ValueOf(Post[T]{box: box, tx: b.world.tx, limit: b.world.limit}))

	return nil
}

func lookupOutbox[T any](s *World) (*outbox[T], error) {
	goType := reflect.TypeFor[T]()

	raw, ok := s.outboxesByType[goType]
	if !ok {
		return nil, fmt.Errorf("%w: outbox %s", ErrUndeclaredType, goType.String())
	}

	box, ok := raw.(*outbox[T])
	if !ok {
		return nil, fmt.Errorf("%w: outbox %s type mismatch", ErrInvalidType, goType.String())
	}

	return box, nil
}

// anyOutbox is an outbox whose message type the caller does not know.
type anyOutbox interface {
	// A savepoint cuts the posts made since it opened.
	outBuffer
	base() *outboxBase
	// commit removes the entries acks names, which is in ID order, and then keeps the tick's
	// posts. With cs set it lists both there. With lim set it gives back the share of every entry
	// it removes.
	commit(acks []OutboxID, cs *ChangeSet, lim *limiter)
	abort()
	checkpoint() outboxCheckpoint
	clearItems()
	// appendItem appends an entry with a zero body and returns a pointer to the body; appendCopy
	// appends one whose body is a copy of src.
	appendItem(id OutboxID, to Address) unsafe.Pointer
	appendCopy(id OutboxID, to Address, src unsafe.Pointer)
	// settle recomputes the digest from the entries, after a Load.
	settle()
	size() int
	message(i int) OutboxMessage
	// setSize records what the limiter measured entry i at.
	setSize(i, size int)
	scratchAcc() uint64
}

// outboxBase is the part of an outbox that does not depend on the message type.
type outboxBase struct {
	entry *SchemaEntry
	plan  *typePlan
	seed  uint64
	// acc is the sum of the terms of the entries held, and count how many there are, as of the
	// last commit.
	acc   uint64
	count int
}

// digest returns the outbox's part of the world digest. Every entry has an ID no other entry
// has, and the IDs fix the order, so a sum over the entries says everything about them.
func (o *outboxBase) digest() uint64 {
	//nolint:gosec // G115: a count is non-negative.
	return fold(o.acc^fold(uint64(o.count)^o.seed, hashK1), hashK3)
}

// outboxItem is one posted message. size is what the world's limiter measured it at, which an
// acknowledgement gives back; it is zero without a limiter.
type outboxItem[T any] struct {
	id   OutboxID
	to   Address
	body T
	size int
}

// outbox holds the messages of one type that were posted and not yet acknowledged, in ID order.
//
// items[:len0] is what the outbox held when the tick started. A post appends behind it with the
// next ID of the tick, so the posts of a running tick are items[len0:]. The commit keeps them; an
// abort cuts them off. An acknowledgement takes an entry out of items[:len0] at the commit.
type outbox[T any] struct {
	outboxBase

	items []outboxItem[T]
	len0  int
}

func newOutbox[T any](entry *SchemaEntry, plan *typePlan) *outbox[T] {
	return &outbox[T]{entry: entry, plan: plan, seed: nameSeed(entry.Name)}
}

func (o *outbox[T]) base() *outboxBase { return &o.outboxBase }
func (o *outbox[T]) mark() int         { return len(o.items) }
func (o *outbox[T]) size() int         { return len(o.items) }

func (o *outbox[T]) truncate(n int) {
	clear(o.items[n:])
	o.items = o.items[:n]
}

// term is one entry's contribution to the outbox's digest: its ID, its address and its body.
func (o *outbox[T]) term(item *outboxItem[T]) uint64 {
	h := mix(mix(o.seed, uint64(item.id.Tick)), uint64(item.id.Seq))
	h = hashString(h, string(item.to))
	h = o.plan.hash(h, unsafe.Pointer(&item.body))

	return fold(h^hashK0, hashK2)
}

func (o *outbox[T]) commit(acks []OutboxID, cs *ChangeSet, lim *limiter) {
	if len(acks) > 0 && o.len0 > 0 {
		o.acknowledge(acks, cs, lim)
	}

	for i := o.len0; i < len(o.items); i++ {
		item := &o.items[i]
		o.acc += o.term(item)

		// A tick's posts are numbered without a gap, so the sequence number is the message's place
		// in the list.
		if cs != nil {
			cs.Outbox[item.id.Seq] = OutboxMessage{
				ID: item.id, To: item.to, Entry: o.entry, Body: unsafe.Pointer(&item.body),
			}
		}
	}

	o.len0 = len(o.items)
	o.count = len(o.items)
}

// acknowledge removes the entries held since before the tick that acks names. Both lists are in
// ID order, so one pass over the two finds every match.
func (o *outbox[T]) acknowledge(acks []OutboxID, cs *ChangeSet, lim *limiter) {
	kept, next := 0, 0

	for i := range o.len0 {
		item := &o.items[i]

		for next < len(acks) && acks[next].Compare(item.id) < 0 {
			next++
		}

		if next < len(acks) && acks[next] == item.id {
			o.acc -= o.term(item)

			if cs != nil {
				cs.OutboxAcked = append(cs.OutboxAcked, item.id)
			}

			if lim != nil {
				lim.release(item.to, item.size)
			}

			continue
		}

		if kept != i {
			o.items[kept] = *item
		}

		kept++
	}

	if kept == o.len0 {
		return
	}

	// The tick's own posts move down behind what is left.
	n := kept + copy(o.items[kept:], o.items[o.len0:])
	o.truncate(n)
	o.len0 = kept
}

func (o *outbox[T]) abort() {
	o.truncate(o.len0)
}

func (o *outbox[T]) clearItems() {
	o.truncate(0)
	o.len0, o.count, o.acc = 0, 0, 0
}

func (o *outbox[T]) appendItem(id OutboxID, to Address) unsafe.Pointer {
	o.items = append(o.items, outboxItem[T]{id: id, to: to})

	return unsafe.Pointer(&o.items[len(o.items)-1].body)
}

func (o *outbox[T]) appendCopy(id OutboxID, to Address, src unsafe.Pointer) {
	o.items = append(o.items, outboxItem[T]{id: id, to: to, body: *(*T)(src)})
}

func (o *outbox[T]) settle() {
	o.len0, o.count = len(o.items), len(o.items)
	o.acc = o.scratchAcc()
}

// scratchAcc recomputes the sum of the terms from the entries a commit has kept.
func (o *outbox[T]) scratchAcc() uint64 {
	var acc uint64

	for i := range o.count {
		acc += o.term(&o.items[i])
	}

	return acc
}

func (o *outbox[T]) setSize(i, size int) {
	o.items[i].size = size
}

func (o *outbox[T]) message(i int) OutboxMessage {
	item := &o.items[i]

	return OutboxMessage{ID: item.id, To: item.to, Entry: o.entry, Body: unsafe.Pointer(&item.body)}
}

// ackTarget is where Tick delivers an OutboxAck. It only notes the ID: the entry is removed when
// the tick commits, so an aborted tick removes nothing.
type ackTarget struct {
	world *World
}

func (ackTarget) senders() Senders { return Host }

func (a ackTarget) admit(_ Identity, body any, _ int) bool {
	ack, ok := inputBody[OutboxAck](body)
	if ok {
		a.world.acks = append(a.world.acks, ack.ID)
	}

	return ok
}

// commitOutboxes applies the tick's acknowledgements and keeps its posts, and lists both in cs
// when it is not nil.
func (s *World) commitOutboxes(cs *ChangeSet) {
	posted := int(s.tx.posted)
	s.tx.posted = 0

	if len(s.outboxes) == 0 {
		// Nothing to acknowledge: every ID is unknown here.
		s.acks = s.acks[:0]
		return
	}

	// In ID order, which is what lets an outbox match them in one pass. An ID named twice is
	// then twice in a row, and the pass steps over the repeat.
	acks := s.acks
	if len(acks) > 1 {
		slices.SortFunc(acks, OutboxID.Compare)
	}

	if cs != nil {
		cs.Outbox = slices.Grow(cs.Outbox, posted)[:posted]
	}

	for _, box := range s.outboxes {
		box.commit(acks, cs, s.limit)
	}

	if s.limit != nil {
		s.limit.commit()
	}

	// Each outbox listed its own in ID order; the IDs are the world's, so one order for all.
	if cs != nil && len(s.outboxes) > 1 {
		slices.SortFunc(cs.OutboxAcked, OutboxID.Compare)
	}

	s.acks = s.acks[:0]
}

// abortOutboxes drops the tick's posts and forgets its acknowledgements.
func (s *World) abortOutboxes() {
	for _, box := range s.outboxes {
		box.abort()
	}

	if s.limit != nil {
		s.limit.truncate(0)
	}

	s.acks = s.acks[:0]
	s.tx.posted = 0
}
