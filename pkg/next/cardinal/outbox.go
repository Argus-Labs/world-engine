package cardinal

import (
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unsafe"
)

var (
	// ErrInvalidOutboxID reports text that is not an OutboxID.
	ErrInvalidOutboxID = errors.New("cardinal: invalid outbox ID")
	// ErrOutboxFull is what Post.To returns when the outboxes already hold as many messages, or as
	// many bytes, for the destination as ShardOptions.Outbox allows. Nothing is posted.
	ErrOutboxFull = errors.New("cardinal: the outbox holds all it may for this destination")
	// ErrMessageTooLarge is what Post.To returns for a message larger than
	// OutboxLimits.MessageBytes. Nothing is posted.
	ErrMessageTooLarge = errors.New("cardinal: the message is larger than the outbox allows")
	// ErrInvalidLimits reports OutboxLimits NewShard cannot use.
	ErrInvalidLimits = errors.New("cardinal: invalid outbox limits")
)

// OutboxLimits bounds what a shard posts, destination by destination. A post that would pass a
// limit is refused: Post.To returns ErrOutboxFull or ErrMessageTooLarge, posts nothing and takes
// no ID, and the system goes on as it chooses. A post counts against its destination from the
// moment it is made, so the tick's own posts count; a command that is rejected gives its posts'
// share back, and an acknowledgement gives back its message's share when its tick commits.
//
// The limits decide what a tick computes, as the tick rate does: a shard run again on the same
// inputs under other limits, or with a Size that measures differently, can refuse a post the
// first run made. A host keeps them fixed for a journal's life, and covers them by the config hash
// it gives the journal.
//
// The zero value limits nothing and costs nothing.
type OutboxLimits struct {
	// Messages is how many messages to one destination the outboxes may hold: posted, by the
	// running tick or an earlier one, and not acknowledged. Zero means no limit.
	Messages int
	// Bytes is how many bytes of messages to one destination the outboxes may hold, as Size
	// measures them. Zero means no limit.
	Bytes int
	// MessageBytes is the size, as Size measures it, of the largest message the shard may post.
	// Zero means no limit.
	MessageBytes int
	// Size measures messages as they will travel. NewShard calls it once, with the shard's
	// schema, for the function that measures each post, and each message a Load brings in. That
	// function must give the same size for the same message whenever and wherever it is called:
	// it sees nothing else. Bytes and MessageBytes need it.
	Size OutboxSizer
}

// OutboxSizer returns the function that measures a posted message for OutboxLimits, built for a
// shard's schema. The function is called on the goroutine that ticks the shard.
type OutboxSizer func(schema []SchemaEntry) (func(msg OutboxMessage) int, error)

func (l *OutboxLimits) enabled() bool {
	return l.Messages != 0 || l.Bytes != 0 || l.MessageBytes != 0
}

// limiter keeps what the outboxes hold for each destination and refuses a post that would pass
// a limit. A shard whose OutboxLimits are zero has none.
type limiter struct {
	limits OutboxLimits
	size   func(OutboxMessage) int
	// use is what the outboxes hold for each destination that has messages: the committed ones and
	// the running tick's posts.
	use map[Address]*outUse
	// log holds one entry per post of the running tick, in posting order, so log[i] is message
	// (tick, i). A rollback or an abort gives the entries it cuts back to their destinations.
	log []outPost
}

type outUse struct {
	count, bytes int
}

type outPost struct {
	to   Address
	use  *outUse
	size int
}

func newLimiter(limits OutboxLimits, schema []SchemaEntry) (*limiter, error) {
	switch {
	case limits.Messages < 0 || limits.Bytes < 0 || limits.MessageBytes < 0:
		return nil, fmt.Errorf("%w: a limit is negative", ErrInvalidLimits)
	case (limits.Bytes != 0 || limits.MessageBytes != 0) && limits.Size == nil:
		return nil, fmt.Errorf("%w: Bytes and MessageBytes need Size", ErrInvalidLimits)
	case !limits.enabled():
		return nil, nil //nolint:nilnil // no limits, no limiter
	}

	l := &limiter{limits: limits, use: make(map[Address]*outUse)}

	if limits.Size != nil {
		size, err := limits.Size(schema)
		if err != nil {
			return nil, fmt.Errorf("%w: Size: %w", ErrInvalidLimits, err)
		}

		if size == nil {
			return nil, fmt.Errorf("%w: Size returned no function", ErrInvalidLimits)
		}

		l.size = size
	}

	return l, nil
}

