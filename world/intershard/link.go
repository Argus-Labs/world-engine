package intershard

import (
	"context"
	"fmt"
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

// inboundType is a type a message from another shard may name.
type inboundType struct {
	kind  world.Kind
	typ   reflect.Type
	codec *wire.RowCodec
	// shards is set for a command or input that accepts shards as senders.
	shards bool
}

// outMsg is one durable posted message on its way to the broker.
type outMsg struct {
	id world.OutboxID
	to world.Address
	// data is the envelope.
	data []byte
	// dest is where the message goes. It is nil until the message is released.
	dest *destination
}

// Link carries one shard's messages to other shards and theirs to it: durable messages
// ([world.Outbox.PostDurable]) exactly once in effect, and live messages ([world.Outbox.SendLive])
// at most once immediately on commit. See the package documentation, and DESIGN.md for why that
// holds.
//
// The host calls New, then Recovered once, then for every tick Admit, the tick and Committed
// (passing returned acked IDs to World.AckOutbox), with Durable whenever a snapshot is fsynced on
// disk, and Flush followed by Close at shutdown. Those calls come from the goroutine that drives
// the shard, never concurrently. Stats, Parked, Retry, and Drop may be called from any goroutine.
// No tick-loop call waits for the broker.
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
	poisoned   map[string]struct{}
	liveSub    *nats.Subscription
	workCancel context.CancelFunc
	ackCancel  context.CancelFunc
	// drain is closed by Close: the acknowledger then finishes what it holds and stops.
	drain chan struct{}

	// The fields below belong to the goroutine that drives the shard.

	// tick is the last committed tick and durable the last one known snapshotted on disk.
	tick    world.TickNum
	durable world.TickNum
	// waiting holds, in ID order, the durable posted messages whose tick is not durable yet.
	waiting []*outMsg
	// unacked is every durable message the outboxes hold; order lists them in ID order from
	// orderHead on, with the ones already acknowledged still in it until they reach the front.
	unacked   map[world.OutboxID]struct{}
	order     []world.OutboxID
	orderHead int
	// routes caches where each address game code posted or sent to leads.
	routes map[world.Address]*destination
	// liveBuf is scratch storage for encoding live envelopes in Committed.
	liveBuf []byte
	// batch is what the last Admit added, until its Committed.
	batch admitted
	// carry holds durable deliveries a tick that never committed gave back, or returned owed dead
	// letters. They go before the queue, from carryHead on.
	carry     []*delivery
	carryHead int
	// pending holds the marks the batch raises. They join marks when the tick commits.
	pending map[markKey]world.OutboxID
	// markTick holds, for each sender mark in marks, the tick at which that mark committed.
	markTick map[markKey]world.TickNum
	// owed is a copy of Inbox.Owed as of the last committed tick.
	owed map[owedID]Debt
	// settled holds durable deliveries waiting for their required tick to be durable.
	settled   []settledAt
	settleBuf []settledAt
	acksReady []settledAt
	// ackBuf is scratch storage for the acked OutboxIDs returned by Committed.
	ackBuf []world.OutboxID
	// releaseAtCommit makes the link publish what a tick posted as soon as it commits. It is the
	// bug the durability test exists to catch, and only that test sets it.
	releaseAtCommit bool

	// The fields below are shared with the link's goroutines.

	wg sync.WaitGroup
	// mu guards marks, which the reader reads and Committed writes.
	mu    sync.Mutex
	marks map[markKey]world.OutboxID
	// queue carries durable deliveries from the reader to Admit, in stream order.
	queue chan *delivery
	// liveQueue carries at-most-once live deliveries from the NATS live subscription to Admit.
	liveQueue chan liveDelivery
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
		log:       opts.Log.With().Str("component", "isc").Str("shard", string(opts.Address)).Logger(),
		epoch:     opts.Catalog.Epoch(),
		schema:    hash[:],
		inbound:   make(map[string]*inboundType),
		unacked:   make(map[world.OutboxID]struct{}),
		routes:    make(map[world.Address]*destination),
		pending:   make(map[markKey]world.OutboxID),
		markTick:  make(map[markKey]world.TickNum),
		owed:      make(map[owedID]Debt),
		marks:     make(map[markKey]world.OutboxID),
		queue:     make(chan *delivery, opts.QueueSize),
		liveQueue: make(chan liveDelivery, opts.QueueSize),
		drain:     make(chan struct{}),
	}
	l.acks.wake = make(chan struct{}, 1)
	l.acks.idle = make(chan struct{}, 1)
	l.send.parked = make(map[world.Address]*destination)
	l.send.active = make(map[*destination]struct{})
	l.send.wake = make(chan struct{}, 1)

	return l, nil
}

