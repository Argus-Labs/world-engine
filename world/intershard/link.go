// The link runs on goroutines of its own, outside the tick: its channels, selects and timers
// decide only when a message is published, read or acknowledged, and the tick sees what arrived
// through Admit alone, whose inputs the journal records.
//
//world:allow nondet the link's own goroutines run outside the tick; the tick sees only Admit

package intershard

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/metric"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

var (
	// ErrOptions reports options a link cannot be built from.
	ErrOptions = errors.New("isc: invalid options")
	// ErrNoModule reports a shard whose manifest lacks [Module]: without it nothing records what
	// the shard has taken, and a message delivered twice would be applied twice.
	ErrNoModule = errors.New("isc: the shard's manifest does not include intershard.Module()")
	// ErrHistory reports a history number of zero. The host draws a random non-zero number when
	// it starts a journal from nothing and keeps it with the journal; zero means it did neither.
	ErrHistory = errors.New("isc: history must not be zero")
	// ErrStarted reports a second call to Recovered.
	ErrStarted = errors.New("isc: Recovered has already run")
	// ErrNotBound reports a catalog that was not bound to the shard the link was given.
	ErrNotBound = errors.New("isc: the catalog was not bound to this shard")
	// ErrState reports an Inbox the link cannot read: it was not written by this module.
	ErrState = errors.New("isc: the shard's Inbox is not valid")
	// ErrNotParked reports a Retry or a Drop for a destination the link has not parked.
	ErrNotParked = errors.New("isc: the destination is not parked")
)

// Defaults for the zero Options.
const (
	DefaultMaxInboundPerTick = 256
	DefaultMaxAcksPerTick    = 1024
	DefaultQueueSize         = 1024
	DefaultMaxAckPending     = 4096
	DefaultPublishTimeout    = 5 * time.Second
	DefaultRetryMin          = 20 * time.Millisecond
	DefaultRetryMax          = 2 * time.Second
	DefaultFetchWait         = time.Second
	DefaultAckWait           = 5 * time.Minute
	DefaultDuplicates        = 2 * time.Minute
	DefaultDeadMaxBytes      = 256 << 20
)

// Options configures a [Link].
type Options struct {
	// Address is the address of the shard the link belongs to: "<project>.<shard>".
	Address world.Address
	// Conn is the NATS connection, with JetStream enabled on the server. The link does not close
	// it. A *micro.Client's embedded connection is one.
	Conn *nats.Conn
	// Catalog is the shard's bound wire catalog: message bodies are encoded and decoded with it.
	Catalog *wire.Catalog
	// TickRate is the shard's tick rate, which turns the age of the oldest outbox message from
	// ticks into time. Zero means world.DefaultTickRate.
	TickRate int
	// Log receives the link's log. The zero value discards it.
	Log zerolog.Logger
	// Meter is where the link's metrics are registered. Nil means the global meter provider.
	Meter metric.Meter

	// MaxInboundPerTick is how many messages from other shards one tick may take, and
	// MaxAcksPerTick how many acknowledgements. What is over waits for the next tick, in order.
	MaxInboundPerTick int
	MaxAcksPerTick    int
	// QueueSize is how many deliveries may wait for the tick loop. When the queue is full the
	// reader stops pulling: the broker holds the rest.
	QueueSize int
	// MaxAckPending is how many deliveries the broker lets wait for their acknowledgement, which
	// comes only when their tick is durable.
	MaxAckPending int
	// PublishTimeout bounds every call to the broker. RetryMin and RetryMax bound the pause
	// between attempts, which doubles from one to the other.
	PublishTimeout time.Duration
	RetryMin       time.Duration
	RetryMax       time.Duration
	// FetchWait is how long one pull waits for messages. A reader notices a reconnect or a stop
	// within it.
	FetchWait time.Duration
	// AckWait is how long the broker waits for an acknowledgement before it delivers again,
	// which makes the reader start over. It bounds how long a lost acknowledgement stays lost.
	AckWait time.Duration

	// Duplicates is the inbox stream's duplicate window, at least 100ms. The broker drops a
	// republish inside it; correctness does not depend on it.
	Duplicates time.Duration
	// Replicas is the number of replicas of the shard's streams. Zero means one.
	Replicas int
	// MaxBytes limits the inbox stream. When it is full the broker refuses new messages and the
	// senders hold them in their outboxes. Zero means no limit.
	MaxBytes int64
	// DeadMaxBytes limits the dead-letter stream, which drops its oldest messages when full.
	// Zero means DefaultDeadMaxBytes; a negative number means no limit.
	DeadMaxBytes int64
}

