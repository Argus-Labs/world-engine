// The link runs on goroutines of its own, outside the tick: its channels, selects and timers
// decide only when a message is published, read or acknowledged, and the tick sees what arrived
// through Admit alone, whose inputs the journal records.
//
//world:allow nondet the link's own goroutines run outside the tick; the tick sees only Admit

package intershard

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/metric"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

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
	// immediately and drains ackCtx as far as Close's ctx allows.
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

// Close stops the link. Already-settled dead letters and broker acknowledgements are drained
// first as far as ctx allows; if ctx ends before that drain finishes, Close cancels the
// acknowledger's in-flight work and returns an error wrapping ctx.Err(). Unpublished messages stay
// in the outboxes and unacknowledged deliveries stay in the stream (delivered again at the next
// start and found repeats), though an incomplete drain before ctx ends leaves non-owed dead
// letters (such as unhandled commands) unpublished.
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

	// Bound the acknowledger drain by ctx only so an in-flight bury() finishes if the broker
	// recovers within ctx and unblocks immediately if ctx ends first.
	stopAck := context.AfterFunc(ctx, l.ackCancel)

	var drainErr error

	select {
	case <-l.acks.done:
		if !l.acks.drained.Load() && ctx.Err() != nil {
			drainErr = fmt.Errorf("isc: close: %w", ctx.Err())
		}
	case <-ctx.Done():
		l.ackCancel()

		drainErr = fmt.Errorf("isc: close: %w", ctx.Err())
	}

	stopAck()

	if err := l.stop(ctx); err != nil {
		return err
	}

	return drainErr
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