// Recovered starts the link on a shard after snapshot restore and restore hooks, before the first
// Admit. It reads the marks from the shard's [Inbox] and every durable message still in the
// outboxes, and starts publishing those whose tick is at most durable.
//
// history is this shard's durable identity (random non-zero uint64 in host.json, constant across
// restarts; see [ErrHistory]). durable is the restored snapshot tick (0 on fresh boot). poisoned
// lists broker message IDs from halt.json to dead-letter with [DeadPanicked] instead of
// re-admitting their commands.
func (l *Link) Recovered(sim *world.World, history uint64, durable world.TickNum, poisoned []string) error {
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

	if err := l.loadMarks(sim, sim.TickNum()); err != nil {
		return err
	}

	l.poisoned = make(map[string]struct{}, len(poisoned))
	for _, id := range poisoned {
		if id != "" {
			l.poisoned[id] = struct{}{}
		}
	}

	sub, err := l.opts.Conn.Subscribe(liveSubject(l.self, ">"), l.onLiveMsg)
	if err != nil {
		return fmt.Errorf("isc: subscribe live inbox: %w", err)
	}

	if err := l.register(); err != nil {
		_ = sub.Unsubscribe()

		return fmt.Errorf("isc: register metrics: %w", err)
	}

	l.liveSub = sub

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
	// posted, which is ID order (Epoch, Tick, Seq).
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
		Int("poisoned", len(l.poisoned)).Msg("inter-shard link started")

	return nil
}

// recallParked reads the destinations the shard's Outbound records as parked. Each is tried again,
// once its messages are released: a broker that takes the message clears the record, and one that
// still refuses it parks the destination again. A record with no message left behind it is cleared
// at once.
func (l *Link) recallParked(sim *world.World) {
	outbound := outboundOf(sim)
	if len(outbound.Parked) == 0 {
		return
	}

	waiting := make(map[world.Address]bool, len(l.waiting))
	for _, m := range l.waiting {
		waiting[m.to] = true
	}

	l.send.mu.Lock()
	defer l.send.mu.Unlock()

	for to, parked := range outbound.Parked {
		addr := world.Address(to)

		l.log.Warn().Str("to", to).Uint64("epoch", parked.Epoch).Uint64("tick", parked.Tick).
			Uint32("seq", parked.Seq).Str("reason", parked.Reason).
			Msg("the shard's state records this destination as parked; trying it again")

		if !waiting[addr] {
			l.send.notify(Parking{To: to, Resumed: true})

			continue
		}

		l.route(addr).recorded = true
	}
}

// bind finds the codec of every type another shard may name and verifies every outbox has a bound
// wire codec.
func (l *Link) bind(sim *world.World) error {
	schema := sim.Schema()
	if !HasState(schema) {
		return ErrNoState
	}

	for i := range schema {
		entry := &schema[i]

		in := &inboundType{kind: entry.Kind, typ: entry.Type}
		l.inbound[entry.Name] = in

		if entry.Kind != world.KindCommand && entry.Kind != world.KindInput && entry.Kind != world.KindOutbox {
			continue
		}

		bound, ok := l.opts.Catalog.ByType(entry.Type)
		if !ok {
			return fmt.Errorf("%w: it does not hold %s", ErrNotBound, entry.Name)
		}

		if entry.Kind == world.KindOutbox {
			if entry.Codec() == nil {
				return fmt.Errorf("%w: no wire codec bound on world for %s", ErrNotBound, entry.Name)
			}

			continue
		}

		in.codec, in.shards = bound.Codec, entry.Senders&world.Shards != 0
	}

	return nil
}