func (o *Options) normalize() error {
	switch {
	case o.Conn == nil:
		return fmt.Errorf("%w: no NATS connection", ErrOptions)
	case o.Catalog == nil:
		return fmt.Errorf("%w: no catalog", ErrOptions)
	case o.TickRate < 0 || o.TickRate > world.MaxTickRate:
		return fmt.Errorf("%w: TickRate must be between 0 and %d", ErrOptions, world.MaxTickRate)
	case o.MaxInboundPerTick < 0 || o.MaxAcksPerTick < 0 || o.QueueSize < 0 ||
		o.MaxAckPending < 0 || o.Replicas < 0 || o.MaxBytes < 0:
		return fmt.Errorf("%w: counts, limits and replicas cannot be negative", ErrOptions)
	case o.PublishTimeout < 0 || o.RetryMin < 0 || o.RetryMax < 0 || o.FetchWait < 0 || o.AckWait < 0:
		return fmt.Errorf("%w: durations cannot be negative", ErrOptions)
	case o.Duplicates != 0 && o.Duplicates < 100*time.Millisecond:
		return fmt.Errorf("%w: a duplicate window is at least 100ms", ErrOptions)
	}

	orDefault(&o.TickRate, world.DefaultTickRate)
	orDefault(&o.MaxInboundPerTick, DefaultMaxInboundPerTick)
	orDefault(&o.MaxAcksPerTick, DefaultMaxAcksPerTick)
	orDefault(&o.QueueSize, DefaultQueueSize)
	orDefault(&o.MaxAckPending, DefaultMaxAckPending)
	orDefault(&o.PublishTimeout, DefaultPublishTimeout)
	orDefault(&o.RetryMin, DefaultRetryMin)
	orDefault(&o.RetryMax, DefaultRetryMax)
	orDefault(&o.FetchWait, DefaultFetchWait)
	orDefault(&o.AckWait, DefaultAckWait)
	orDefault(&o.Duplicates, DefaultDuplicates)
	orDefault(&o.Replicas, 1)

	if o.DeadMaxBytes == 0 {
		o.DeadMaxBytes = DefaultDeadMaxBytes
	}

	o.RetryMax = max(o.RetryMax, o.RetryMin)

	return nil
}

func orDefault[T int | time.Duration](v *T, fallback T) {
	if *v == 0 {
		*v = fallback
	}
}

// inboundType is a type a message from another shard may name.
type inboundType struct {
	kind  world.Kind
	typ   reflect.Type
	codec *wire.RowCodec
	// shards is set for a command that accepts shards as senders.
	shards bool
}

// outMsg is one posted message on its way to the broker.
type outMsg struct {
	id world.OutboxID
	to world.Address
	// data is the envelope.
	data []byte
	// dest is where the message goes. It is nil until the message is released.
	dest *destination
}

// admitted is what one Admit added to a tick's inputs.
type admitted struct {
	// acks are the acknowledgements, which come first among the inputs, one input each.
	acks []world.OutboxID
	// items are the deliveries the Admit dealt with, in order. One with inputs set has that many
	// inputs after the acknowledgements: the command and its signal, or the signal alone.
	items []*delivery
	// batch is set when the Admit added a Batch, after the deliveries' inputs, because it added a
	// command.
	batch bool
	// parkings are the Parking signals, the last of the inputs.
	parkings []Parking
}

func (a *admitted) empty() bool {
	return len(a.acks) == 0 && len(a.items) == 0 && len(a.parkings) == 0
}

// owedID names a message whose dead letter Inbox records as owed.
type owedID struct {
	key markKey
	id  world.OutboxID
}

// settledAt is a delivery and the tick whose commit settled it.
type settledAt struct {
	tick world.TickNum
	d    *delivery
}

