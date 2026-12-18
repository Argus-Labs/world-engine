package world

import (
	"cmp"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Outbox sends messages of one type to other shards, in two classes. Create one with [NewOutbox]
// inside a [Factory]. Either way a message is encoded when it is sent, so reusing the value
// afterwards changes nothing queued.
//
// SendLive is at most once: the message is in the tick's [ChangeSet.LiveOutbox] and the host hands
// it to its link right after the commit. It is not state and has no [OutboxID].
//
// PostDurable is at least once: the message is state from the commit of the tick that posted it
// until the host acknowledges it with [World.AckOutbox]. It is in snapshots, the tick asks for one
// ([TickResult.SnapshotNeeded]), and the host releases the message only once a snapshot that holds
// it is durable. A reset of the run never drops it: the message is owed to another shard, not to
// the run.
type Outbox[T any] struct {
	s *outboxStore
}

// NewOutbox registers an outbox of T under the wire name name.
func NewOutbox[T any](reg *Registry, name string) Outbox[T] {
	entry := register[T](reg, name, KindOutbox, nil)
	w := reg.w
	s := &outboxStore{w: w, entry: entry}

	if w.byName[name] == entry {
		w.outboxes = append(w.outboxes, s)
	}

	return Outbox[T]{s: s}
}

// SendLive sends msg to the shard at to, at most once, when the tick commits.
func (o Outbox[T]) SendLive(ctx *Context, to Address, msg T) {
	s := o.s
	w := s.w
	ctx.w.checkWritable("Outbox.SendLive")

	payload := encodeScratch(w, s.entry, &msg)
	w.live = append(w.live, LiveMessage{To: to, Entry: s.entry, Payload: payload, Value: w.valueOf(s.entry, payload)})
}

// PostDurable posts msg to the shard at to, at least once. The message's ID is
// {Epoch: the stream epoch, Tick: ctx.Tick, Seq: its number among the tick's posts}.
//
// It returns an error, and posts nothing, when the post would pass [OutboxLimits]:
// [ErrMessageTooLarge] for a message larger than one may be, [ErrOutboxFull] for a destination
// whose messages already fill the outboxes. A world without limits always posts.
func (o Outbox[T]) PostDurable(ctx *Context, to Address, msg T) error {
	s := o.s
	w := s.w
	w.checkWritable("Outbox.PostDurable")

	payload := encode(s.entry, nil, &msg)

	if w.limit != nil {
		if err := w.limit.admit(s.entry, to, len(payload)); err != nil {
			return err
		}
	}

	id := w.nextOutboxID(ctx.Tick)
	s.items = append(s.items, outboxItem{id: id, to: to, payload: payload})
	w.durable = append(w.durable, OutboxMessage{
		ID: id, To: to, Entry: s.entry, Payload: payload, Value: w.valueOf(s.entry, payload),
	})
	w.snapshotNeeded = true

	return nil
}

// OutboxID identifies a durable message among everything its shard has posted: the stream epoch
// it was posted in, the tick that posted it, and its number among that tick's posts, counted from
// 0 across every outbox. IDs order lexicographically by (Epoch, Tick, Seq), the order the messages
// were posted in. A restored message keeps the ID it was posted under; a host bumps the stream
// epoch whenever it recovers from a snapshot, so ticks that run again mint strictly higher IDs.
type OutboxID struct {
	Epoch uint64
	Tick  TickNum
	Seq   uint32
}

// String returns the ID as "<epoch>/<tick>/<seq>".
func (id OutboxID) String() string {
	return strconv.FormatUint(id.Epoch, 10) + "/" + strconv.FormatUint(uint64(id.Tick), 10) + "/" +
		strconv.FormatUint(uint64(id.Seq), 10)
}

// Compare orders IDs by epoch, then tick, then sequence number.
func (id OutboxID) Compare(other OutboxID) int {
	return cmp.Or(cmp.Compare(id.Epoch, other.Epoch), cmp.Compare(id.Tick, other.Tick), cmp.Compare(id.Seq, other.Seq))
}

// ParseOutboxID parses the text String returns.
func ParseOutboxID(s string) (OutboxID, error) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return OutboxID{}, errorf(ErrInvalidOutboxID, "%q is not <epoch>/<tick>/<seq>", s)
	}

	epoch, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return OutboxID{}, errorf(ErrInvalidOutboxID, "epoch %q", parts[0])
	}

	tick, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return OutboxID{}, errorf(ErrInvalidOutboxID, "tick %q", parts[1])
	}

	seq, err := strconv.ParseUint(parts[2], 10, 32)
	if err != nil {
		return OutboxID{}, errorf(ErrInvalidOutboxID, "sequence number %q", parts[2])
	}

	return OutboxID{Epoch: epoch, Tick: TickNum(tick), Seq: uint32(seq)}, nil
}