// post takes note of durable messages the outboxes hold, in ID order: the ones a tick just posted,
// or the ones found in Recovered. Their payloads are copied into the envelope now, because
// ChangeSet slices are reused by the next tick.
//
// The envelopes of one call share a buffer and their records an array, so a tick that posts
// allocates twice however many messages it posts. Both are let go when the last of them has been
// published.
func (l *Link) post(msgs []world.OutboxMessage) {
	if len(msgs) == 0 {
		return
	}

	// Room for an envelope's own fields: tags, lengths, the history, the ID, the epoch and the
	// schema hash. A guess that is too low costs an allocation and nothing else.
	const overhead = 96

	size := 0

	for i := range msgs {
		size += overhead + len(l.opts.Address) + len(msgs[i].To) + len(msgs[i].Entry.Name) + len(msgs[i].Payload)
	}

	var (
		buf     = make([]byte, 0, size)
		records = make([]outMsg, len(msgs))
	)

	for i := range msgs {
		msg := &msgs[i]
		start := len(buf)

		buf = appendEnvelope(buf, l.opts.Address, l.history, msg, l.epoch, l.schema)

		// The capacity is cut to the length, so that nothing can append into the next envelope.
		records[i] = outMsg{id: msg.ID, to: msg.To, data: buf[start:len(buf):len(buf)]}

		l.waiting = append(l.waiting, &records[i])
		l.unacked[msg.ID] = struct{}{}
		l.order = append(l.order, msg.ID)
	}

	l.count.posted.Add(uint64(len(msgs)))
}

// publishLive immediately publishes a live (at-most-once) message over core NATS without waiting
// for a snapshot or entering the durable outbox.
func (l *Link) publishLive(msg *world.LiveMessage) {
	dest := l.route(msg.To)
	if dest.unroutable != nil {
		l.count.liveDropped.Add(1)
		l.log.Warn().Err(dest.unroutable).Str("to", string(msg.To)).Str("type", msg.Entry.Name).
			Msg("dropping live message addressed to an invalid shard address")

		return
	}

	l.liveBuf = appendLiveEnvelope(l.liveBuf[:0], l.opts.Address, msg, l.epoch, l.schema)

	if err := l.opts.Conn.Publish(dest.liveSubject, l.liveBuf); err != nil {
		l.count.liveDropped.Add(1)
		l.log.Warn().Err(err).Str("to", string(msg.To)).Str("type", msg.Entry.Name).
			Msg("failed to publish live inter-shard message")

		return
	}

	l.count.liveSent.Add(1)
}

// release hands the waiting durable messages posted up to the given tick to their publishers.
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

// route returns where messages posted or sent to addr go.
func (l *Link) route(addr world.Address) *destination {
	if dest, ok := l.routes[addr]; ok {
		return dest
	}

	dest := &destination{addr: addr}

	to, err := parseAddress(addr)
	if err == nil {
		dest.subject = inboxSubject(to, l.opts.Address)
		dest.liveSubject = liveSubject(to, l.opts.Address)
	} else {
		// Game code posted to something that is not a shard address. Durable messages can never be
		// delivered, and left alone they would sit in the outbox for ever: they go to this shard's
		// own dead letters and are then acknowledged like any other.
		dest.subject, dest.unroutable = deadSubject(l.self, string(l.opts.Address)), err
	}

	l.routes[addr] = dest

	return dest
}

// gauge publishes how many durable messages the outboxes hold and the tick of the oldest.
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