// Link carries one shard's messages to other shards and theirs to it, each exactly once in
// effect. See the package documentation, and DESIGN.md for why that holds.
//
// The host calls New, then Recovered once, then for every tick Admit, the tick and Committed,
// with Durable whenever the journal's synced watermark has moved, and Close at the end. Those
// calls come from the goroutine that drives the shard, never concurrently. Stats may be called
// from anywhere. No call waits for the broker.
type Link struct {
	opts Options
	log  zerolog.Logger
	js   jetstream.JetStream
	self route
	// epoch and schema are the sender's lock, for the envelope.
	epoch  uint32
	schema []byte

	// The fields below are set by Recovered and constant afterwards.
	shard      *world.World
	history    uint64
	inbound    map[string]*inboundType
	outbound   map[reflect.Type]*wire.RowCodec
	workCancel context.CancelFunc
	ackCancel  context.CancelFunc
	// drain is closed by Close: the acknowledger then finishes what it holds and stops.
	drain chan struct{}

	// The fields below belong to the goroutine that drives the shard.

	// tick is the last committed tick and durable the last one known synced.
	tick    world.TickNum
	durable world.TickNum
	// waiting holds, in ID order, the posted messages whose tick is not durable yet.
	waiting []*outMsg
	// unacked is every message the outboxes hold; order lists them in ID order from orderHead on,
	// with the ones already acknowledged still in it until they reach the front.
	unacked   map[world.OutboxID]struct{}
	order     []world.OutboxID
	orderHead int
	// routes caches where each address a system posted to leads.
	routes map[world.Address]*destination
	// batch is what the last Admit added, until its Committed.
	batch admitted
	// ackBodies are the bodies of the batch's acknowledgements. A tick copies what an input's body
	// points at and keeps no pointer, so the next Admit uses them again.
	ackBodies []world.OutboxAck
	// carry holds deliveries a tick that never committed gave back, or returned owed dead letters.
	// They go before the queue, from carryHead on.
	carry     []*delivery
	carryHead int
	// pending holds the marks the batch raises. They join marks when the tick commits.
	pending map[markKey]world.OutboxID
	// owed is a copy of Inbox.Owed as of the last committed tick.
	owed map[owedID]Debt
	// batchBody is the body of the Batch input.
	batchBody Batch
	// settled holds, in tick order, the deliveries waiting for their tick to be durable.
	settled []settledAt
	// releaseAtCommit makes the link publish what a tick posted as soon as it commits. It is the
	// bug the durability test exists to catch, and only that test sets it.
	releaseAtCommit bool

	// The fields below are shared with the link's goroutines.

	wg sync.WaitGroup
	// mu guards marks, which the reader reads and Committed writes.
	mu    sync.Mutex
	marks map[markKey]world.OutboxID
	// queue carries deliveries from the reader to Admit, in stream order.
	queue chan *delivery
	// session numbers the reader's sessions. A delivery of an earlier one is dropped.
	session atomic.Uint64
	send    sender
	acks    acknowledger
	// returned brings deliveries whose owed dead letter is published back to the tick loop.
	returned returned
	count    counters
	// unregister removes the metrics callback.
	unregister metric.Registration
}

// New returns a link for the shard at opts.Address. It starts nothing: Recovered does.
func New(opts Options) (*Link, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}

	self, err := parseAddress(opts.Address)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}

	js, err := jetstream.New(opts.Conn)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}

	hash := opts.Catalog.SchemaHash()

	l := &Link{
		opts: opts, js: js, self: self,
		log:   opts.Log.With().Str("component", "isc").Str("shard", string(opts.Address)).Logger(),
		epoch: opts.Catalog.Epoch(), schema: hash[:],
		inbound:  make(map[string]*inboundType),
		outbound: make(map[reflect.Type]*wire.RowCodec),
		unacked:  make(map[world.OutboxID]struct{}),
		routes:   make(map[world.Address]*destination),
		pending:  make(map[markKey]world.OutboxID),
		owed:     make(map[owedID]Debt),
		marks:    make(map[markKey]world.OutboxID),
		queue:    make(chan *delivery, opts.QueueSize),
		drain:    make(chan struct{}),
	}
	l.acks.wake = make(chan struct{}, 1)
	l.send.parked = make(map[world.Address]*destination)

	return l, nil
}

// Recovered starts the link on a shard that its journal has recovered and that stands between
// ticks. It reads the marks from the shard's Inbox and every message still in the outboxes,
// which are the ones that may not have reached the broker, and starts publishing those whose
// tick is at most durable. history names the life of the shard's journal: see ErrHistory.
func (l *Link) Recovered(sim *world.World, history uint64, durable world.TickNum) error {
	switch {
	case l.shard != nil:
		return ErrStarted
	case sim == nil:
		return fmt.Errorf("%w: no shard", ErrOptions)
	case history == 0:
		return ErrHistory
	}

	if err := l.bind(sim); err != nil {
		return err
	}

	if err := l.loadMarks(sim); err != nil {
		return err
	}

	if err := l.register(); err != nil {
		return fmt.Errorf("isc: register metrics: %w", err)
	}

	// Separate lifecycle contexts for reader/publishers vs acknowledger: Close cancels workCtx
	// immediately and drains ackCtx under PublishTimeout.
	workCtx, workCancel := context.WithCancel(context.Background())
	ackCtx, ackCancel := context.WithCancel(context.Background())
	l.workCancel, l.ackCancel = workCancel, ackCancel
	l.send.launch = func(dest *destination) { l.wg.Go(func() { l.publish(workCtx, dest) }) }
	l.acks.done = make(chan struct{})

	l.shard, l.history = sim, history
	l.tick, l.durable = sim.TickNum(), durable
	l.count.tick.Store(uint64(l.tick))

	// The outboxes hold their messages by type; the publishers need them in the order they were
	// posted, which is ID order.
	var held []world.OutboxMessage

	view := sim.View()
	for i := range view.Outboxes() {
		box := view.Outbox(i)
		for j := range box.Len() {
			held = append(held, box.Message(j))
		}
	}

	slices.SortFunc(held, func(a, b world.OutboxMessage) int { return a.ID.Compare(b.ID) })

	l.post(held)
	l.recallParked(sim)
	l.release(durable)
	l.gauge()

	l.wg.Go(func() { l.read(workCtx) })
	l.wg.Go(func() { l.acknowledge(ackCtx) })

	l.log.Info().Uint64("history", history).Uint64("tick", uint64(l.tick)).
		Int("outbox", len(l.unacked)).Int("senders", len(l.marks)).Int("dead_letters_owed", len(l.owed)).
		Msg("inter-shard link started")

	return nil
}