// LiveMessage is one message sent with SendLive, as a [ChangeSet] lists it.
type LiveMessage struct {
	To    Address
	Entry *SchemaEntry
	// Payload is the message encoded with its type's codec.
	Payload []byte
	// Value is a copy of the message, set only when no codec is bound for its type.
	Value any
}

// OutboxMessage is one durable message, as a [ChangeSet] and a [StateView] hand it out.
type OutboxMessage struct {
	ID    OutboxID
	To    Address
	Entry *SchemaEntry
	// Payload is the message encoded with its type's codec.
	Payload []byte
	// Value is a copy of the message, set only when no codec is bound for its type. A
	// [StateView] leaves it unset.
	Value any
}

// Posted is a durable message of type T with its ID and destination, for tests and tools.
type Posted[T any] struct {
	ID   OutboxID
	To   Address
	Body T
}

// PostedOf returns the durable messages of type T a ChangeSet lists, in posting order.
func PostedOf[T any](changes ChangeSet) []Posted[T] {
	goType := reflect.TypeFor[T]()

	var out []Posted[T]

	for _, msg := range changes.DurableOutbox {
		if msg.Entry.Type == goType {
			out = append(out, Posted[T]{ID: msg.ID, To: msg.To, Body: decode[T](msg.Entry, msg.Payload)})
		}
	}

	return out
}

// SentOf returns the live messages of type T a ChangeSet lists, in sending order, with their
// destinations.
func SentOf[T any](changes ChangeSet) []Posted[T] {
	goType := reflect.TypeFor[T]()

	var out []Posted[T]

	for _, msg := range changes.LiveOutbox {
		if msg.Entry.Type == goType {
			out = append(out, Posted[T]{To: msg.To, Body: decode[T](msg.Entry, msg.Payload)})
		}
	}

	return out
}

// OutboxOf returns what the outbox of T holds: the durable messages posted and not yet
// acknowledged, oldest first. It returns nil when T is not a registered outbox.
func OutboxOf[T any](w *World) []Posted[T] {
	entry := w.byType[reflect.TypeFor[T]()]
	if entry == nil || entry.Kind != KindOutbox {
		return nil
	}

	var out []Posted[T]

	for _, s := range w.outboxes {
		if s.entry != entry {
			continue
		}

		for _, item := range s.items {
			out = append(out, Posted[T]{ID: item.id, To: item.to, Body: decode[T](entry, item.payload)})
		}
	}

	return out
}

// AckOutbox removes the durable messages with the given IDs: their destinations have them. An ID
// the outboxes do not hold is ignored, so a host may acknowledge again whenever it is unsure. The
// removed IDs are listed in the next tick's [ChangeSet.OutboxAcked]. It must be called between
// ticks, and panics from inside one.
func (w *World) AckOutbox(ids ...OutboxID) {
	if w.busy {
		panic("world: AckOutbox called from inside a tick")
	}

	for _, id := range ids {
		for _, s := range w.outboxes {
			if s.remove(id) {
				w.acked = append(w.acked, id)
				break
			}
		}
	}
}

// SetStreamEpoch sets the epoch durable messages are posted in from now on. A host sets it at
// boot, higher than any epoch it used before whenever the state was restored from a snapshot, so
// that ticks run again after a crash never mint an ID a receiver has already seen. It is state:
// [StateView] holds it and [World.Load] restores it.
func (w *World) SetStreamEpoch(epoch uint64) {
	w.streamEpoch = epoch
}

// StreamEpoch returns the epoch durable messages are posted in.
func (w *World) StreamEpoch() uint64 {
	return w.streamEpoch
}

// nextOutboxID returns the ID of the next durable post at tick. Posts are numbered from 0 within
// one epoch and tick, across every outbox.
func (w *World) nextOutboxID(tick TickNum) OutboxID {
	id := OutboxID{Epoch: w.streamEpoch, Tick: tick}
	if last := w.lastPost; w.posted && last.Epoch == id.Epoch && last.Tick == id.Tick {
		id.Seq = last.Seq + 1
	}

	w.lastPost, w.posted = id, true

	return id
}

// outboxItem is one durable message.
type outboxItem struct {
	id      OutboxID
	to      Address
	payload []byte
}

// outboxStore holds one outbox's durable messages, in ID order.
type outboxStore struct {
	w     *World
	entry *SchemaEntry
	items []outboxItem
}

func (s *outboxStore) remove(id OutboxID) bool {
	i, found := slices.BinarySearchFunc(s.items, id, func(item outboxItem, id OutboxID) int {
		return item.id.Compare(id)
	})
	if !found {
		return false
	}

	if s.w.limit != nil {
		s.w.limit.release(s.items[i].to, len(s.items[i].payload))
	}

	s.items = slices.Delete(s.items, i, i+1)

	return true
}

func (s *outboxStore) message(i int) OutboxMessage {
	item := &s.items[i]
	return OutboxMessage{ID: item.id, To: item.to, Entry: s.entry, Payload: item.payload}
}