// Committed runs right after tick commit, before snapshot encode for that tick. replies are the
// replies to the inputs Admit appended, in Admit order.
//
// Committed immediately publishes res.Changes.LiveOutbox (at most once), stages
// res.Changes.DurableOutbox (waiting for Durable), raises marks and tracks durable inbound
// deliveries settled at res.Tick (waiting for Durable), and returns newly broker-confirmed
// durable OutboxIDs for the host to pass to [world.World.AckOutbox].
func (l *Link) Committed(res *world.TickResult, replies []world.Reply) []world.OutboxID {
	if l.shard == nil {
		return nil
	}

	l.tick = res.Tick
	l.count.tick.Store(uint64(res.Tick))

	changes := &res.Changes

	var acked []world.OutboxID

	if l.send.accepted.Load() > 0 {
		l.ackBuf = l.send.take(l.ackBuf[:0], l.opts.MaxAcksPerTick)
		slices.SortFunc(l.ackBuf, world.OutboxID.Compare)
		acked = l.ackBuf

		for _, id := range acked {
			delete(l.unacked, id)
		}

		l.count.ackDone.Add(uint64(len(acked)))
	}

	if l.batch.empty() && len(changes.LiveOutbox) == 0 && len(changes.DurableOutbox) == 0 &&
		len(changes.OutboxAcked) == 0 && len(acked) == 0 {
		return nil
	}

	for _, id := range changes.OutboxAcked {
		delete(l.unacked, id)
	}

	for i := range changes.LiveOutbox {
		l.publishLive(&changes.LiveOutbox[i])
	}

	if !l.batch.empty() {
		l.settle(res.Tick, replies)
	}

	l.post(changes.DurableOutbox)

	if l.releaseAtCommit {
		l.release(res.Tick)
	}

	if len(acked) > 0 || len(changes.OutboxAcked) > 0 || len(changes.DurableOutbox) > 0 {
		l.gauge()
	}

	return acked
}

// Durable fires monotonically once a snapshot >= through is fsynced on disk. It releases pending
// durable outbox posts with id.Tick <= through to their publishers and releases broker
// acknowledgements for inbound durable deliveries settled at tick <= through.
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

	l.acksReady = l.acksReady[:0]
	kept := l.settled[:0]

	for _, s := range l.settled {
		if s.tick <= through {
			l.acksReady = append(l.acksReady, s)
		} else {
			kept = append(kept, s)
		}
	}

	clear(l.settled[len(kept):])
	l.settled = kept

	if len(l.acksReady) > 0 {
		l.acks.push(l.acksReady)
		clear(l.acksReady)
		l.acksReady = l.acksReady[:0]
	}
}

// Flush drains released durable outbound posts (excluding parked destinations) and pending
// inbound broker acknowledgements / dead letters during graceful shutdown until ctx expires.
func (l *Link) Flush(ctx context.Context) error {
	if l.shard == nil || l.workCancel == nil {
		return nil
	}

	if err := l.waitSenders(ctx); err != nil {
		return fmt.Errorf("isc: flush: %w", err)
	}

	if err := l.waitAcks(ctx); err != nil {
		return fmt.Errorf("isc: flush: %w", err)
	}

	if l.opts.Conn.IsConnected() {
		if err := l.opts.Conn.FlushWithContext(ctx); err != nil {
			return fmt.Errorf("isc: flush: %w", err)
		}
	}

	return nil
}

func (l *Link) waitSenders(ctx context.Context) error {
	for {
		l.send.mu.Lock()
		done := len(l.send.active) == 0 || l.send.closed
		l.send.mu.Unlock()

		if done {
			return nil
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		select {
		case <-l.send.wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (l *Link) waitAcks(ctx context.Context) error {
	for {
		l.acks.mu.Lock()
		done := len(l.acks.ready) == 0 && !l.acks.inFlight
		l.acks.mu.Unlock()

		if done {
			return nil
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		select {
		case <-l.acks.idle:
		case <-l.acks.done:
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Close tears down broker subscriptions and goroutines after Flush. Already-settled dead letters
// and broker acknowledgements not yet drained are drained first as far as ctx allows; if ctx ends
// before that drain finishes, Close cancels the acknowledger's in-flight work and returns an error
// wrapping ctx.Err().
func (l *Link) Close(ctx context.Context) error {
	if l.unregister != nil {
		_ = l.unregister.Unregister()
		l.unregister = nil
	}

	if l.liveSub != nil {
		_ = l.liveSub.Unsubscribe()
		l.liveSub = nil
	}

	if l.workCancel == nil {
		return nil
	}

	// Stop the reader and publishers right away: no further tick will admit or acknowledge their
	// work.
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
	l.send.signalFlush()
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
		// Every link context is already cancelled; give goroutines a brief grace to unwind
		// cleanly.
		grace := time.NewTimer(min(l.opts.PublishTimeout, time.Second))
		defer grace.Stop()

		select {
		case <-done:
		case <-grace.C:
		}

		return fmt.Errorf("isc: close: %w", ctx.Err())
	}
}