// recallParked reads the destinations the shard's Outbound records as parked. Each is tried again,
// once its messages are released: a broker that takes the message clears the record, and one
// that still refuses it parks the destination again. A record with no message left behind it is
// cleared at once.
func (l *Link) recallParked(sim *world.World) {
	outbound, _ := world.GetSingleton[Outbound](sim)
	if outbound.Parked.Len() == 0 {
		return
	}

	waiting := make(map[world.Address]bool, len(l.waiting))
	for _, m := range l.waiting {
		waiting[m.to] = true
	}

	l.send.mu.Lock()
	defer l.send.mu.Unlock()

	for to, parked := range outbound.Parked.All() {
		addr := world.Address(to)

		l.log.Warn().Str("to", to).Uint64("tick", parked.Tick).Uint32("seq", parked.Seq).Str("reason", parked.Reason).
			Msg("the shard's state records this destination as parked; trying it again")

		if !waiting[addr] {
			l.send.notify(Parking{To: to, Resumed: true})

			continue
		}

		l.route(addr).recorded = true
	}
}

// bind finds the codec of every type the shard posts and of every type another shard may name.
func (l *Link) bind(sim *world.World) error {
	var module bool

	schema := sim.Schema()
	for i := range schema {
		entry := &schema[i]

		if entry.Type == reflect.TypeFor[Arrived]() {
			module = entry.Kind == world.KindSignal && entry.External && entry.From&world.Host != 0
		}

		in := &inboundType{kind: entry.Kind, typ: entry.Type}
		l.inbound[entry.Name] = in

		if entry.Kind != world.KindCommand && entry.Kind != world.KindOutbox {
			continue
		}

		bound, ok := l.opts.Catalog.ByType(entry.Type)
		if !ok {
			return fmt.Errorf("%w: it does not hold %s", ErrNotBound, entry.Name)
		}

		if entry.Kind == world.KindOutbox {
			l.outbound[entry.Type] = bound.Codec

			continue
		}

		in.codec, in.shards = bound.Codec, entry.From&world.Shards != 0
	}

	if _, ok := world.GetSingleton[Inbox](sim); !ok || !module {
		return ErrNoModule
	}

	return nil
}

// loadMarks replaces the link's copies of the marks and of the dead letters owed with what the
// shard's Inbox holds.
func (l *Link) loadMarks(sim *world.World) error {
	inbox, _ := world.GetSingleton[Inbox](sim)

	marks := make(map[markKey]world.OutboxID)

	for text, mark := range inbox.Marks.All() {
		key, ok := parseMarkKey(text)
		if !ok {
			return fmt.Errorf("%w: mark %q", ErrState, text)
		}

		marks[key] = mark.ID()
	}

	if err := l.loadOwed(inbox); err != nil {
		return err
	}

	l.mu.Lock()
	l.marks = marks
	l.mu.Unlock()

	return nil
}

// loadOwed replaces the link's copy of the dead letters owed with what inbox holds.
func (l *Link) loadOwed(inbox Inbox) error {
	clear(l.owed)

	for text, debt := range inbox.Owed.All() {
		key, id, ok := parseOwedKey(text)
		if !ok {
			return fmt.Errorf("%w: owed dead letter %q", ErrState, text)
		}

		l.owed[owedID{key: key, id: id}] = debt
	}

	l.count.owed.Store(int64(len(l.owed)))

	return nil
}

// taken reports whether the message with this ID from this sender is at or below the sender's
// mark as of the last committed tick. The reader calls it; a true answer never becomes false.
func (l *Link) taken(key markKey, id world.OutboxID) bool {
	l.mu.Lock()
	mark := l.marks[key]
	l.mu.Unlock()

	return id.Compare(mark) <= 0
}