// admit counts a post against its destination, or says which limit it would pass. msg.Body
// points at the posted value.
func (l *limiter) admit(msg OutboxMessage) (int, error) {
	size := 0
	if l.size != nil {
		size = l.size(msg)
	}

	if most := l.limits.MessageBytes; most > 0 && size > most {
		return 0, fmt.Errorf("%w: %s of %d bytes to %s, where %d may go", ErrMessageTooLarge, msg.Entry.Name, size,
			msg.To, most)
	}

	use := l.use[msg.To]
	if use == nil {
		use = &outUse{}
	}

	if most := l.limits.Messages; most > 0 && use.count >= most {
		return 0, fmt.Errorf("%w: %s holds %d messages, of %d", ErrOutboxFull, msg.To, use.count, most)
	}

	if most := l.limits.Bytes; most > 0 && use.bytes+size > most {
		return 0, fmt.Errorf("%w: %s holds %d bytes, and %d more would pass %d", ErrOutboxFull, msg.To, use.bytes,
			size, most)
	}

	if use.count == 0 {
		l.use[msg.To] = use
	}

	use.count++
	use.bytes += size
	l.log = append(l.log, outPost{to: msg.To, use: use, size: size})

	return size, nil
}

// truncate gives back the share of every post of the running tick from post n on.
func (l *limiter) truncate(n int) {
	for i := len(l.log) - 1; i >= n; i-- {
		l.give(l.log[i].to, l.log[i].use, l.log[i].size)
	}

	clear(l.log[n:])
	l.log = l.log[:n]
}

// commit keeps the running tick's posts: their shares stay counted.
func (l *limiter) commit() {
	clear(l.log)
	l.log = l.log[:0]
}

// release gives back the share of an acknowledged message.
func (l *limiter) release(to Address, size int) {
	l.give(to, l.use[to], size)
}

func (l *limiter) give(to Address, use *outUse, size int) {
	if use == nil {
		return
	}

	use.count--
	use.bytes -= size

	// A destination with nothing in the outboxes costs nothing. The running tick's posts keep
	// their destination's count above zero, so no entry of the log is left pointing at it.
	if use.count == 0 && l.use[to] == use {
		delete(l.use, to)
	}
}

// recount measures every message the outboxes hold and counts it again, after a Load or a Restore
// replaced them.
func (l *limiter) recount(boxes []anyOutbox) {
	clear(l.use)
	l.commit()

	for _, box := range boxes {
		for i := range box.size() {
			msg := box.message(i)

			size := 0
			if l.size != nil {
				size = l.size(msg)
			}

			box.setSize(i, size)

			use := l.use[msg.To]
			if use == nil {
				use = &outUse{}
				l.use[msg.To] = use
			}

			use.count++
			use.bytes += size
		}
	}
}

// Address names a shard a message can be posted to: "<project>.<shard>". It is the part of a
// shard's [Identity] after "s:", so a message from the shard at an address arrives with the sender
// [Address.Identity]. The core gives an address no other meaning and does not check it: how one is
// reached is the host's business, and so is what to do with one that cannot be.
type Address string

// ShardAddress returns the address of the given shard of the given project.
func ShardAddress(project, shard string) Address {
	return Address(project + "." + shard)
}

// Identity returns the identity inputs from the shard at this address carry.
func (a Address) Identity() Identity {
	return Identity(shardPrefix + string(a))
}

// Split returns the project and the shard the address names, and whether it is of the form
// "<project>.<shard>" with neither part empty.
func (a Address) Split() (string, string, bool) {
	project, shard, found := strings.Cut(string(a), ".")
	if !found || project == "" || shard == "" || strings.Contains(shard, ".") {
		return "", "", false
	}

	return project, shard, true
}