// post takes note of messages the outboxes hold, in ID order: the ones a tick just posted, or
// the ones found in Recovered. Their bodies are read now, because they are valid only until the
// next tick.
//
// The envelopes of one call share a buffer and their records an array, so a tick that posts
// allocates twice however many messages it posts. Both are let go when the last of them has
// been published.
func (l *Link) post(msgs []world.OutboxMessage) {
	if len(msgs) == 0 {
		return
	}

	// Room for an envelope's own fields: tags, lengths, the history, the ID, the epoch and the
	// schema hash. A guess that is too low costs an allocation and nothing else.
	const overhead = 96

	size := 0

	for i := range msgs {
		entry := msgs[i].Entry
		size += overhead + len(l.opts.Address) + len(msgs[i].To) + len(entry.Name) + int(entry.Type.Size())
	}

	var (
		buf     = make([]byte, 0, size)
		records = make([]outMsg, len(msgs))
	)

	for i := range msgs {
		msg := &msgs[i]
		start := len(buf)

		buf = appendEnvelope(buf, l.opts.Address, l.history, msg, l.outbound[msg.Entry.Type], l.epoch, l.schema)

		// The capacity is cut to the length, so that nothing can append into the next envelope.
		records[i] = outMsg{id: msg.ID, to: msg.To, data: buf[start:len(buf):len(buf)]}

		l.waiting = append(l.waiting, &records[i])
		l.unacked[msg.ID] = struct{}{}
		l.order = append(l.order, msg.ID)
	}

	l.count.posted.Add(uint64(len(msgs)))
}

// release hands the waiting messages posted up to the given tick to their publishers.
func (l *Link) release(through world.TickNum) {
	n := 0
	for n < len(l.waiting) && l.waiting[n].id.Tick <= through {
		n++
	}

	if n == 0 {
		return
	}

	for _, m := range l.waiting[:n] {
		m.dest = l.route(m.to)
	}

	l.send.enqueue(l, l.waiting[:n])
	l.count.released.Add(uint64(n))

	rest := copy(l.waiting, l.waiting[n:])
	clear(l.waiting[rest:])
	l.waiting = l.waiting[:rest]
}

// route returns where messages posted to addr go.
func (l *Link) route(addr world.Address) *destination {
	if dest, ok := l.routes[addr]; ok {
		return dest
	}

	dest := &destination{addr: addr}

	to, err := parseAddress(addr)
	if err == nil {
		dest.subject = inboxSubject(to, l.opts.Address)
	} else {
		// A system posted to something that is not a shard address. The message can never be
		// delivered, and left alone it would sit in the outbox for ever: it goes to this shard's
		// own dead letters and is then acknowledged like any other.
		dest.subject, dest.unroutable = deadSubject(l.self, string(l.opts.Address)), err
	}

	l.routes[addr] = dest

	return dest
}

// gauge publishes how many messages the outboxes hold and the tick of the oldest.
func (l *Link) gauge() {
	for l.orderHead < len(l.order) {
		if _, held := l.unacked[l.order[l.orderHead]]; held {
			break
		}

		l.orderHead++
	}

	var oldest world.TickNum
	if l.orderHead < len(l.order) {
		oldest = l.order[l.orderHead].Tick
	}

	// Compact l.order both when the acknowledged prefix dominates and when a single old unacked
	// message (e.g., a parked or down destination) pins orderHead while later messages to healthy
	// destinations are acknowledged behind it.
	const compactMin = 1024

	live := len(l.order) - l.orderHead
	switch {
	case live == 0:
		l.order, l.orderHead = l.order[:0], 0
	case live > max(4*len(l.unacked), compactMin):
		kept := l.order[:0]
		for _, id := range l.order[l.orderHead:] {
			if _, held := l.unacked[id]; held {
				kept = append(kept, id)
			}
		}

		l.order, l.orderHead = kept, 0
	case l.orderHead > len(l.order)/2:
		l.order = append(l.order[:0], l.order[l.orderHead:]...)
		l.orderHead = 0
	}

	l.count.depth.Store(int64(len(l.unacked)))
	l.count.oldest.Store(uint64(oldest))
}

// Admit appends the inputs the link wants in the next tick to dst and returns it: an OutboxAck
// for every message the broker has accepted, and for every message from another shard that is
// above its sender's mark, its command and the Arrived signal that raises the mark. A message
// at or below the mark is a repeat and adds nothing.
//
// The bodies of those inputs are pointers to values the link owns. They are for the tick that
// comes next and are valid until the following Admit, as world.Input allows: a tick copies
// what a body points at and keeps no pointer.
func (l *Link) Admit(dst []world.Input) []world.Input {
	if l.shard == nil {
		return dst
	}

	// A tick that never committed, because the shard halted, left its batch behind. Nothing of
	// it happened: it is offered again, in the same order.
	if !l.batch.empty() {
		l.giveBack()
	}

	if l.send.accepted.Load() > 0 {
		dst = l.admitAcks(dst)
	}

	// Dead letters the broker now has, whose debts a tick can forget. Their order among the
	// deliveries does not matter: a Buried signal moves no mark.
	if l.returned.count.Load() > 0 {
		l.carry = l.returned.take(l.carry)
	}

	if l.carryHead < len(l.carry) || len(l.queue) > 0 {
		dst = l.admitDeliveries(dst)
	}

	if l.send.noticed.Load() > 0 {
		l.batch.parkings = l.send.takeParkings(l.batch.parkings[:0])

		for i := range l.batch.parkings {
			dst = append(dst, world.Input{Sender: world.HostIdentity, Body: &l.batch.parkings[i]})
		}
	}

	return dst
}

func (l *Link) giveBack() {
	l.send.giveBack(l.batch.acks)
	l.send.giveBackParkings(l.batch.parkings)

	for _, d := range l.batch.items {
		d.inputs = 0
		if d.priorVerdict != 0 {
			d.verdict, d.priorVerdict = d.priorVerdict, 0
			d.owed, d.dead, d.detail = false, "", ""
		}
	}

	tail := l.carry[l.carryHead:]
	merged := make([]*delivery, 0, len(l.batch.items)+len(tail))
	merged = append(merged, l.batch.items...)
	merged = append(merged, tail...)
	l.carry, l.carryHead = merged, 0
	l.batch = admitted{}

	clear(l.pending)
}

func (l *Link) admitAcks(dst []world.Input) []world.Input {
	l.batch.acks = l.send.take(l.batch.acks[:0], l.opts.MaxAcksPerTick)

	l.ackBodies = slices.Grow(l.ackBodies[:0], len(l.batch.acks))[:len(l.batch.acks)]

	for i, id := range l.batch.acks {
		l.ackBodies[i] = world.OutboxAck{ID: id}
		dst = append(dst, world.Input{Sender: world.HostIdentity, Body: &l.ackBodies[i]})
	}

	l.count.ackIn.Add(uint64(len(l.batch.acks)))

	return dst
}

// next returns the next delivery for the tick loop, or nil when none waits.
func (l *Link) next() *delivery {
	if l.carryHead < len(l.carry) {
		d := l.carry[l.carryHead]
		l.carry[l.carryHead] = nil
		l.carryHead++

		if l.carryHead == len(l.carry) {
			l.carry, l.carryHead = l.carry[:0], 0
		}

		return d
	}

	select {
	case d := <-l.queue:
		return d
	default:
		return nil
	}
}

func (l *Link) admitDeliveries(dst []world.Input) []world.Input {
	// The budget is in messages taken. What a tick looks at is bounded too, so that a long run
	// of repeats cannot hold the tick up.
	const lookFactor = 4

	budget, look := l.opts.MaxInboundPerTick, lookFactor*l.opts.MaxInboundPerTick
	session := l.session.Load()

	for budget > 0 && look > 0 {
		d := l.next()
		if d == nil {
			break
		}

		look--

		// The session that delivered it has ended, so its place in the stream's order is not
		// known any more. It is not acknowledged and comes again.
		if d.session != session {
			l.count.stale.Add(1)

			continue
		}

		l.batch.items = append(l.batch.items, d)

		switch d.verdict {
		case verdictSkip:
			continue
		case verdictRepeat:
			l.owes(d)

			continue
		case verdictBuried:
			dst = append(dst, world.Input{Sender: world.HostIdentity, Seq: d.stream, Body: d.buried})
			d.inputs++
			budget--

			continue
		case verdictTake, verdictMark:
		}

		mark, raised := l.pending[d.key]
		if !raised {
			mark = l.marks[d.key]
		}

		if d.id.Compare(mark) <= 0 {
			d.priorVerdict = d.verdict
			d.verdict = verdictRepeat
			l.owes(d)

			continue
		}

		l.pending[d.key] = d.id

		if d.verdict == verdictTake {
			dst = append(dst, world.Input{Sender: d.sender, Seq: d.stream, Body: d.body})
			d.inputs++
			l.batch.batch = true
		}

		dst = append(dst, world.Input{Sender: world.HostIdentity, Seq: d.stream, Body: d.signal})
		d.inputs++
		budget--
	}

	// The Batch goes last, so that the replies to the deliveries' inputs keep their places.
	if l.batch.batch {
		dst = append(dst, world.Input{Sender: world.HostIdentity, Body: &l.batchBody})
	}

	return dst
}

// owes notes, for a repeat, whether Inbox owes its dead letter: the tick that took it lost its
// command, and the process ended before a tick forgot the debt. The dead letter then goes out
// again, under the broker ID it had, before the message is acknowledged.
func (l *Link) owes(d *delivery) {
	debt, owed := l.owed[owedID{key: d.key, id: d.id}]
	if !owed {
		return
	}

	d.owed, d.dead = true, DeadReason(debt.Reason)
	d.detail = fmt.Sprintf("owed since tick %d of this shard, which took the message and lost its command", debt.Tick)
}