// Address returns the address of the shard id names and true when id is a shard identity, or ""
// and false. A system uses it to post an answer back to the shard a command came from.
func (id Identity) Address() (Address, bool) {
	addr, ok := id.Shard()
	return Address(addr), ok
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

// OutboxAck is the input a host sends, as [HostIdentity], to tell the shard that the message with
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
// gone from the shard's [StateView].
//
// Acknowledgements are inputs so that a journal records them: replaying the inputs removes the
// same entries at the same ticks. Any shard accepts the input; one with no outbox ignores it.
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
	// is valid until the shard is next ticked, edited or loaded.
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
func OutboxOf[T any](s *Shard) []Posted[T] {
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

// digest returns the outbox's part of the shard digest. Every entry has an ID no other entry
// has, and the IDs fix the order, so a sum over the entries says everything about them.
func (o *outboxBase) digest() uint64 {
	//nolint:gosec // G115: a count is non-negative.
	return fold(o.acc^fold(uint64(o.count)^o.seed, hashK1), hashK3)
}

// outboxItem is one posted message. size is what the shard's limiter measured it at, which an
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

// outboxCheckpoint is a copy of one outbox's entries.
type outboxCheckpoint interface {
	restore(o anyOutbox)
}

type outboxCopy[T any] struct {
	items []outboxItem[T]
	acc   uint64
}

func (o *outbox[T]) checkpoint() outboxCheckpoint {
	return &outboxCopy[T]{items: slices.Clone(o.items), acc: o.acc}
}

func (c *outboxCopy[T]) restore(raw anyOutbox) {
	o, ok := raw.(*outbox[T])
	if !ok {
		panic("cardinal: checkpoint does not match the shard's outboxes")
	}

	o.clearItems()
	o.items = append(o.items, c.items...)
	o.len0, o.count, o.acc = len(o.items), len(o.items), c.acc
}

// Post posts messages to other shards through an outbox.
//
// A posted message is a promise the shard keeps for the host: it becomes state when the tick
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
// It returns an error, and posts nothing, when the post would pass ShardOptions.Outbox:
// ErrMessageTooLarge for a message larger than one may be, ErrOutboxFull for a destination whose
// messages already fill the outbox. The answer depends on the state and the limits alone, so a
// replay gives the same one. A shard without limits always posts.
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
	box, err := lookupOutbox[T](b.shard)
	if err != nil {
		return err
	}

	if b.init {
		return fmt.Errorf("%w: an Init system cannot hold Post[%s]", ErrInvalidSystem, box.entry.Type.String())
	}

	b.access.addPost(box.entry)
	b.addOut(box)
	field.Set(reflect.ValueOf(Post[T]{box: box, tx: b.shard.tx, limit: b.shard.limit}))

	return nil
}

func lookupOutbox[T any](s *Shard) (*outbox[T], error) {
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

// ackTarget is where Tick delivers an OutboxAck. It only notes the ID: the entry is removed when
// the tick commits, so an aborted tick removes nothing.
type ackTarget struct {
	shard *Shard
}

func (ackTarget) senders() Senders { return Host }

func (a ackTarget) admit(_ Identity, body any, _ int) bool {
	ack, ok := inputBody[OutboxAck](body)
	if ok {
		a.shard.acks = append(a.shard.acks, ack.ID)
	}

	return ok
}

// commitOutboxes applies the tick's acknowledgements and keeps its posts, and lists both in cs
// when it is not nil.
func (s *Shard) commitOutboxes(cs *ChangeSet) {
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

	// Each outbox listed its own in ID order; the IDs are the shard's, so one order for all.
	if cs != nil && len(s.outboxes) > 1 {
		slices.SortFunc(cs.OutboxAcked, OutboxID.Compare)
	}

	s.acks = s.acks[:0]
}

// abortOutboxes drops the tick's posts and forgets its acknowledgements.
func (s *Shard) abortOutboxes() {
	for _, box := range s.outboxes {
		box.abort()
	}

	if s.limit != nil {
		s.limit.truncate(0)
	}

	s.acks = s.acks[:0]
	s.tx.posted = 0
}

// OutboxView is read-only access to one outbox.
type OutboxView struct {
	box anyOutbox
}

// Entry returns the outbox's schema entry. Entry().Type is the message type.
func (o OutboxView) Entry() *SchemaEntry {
	return o.box.base().entry
}

// Len returns the number of messages posted and not yet acknowledged.
func (o OutboxView) Len() int {
	return o.box.size()
}

// Message returns message i, oldest first: the messages are in ID order.
func (o OutboxView) Message(i int) OutboxMessage {
	if i < 0 || i >= o.box.size() {
		panic("cardinal: OutboxView.Message: index out of range")
	}

	return o.box.message(i)
}

// OutboxSource is the part of a [StateSource] that holds outboxes. It is a separate interface so
// that a source written before outboxes existed still loads into a shard that has none. A shard
// that has an outbox loads only from a source that implements it: a source that could not say
// what the outboxes hold would silently drop messages the shard still owes.
type OutboxSource interface {
	// LoadOutbox appends the outbox's messages to into, in ID order. A source with no messages
	// for the outbox appends nothing.
	LoadOutbox(entry *SchemaEntry, into *OutboxLoader) error
}

// OutboxLoader receives one outbox's messages during Load, in ID order.
type OutboxLoader struct {
	box  anyOutbox
	tick TickNum
	last OutboxID
	err  error
}

// Entry returns the schema entry of the outbox being loaded.
func (l *OutboxLoader) Entry() *SchemaEntry {
	return l.box.base().entry
}

// Append adds a message with the given ID and destination and returns a pointer to its zero body,
// of type Entry().Type, for the caller to fill in. The pointer is valid until the next call on the
// loader.
func (l *OutboxLoader) Append(id OutboxID, to Address) unsafe.Pointer {
	l.check(id)

	return l.box.appendItem(id, to)
}

// AppendCopy adds a message whose body is copied from src, which must point at a value of type
// Entry().Type.
func (l *OutboxLoader) AppendCopy(id OutboxID, to Address, src unsafe.Pointer) {
	l.check(id)
	l.box.appendCopy(id, to, src)
}

// check notes the first ID that cannot be the next entry of a valid outbox. Load reports it.
func (l *OutboxLoader) check(id OutboxID) {
	name := l.box.base().entry.Name

	switch {
	case l.err != nil:
	case id.Tick == 0 || id.Tick > l.tick:
		l.err = fmt.Errorf("%w: outbox %s holds message %s, which no tick up to %d can have posted",
			ErrInvalidState, name, id, l.tick)
	case l.box.size() > 0 && id.Compare(l.last) <= 0:
		l.err = fmt.Errorf("%w: outbox %s holds message %s after message %s", ErrInvalidState, name, id, l.last)
	}

	l.last = id
}

// loadOutboxes replaces what every outbox holds with what src holds for it.
func (s *Shard) loadOutboxes(src StateSource) error {
	if len(s.outboxes) == 0 {
		return nil
	}

	from, ok := src.(OutboxSource)
	if !ok {
		return fmt.Errorf("%w: the shard has outboxes and the source, a %T, is not an OutboxSource",
			ErrInvalidState, src)
	}

	total := 0

	for _, box := range s.outboxes {
		box.clearItems()

		loader := OutboxLoader{box: box, tick: src.Tick()}
		if err := from.LoadOutbox(box.base().entry, &loader); err != nil {
			return err
		}

		if loader.err != nil {
			return loader.err
		}

		box.settle()

		total += box.size()
	}

	if err := s.checkOutboxIDs(total); err != nil {
		return err
	}

	if s.limit != nil {
		s.limit.recount(s.outboxes)
	}

	return nil
}

// checkOutboxIDs reports an ID two outboxes both hold. An ID is the shard's, not the outbox's: an
// acknowledgement names a message by it alone.
func (s *Shard) checkOutboxIDs(total int) error {
	if len(s.outboxes) < 2 {
		return nil
	}

	ids := make([]OutboxID, 0, total)

	for _, box := range s.outboxes {
		for i := range box.size() {
			ids = append(ids, box.message(i).ID)
		}
	}

	slices.SortFunc(ids, OutboxID.Compare)

	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			return fmt.Errorf("%w: two outboxes hold a message with ID %s", ErrInvalidState, ids[i])
		}
	}

	return nil
}