// Committed reports the result of the tick that ran the inputs of the last Admit. replies are
// the replies to those inputs, in the order Admit appended them. The link notes which messages
// were acknowledged out of the outboxes and which the tick posted, raises its copy of the marks,
// and settles every delivery of the batch at this tick: its broker acknowledgement goes out
// once Durable has covered it.
func (l *Link) Committed(res *world.TickResult, replies []world.Reply) {
	if l.shard == nil {
		return
	}

	l.tick = res.Tick
	l.count.tick.Store(uint64(res.Tick))

	changes := &res.Changes
	if l.batch.empty() && len(changes.Outbox) == 0 && len(changes.OutboxAcked) == 0 {
		return
	}

	for _, id := range changes.OutboxAcked {
		delete(l.unacked, id)
	}

	l.count.ackDone.Add(uint64(len(changes.OutboxAcked)))

	if !l.batch.empty() {
		l.settle(res.Tick, replies)
	}

	l.post(changes.Outbox)

	if l.releaseAtCommit {
		l.release(res.Tick)
	}

	l.gauge()
}

// settle closes the batch of the tick that just committed.
func (l *Link) settle(tick world.TickNum, replies []world.Reply) {
	l.checkAcks()

	cur := replyCursor{replies: replies, at: len(l.batch.acks)}
	intact := true

	// debts is set when the tick may have changed Inbox.Owed: it took messages whose commands it
	// lost, or forgot debts.
	debts := false

	for _, d := range l.batch.items {
		ok, owes := l.settleOne(d, &cur)
		intact, debts = intact && ok, debts || owes

		l.settled = append(l.settled, settledAt{tick: tick, d: d})
	}

	// The Batch's reply says nothing the deliveries' replies do not: in a tick run again without
	// its commands it is internal, like theirs.
	if l.batch.batch {
		cur.next()
	}

	for range l.batch.parkings {
		if r := cur.next(); r == nil || !r.OK() {
			l.log.Error().Uint64("tick", uint64(tick)).Msg("the shard refused a Parking signal")
		}
	}

	l.raiseMarks()

	// The shard refused an Arrived signal, or the host passed other replies than the batch's.
	// Either way the copy of the marks may be ahead of the state: read the state.
	if !intact {
		l.log.Error().Uint64("tick", uint64(tick)).Int("replies", len(replies)).
			Msg("the replies to the link's inputs are not the ones expected; reading the marks from state")

		if err := l.loadMarks(l.shard); err != nil {
			l.log.Error().Err(err).Msg("the marks cannot be read from state")
		}

		l.markDebts()
	} else if debts {
		l.readDebts()
	}

	clear(l.batch.items)
	clear(l.batch.parkings)
	l.batch.acks, l.batch.items, l.batch.batch = l.batch.acks[:0], l.batch.items[:0], false
	l.batch.parkings = l.batch.parkings[:0]
}

// replyCursor walks the replies to the link's inputs in the order Admit appended them.
type replyCursor struct {
	replies []world.Reply
	at      int
}

// next returns the next reply, or nil when there is none.
func (c *replyCursor) next() *world.Reply {
	if c.at >= len(c.replies) {
		return nil
	}

	c.at++

	return &c.replies[c.at-1]
}

// settleOne reads the replies to one delivery's inputs. It reports whether its signal was
// accepted, and whether the tick may have changed the dead letters Inbox owes because of it.
func (l *Link) settleOne(d *delivery, cur *replyCursor) (bool, bool) {
	debts := false

	if d.inputs == 2 {
		l.judge(d, cur.next())
		debts = d.dead == DeadAborted
	}

	switch {
	case d.inputs == 0:
		if d.verdict == verdictRepeat {
			l.count.duplicates.Add(1)
		}

		return true, debts
	case d.verdict == verdictBuried:
		debts = true
	default:
		l.count.admitted.Add(1)
	}

	r := cur.next()

	return r != nil && r.OK(), debts
}

// readDebts reads Inbox.Owed after a tick that changed it, and marks the batch's deliveries whose
// dead letters it now records as owed.
func (l *Link) readDebts() {
	inbox, _ := world.GetSingleton[Inbox](l.shard)
	if err := l.loadOwed(inbox); err != nil {
		l.log.Error().Err(err).Msg("the dead letters owed cannot be read from state")

		return
	}

	l.markDebts()
}

// markDebts marks the deliveries of the batch whose dead letters Inbox records as owed. One that
// is not recorded, which a tick that lost its commands always records, is dead-lettered and
// acknowledged as before the debts existed.
func (l *Link) markDebts() {
	for _, d := range l.batch.items {
		if d.dead == DeadAborted {
			_, d.owed = l.owed[owedID{key: d.key, id: d.id}]
		}
	}
}

// checkAcks looks at the acknowledgements of the batch after their tick. One that removed
// nothing is sent again: the message is still in the outbox, and still owed.
func (l *Link) checkAcks() {
	for _, id := range l.batch.acks {
		if _, held := l.unacked[id]; held {
			l.log.Error().Stringer("id", id).Msg("an outbox acknowledgement removed nothing; sending it again")
			l.send.giveBack([]world.OutboxID{id})
		}
	}
}

// raiseMarks makes the marks the batch raised the reader's too, now that their tick has committed.
func (l *Link) raiseMarks() {
	if len(l.pending) == 0 {
		return
	}

	l.mu.Lock()
	maps.Copy(l.marks, l.pending)
	l.mu.Unlock()

	clear(l.pending)
}

// judge reads the reply to an inbound command. The sender is never told: a reply goes nowhere
// in this version. A reply that is not ok is logged and counted, and one that says no system
// saw the command makes the message a dead letter.
func (l *Link) judge(d *delivery, reply *world.Reply) {
	if reply == nil {
		return
	}

	if reply.OK() {
		l.count.applied.Add(1)

		return
	}

	l.count.notOK.Add(1)

	switch reply.Code {
	case world.CodeInternal:
		// The journal ran the tick again without its commands because a system panicked. The
		// mark moved all the same, and the module recorded the dead letter as owed in the same
		// tick: see Batch.
		if errors.Is(reply.Err, world.ErrTickAborted) {
			d.dead = DeadAborted
		}
	case world.CodeUnhandled:
		d.dead = DeadUnhandled
	case world.CodeForbidden, world.CodeUnknown:
		d.dead = DeadRefused
	case world.CodeOK, world.CodeRejected:
	}

	if d.dead != "" {
		d.detail = string(reply.Code) + ": " + reply.Message
	}

	l.log.Warn().Str("from", d.key.sender).Str("type", d.typ).Stringer("id", d.id).
		Str("code", string(reply.Code)).Str("message", reply.Message).AnErr("cause", reply.Err).
		Str("dead", string(d.dead)).Msg("a message from another shard was not accepted")
}

// Durable reports that every tick up to and including through is synced to the journal's
// storage. It is what lets a message leave: the posts of those ticks go to their publishers, and
// the deliveries those ticks settled are acknowledged to the broker.
func (l *Link) Durable(through world.TickNum) {
	if l.shard == nil || through <= l.durable {
		return
	}

	l.durable = through

	if len(l.waiting) > 0 {
		l.release(through)
	}

	if len(l.settled) == 0 {
		return
	}

	n := 0
	for n < len(l.settled) && l.settled[n].tick <= through {
		n++
	}

	if n == 0 {
		return
	}

	l.acks.push(l.settled[:n])

	rest := copy(l.settled, l.settled[n:])
	clear(l.settled[rest:])
	l.settled = l.settled[:rest]
}

// Close stops the link. Acknowledgements the broker is already owed are sent first, as far as
// ctx allows; a message whose acknowledgement does not go out is delivered again at the next
// start and found a repeat. Nothing is lost by closing: what is not published is still in the
// outboxes, and what is not acknowledged is still in the stream.
func (l *Link) Close(ctx context.Context) error {
	if l.unregister != nil {
		_ = l.unregister.Unregister()
		l.unregister = nil
	}

	if l.workCancel == nil {
		return nil
	}

	// Stop the reader and publishers right away: no further tick will admit or acknowledge their work.
	l.stopWork()
	close(l.drain)

	// Bound any in-flight dead-letter retry or final drain flush by PublishTimeout and ctx alike.
	drainTimer := time.AfterFunc(l.opts.PublishTimeout, l.ackCancel)
	stopAck := context.AfterFunc(ctx, l.ackCancel)

	select {
	case <-l.acks.done:
	case <-ctx.Done():
	}

	drainTimer.Stop()
	stopAck()

	return l.stop(ctx)
}

// stopWork prevents new publisher goroutines from starting and cancels the reader and publishers.
func (l *Link) stopWork() {
	l.send.mu.Lock()
	l.send.closed = true
	l.send.mu.Unlock()

	if l.workCancel != nil {
		l.workCancel()
	}
}

// stop ends the link's goroutines and waits for them.
func (l *Link) stop(ctx context.Context) error {
	l.stopWork()

	if l.ackCancel != nil {
		l.ackCancel()
	}

	l.workCancel, l.ackCancel = nil, nil

	done := make(chan struct{})

	go func() {
		l.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		// Every link context is already cancelled; give goroutines a brief grace to unwind cleanly.
		grace := time.NewTimer(min(l.opts.PublishTimeout, time.Second))
		defer grace.Stop()

		select {
		case <-done:
		case <-grace.C:
		}

		return fmt.Errorf("isc: close: %w", ctx.Err())
	}
}
