package intershard

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/argus-labs/world-engine/world"
)

// destination is one address a shard posts to, with the durable messages waiting to go there.
type destination struct {
	addr world.Address
	// subject is where durable messages are published; liveSubject is where live messages go.
	subject     string
	liveSubject string
	// unroutable is why addr is not a shard address, when it is not. Its durable messages then go
	// to the posting shard's own dead letters.
	unroutable error

	// queue, head and running are guarded by the sender's lock. queue[head:] holds the released
	// messages in ID order; running is set while a publisher works on it.
	queue   []*outMsg
	head    int
	running bool

	// The fields below are guarded by the sender's lock too.

	// refusal is what the broker said when it refused the oldest message for good, and parked is
	// set from then until Retry or Drop: no publisher runs for a parked destination. parkedAt is
	// when it was parked.
	refusal  error
	parked   bool
	parkedAt time.Time
	// drop makes the publisher dead-letter the oldest message instead of publishing it.
	drop bool
	// recorded is set while the shard's Outbound records the destination as parked: the next
	// message the broker takes for it makes the link admit the Parking that clears the record.
	recorded bool
}

// first returns the oldest message waiting, or nil.
func (d *destination) first() *outMsg {
	if d.head == len(d.queue) {
		return nil
	}

	return d.queue[d.head]
}

// pop drops the oldest message. The queue keeps its storage: a destination that gets a few
// messages every tick allocates for them once.
func (d *destination) pop() {
	const compactAt = 64

	d.queue[d.head] = nil
	d.head++

	switch {
	case d.head == len(d.queue):
		d.queue, d.head = d.queue[:0], 0
	case d.head >= compactAt && d.head > len(d.queue)/2:
		// A queue that never runs empty would otherwise grow by everything that passes through.
		rest := copy(d.queue, d.queue[d.head:])
		clear(d.queue[rest:])
		d.queue, d.head = d.queue[:rest], 0
	}
}

// sender publishes a shard's durable posted messages, without the tick ever waiting for the
// broker.
//
// Each destination with messages to send has one publisher goroutine. It publishes the oldest,
// waits for the broker to acknowledge it and only then takes the next: a destination's messages
// reach its stream in the order they were posted, and a later one is never there without every
// earlier one, which is what lets the receiver tell a repeat by a high-water mark. A message that
// cannot be published is tried again for as long as the link runs. It is never skipped: a
// destination that cannot be reached holds up its own queue and no other.
//
// A publisher stops when its queue is empty, so an idle destination costs nothing.
type sender struct {
	// launch starts one publisher goroutine under the link's work context. Set by Recovered.
	launch func(*destination)

	mu     sync.Mutex
	closed bool // Guarded by mu; set before wg.Wait so no publisher starts concurrently with Wait.
	// done holds the IDs of the messages the broker has accepted and Committed has not returned
	// yet. accepted is its length, readable without the lock.
	done     []world.OutboxID
	accepted atomic.Int64
	// parkings holds what the shard's Outbound is to record, in the order it happened, and
	// noticed is its length, readable without the lock.
	parkings []Parking
	noticed  atomic.Int64
	// parked holds the parked destinations, by address, for Retry and Drop. stalled is its length.
	parked  map[world.Address]*destination
	stalled atomic.Int64
	// active holds every non-parked destination that currently has released messages queued or in
	// flight. wake is signalled whenever active shrinks or the sender closes, for Flush.
	active map[*destination]struct{}
	wake   chan struct{}
}

func (s *sender) signalFlush() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// notify queues a Parking for the shard. The caller holds the lock.
func (s *sender) notify(p Parking) {
	s.parkings = append(s.parkings, p)
	s.noticed.Store(int64(len(s.parkings)))
}

// takeParkings moves the Parkings waiting for the shard to dst.
func (s *sender) takeParkings(dst []Parking) []Parking {
	s.mu.Lock()
	defer s.mu.Unlock()

	dst = append(dst, s.parkings...)
	clear(s.parkings)
	s.parkings = s.parkings[:0]
	s.noticed.Store(0)

	return dst
}

// giveBackParkings returns Parkings whose tick did not commit. They go first.
func (s *sender) giveBackParkings(list []Parking) {
	if len(list) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.parkings = append(append(make([]Parking, 0, len(list)+len(s.parkings)), list...), s.parkings...)
	s.noticed.Store(int64(len(s.parkings)))
}

// enqueue hands released durable messages, in ID order, to their destinations' publishers.
func (s *sender) enqueue(l *Link, msgs []*outMsg) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, m := range msgs {
		dest := m.dest
		dest.queue = append(dest.queue, m)

		if !dest.parked && !s.closed {
			s.active[dest] = struct{}{}
		}

		l.start(dest)
	}
}

// start starts a publisher for dest unless one runs, the destination is parked or the link has
// stopped. The caller holds the sender's lock.
func (l *Link) start(dest *destination) {
	if !dest.running && !dest.parked && !l.send.closed && l.send.launch != nil {
		dest.running = true

		l.send.launch(dest)
	}
}

// ParkedDestination is a destination the link has stopped publishing to, as [Link.Parked] lists
// it.
//
// It is an alias of an unnamed struct type, which package server names as well
// (server.ParkedDestination): a Link is then a server.OperableLink, whose operations the host
// serves to operators, without either package importing the other. The two must stay the same
// type.
type ParkedDestination = struct {
	// To is the destination's address.
	To world.Address
	// Refused is the outbox ID of the message the broker refused, the oldest waiting, and Reason
	// what the broker said.
	Refused world.OutboxID
	Reason  string
	// Since is when the link parked the destination, in this process: a restart tries the message
	// again and parks the destination anew.
	Since time.Time
	// Messages and Bytes are what waits for the destination, the refused message among it, as the
	// link publishes it. A message whose tick is not durable yet is not counted.
	Messages int
	Bytes    int
}

// Parked lists the destinations the link has parked and waits on an operator for, in address
// order: each gets nothing durable until Retry or Drop. A destination the shard's Outbound still
// records and the link is trying again, after Retry or after a restart, is not listed until the
// broker refuses it again. Parked may be called from any goroutine.
func (l *Link) Parked() []ParkedDestination {
	s := &l.send

	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]ParkedDestination, 0, len(s.parked))

	for _, addr := range slices.Sorted(maps.Keys(s.parked)) {
		dest := s.parked[addr]
		p := ParkedDestination{To: addr, Since: dest.parkedAt}

		if dest.refusal != nil {
			p.Reason = dest.refusal.Error()
		}

		if m := dest.first(); m != nil {
			p.Refused = m.id
		}

		for _, m := range dest.queue[dest.head:] {
			p.Messages++
			p.Bytes += len(m.data)
		}

		out = append(out, p)
	}

	return out
}

// Retry makes the link publish to a parked destination again, beginning with the message the
// broker refused: for after the broker has been made to take it, by a larger max_payload or
// max_msg_size. If the broker still refuses it, the destination is parked again. The shard's
// Outbound keeps the record until the broker takes the message.
//
// Retry may be called from any goroutine. It returns ErrNotParked for a destination that is not.
func (l *Link) Retry(to world.Address) error {
	return l.resume(to, false)
}

// Drop gives up on the message the broker refused for a parked destination: the link publishes a
// dead letter for it to this shard's own dead-letter stream, without its body (reason
// [DeadRejected], with the broker's answer), returns its ID from Committed for AckOutbox, and goes
// on with the messages behind it. It is the one way a durable message leaves an outbox
// undelivered, and so the one gap a receiver can see in a sender's messages: an operator's
// decision, recorded in the dead letter. Until a snapshot reflects the removal, the drop is not
// durable and a crash parks the destination again.
//
// Drop may be called from any goroutine. It returns ErrNotParked for a destination that is not.
func (l *Link) Drop(to world.Address) error {
	return l.resume(to, true)
}

func (l *Link) resume(to world.Address, drop bool) error {
	s := &l.send

	s.mu.Lock()
	defer s.mu.Unlock()

	dest, ok := s.parked[to]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotParked, to)
	}

	delete(s.parked, to)
	s.stalled.Store(int64(len(s.parked)))

	dest.parked, dest.drop = false, drop
	if dest.first() != nil && !s.closed {
		s.active[dest] = struct{}{}
	}

	l.start(dest)

	l.log.Warn().Str("to", string(to)).Bool("drop", drop).Msg("an operator resumed a parked destination")

	return nil
}

// take moves up to limit accepted IDs to dst.
func (s *sender) take(dst []world.OutboxID, limit int) []world.OutboxID {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := min(limit, len(s.done))
	dst = append(dst, s.done[:n]...)
	s.done = append(s.done[:0], s.done[n:]...)
	s.accepted.Store(int64(len(s.done)))

	return dst
}

// publish sends a destination's messages until its queue is empty or the destination is parked.
// The check and the hand-off in enqueue share a lock, so enqueue either appends to a queue this
// loop will still see or starts a new publisher after this one has finished.
func (l *Link) publish(ctx context.Context, dest *destination) {
	s := &l.send

	for {
		s.mu.Lock()

		m := dest.first()
		if m == nil || ctx.Err() != nil || dest.parked {
			dest.running = false

			if m == nil || dest.parked || ctx.Err() != nil {
				delete(s.active, dest)
				s.signalFlush()
			}

			s.mu.Unlock()

			return
		}

		drop, refusal := dest.drop, dest.refusal
		s.mu.Unlock()

		var ok bool
		if drop {
			ok = l.dropOne(ctx, dest, m, refusal)
		} else {
			ok = l.publishOne(ctx, dest, m)
		}

		if !ok {
			continue
		}

		s.mu.Lock()

		dest.pop()
		dest.drop, dest.refusal = false, nil

		s.done = append(s.done, m.id)
		s.accepted.Store(int64(len(s.done)))

		if dest.recorded {
			dest.recorded = false
			s.notify(Parking{To: string(dest.addr), Resumed: true})
		}

		s.mu.Unlock()
	}
}

// publishOne publishes one durable message and reports whether the broker accepted it. It returns
// false when the link has stopped, and when the broker refused the message for good, after parking
// the destination.
func (l *Link) publishOne(ctx context.Context, dest *destination, m *outMsg) bool {
	msg := &nats.Msg{Subject: dest.subject, Data: m.data, Header: nats.Header{}}
	id := brokerID(l.opts.Address, l.history, m.id)

	if dest.unroutable != nil {
		msg.Header.Set(HeaderDeadReason, string(DeadUnroutable))
		msg.Header.Set(HeaderDeadDetail, truncateHeader(dest.unroutable.Error(), maxDeadHeaderBytes))

		id = deadPrefix + id
	}

	ack, err := l.deliver(ctx, msg, id, func(err error, attempt int) {
		l.count.pubErrors.Add(1)

		// Every power of two: a destination that is down for a day says so about seventeen times.
		if attempt&(attempt-1) == 0 {
			l.log.Warn().Err(err).Str("to", string(dest.addr)).Stringer("id", m.id).Int("attempt", attempt).
				Msg("a message for another shard was not accepted by the broker; it stays in the outbox")
		}
	}, refusedForGood)
	if err != nil {
		if !errors.Is(err, errStopped) {
			l.park(dest, m, err)
		}

		return false
	}

	l.count.published.Add(1)

	switch {
	case dest.unroutable != nil:
		l.count.unroutable.Add(1)
		l.count.dead.Add(1)
		l.log.Error().Err(dest.unroutable).Stringer("id", m.id).
			Msg("a system posted to something that is not a shard address; the message is a dead letter")
	case ack.Duplicate:
		l.count.republish.Add(1)
	}

	return true
}

// park stops publishing to a destination whose oldest message the broker refused for good, and
// queues the Parking that records it in the shard's state. The messages stay where they are.
func (l *Link) park(dest *destination, m *outMsg, refusal error) {
	s := &l.send

	s.mu.Lock()

	dest.parked, dest.refusal, dest.recorded, dest.parkedAt = true, refusal, true, time.Now()
	s.parked[dest.addr] = dest
	s.stalled.Store(int64(len(s.parked)))
	delete(s.active, dest)
	s.signalFlush()
	s.notify(Parking{
		To: string(dest.addr), Epoch: m.id.Epoch, Tick: uint64(m.id.Tick), Seq: m.id.Seq, Reason: refusal.Error(),
	})

	s.mu.Unlock()

	l.log.Error().Err(refusal).Str("to", string(dest.addr)).Stringer("id", m.id).Int("bytes", len(m.data)).
		Msg("the broker refuses a message for another shard for good; the destination is parked until an " +
			"operator calls Retry or Drop, and its messages stay in the outbox, in order")
}

// dropOne publishes the dead letter of a message an operator dropped to this shard's own
// dead-letter stream, without the body the broker refused, and reports whether the broker has it.
// It returns false only when the link has stopped.
func (l *Link) dropOne(ctx context.Context, dest *destination, m *outMsg, refusal error) bool {
	dead := &nats.Msg{Subject: deadSubject(l.self, string(l.opts.Address)), Header: nats.Header{}}
	dead.Header.Set(HeaderDeadReason, string(DeadRejected))
	dead.Header.Set(HeaderDeadDetail, truncateHeader(
		fmt.Sprintf("dropped by an operator after the broker refused %d bytes: %v", len(m.data), refusal),
		maxDeadHeaderBytes,
	))
	dead.Header.Set(HeaderDeadSubject, truncateHeader(dest.subject, maxDeadHeaderBytes))

	id := deadPrefix + brokerID(l.opts.Address, l.history, m.id)

	_, err := l.deliver(ctx, dead, id, func(err error, attempt int) {
		if attempt&(attempt-1) == 0 {
			l.log.Warn().Err(err).Int("attempt", attempt).Msg("the dead letter of a dropped message was not accepted")
		}
	}, refusedForGood)
	if err != nil {
		if errors.Is(err, errStopped) {
			return false
		}

		// Even the bodyless dead letter was refused for good; do not wedge Drop forever, and do
		// not count or log it as a published dead letter.
		l.count.dropped.Add(1)
		l.log.Error().Err(err).Str("to", string(dest.addr)).Stringer("id", m.id).
			Msg("the dead letter of a dropped message was refused for good by the broker; continuing without it")

		return true
	}

	l.count.dropped.Add(1)
	l.count.dead.Add(1)
	l.log.Error().Str("to", string(dest.addr)).Stringer("id", m.id).
		Msg("a message the broker refused was dropped by an operator and dead-lettered; the messages behind it go on")

	return true
}

// The error codes of the broker's answers that no retry changes, from nats-server's
// server/errors.json: a message larger than the stream's max_msg_size, and a header block larger
// than the broker allows.
const (
	codeMessageTooLarge jetstream.ErrorCode = 10054
	codeHeaderTooLarge  jetstream.ErrorCode = 10097
)

// refusedForGood reports whether the broker will never take a message it refused with err: it is
// larger than the connection's max_payload or the stream's max_msg_size. A full stream is not
// one of these: that is back-pressure, and the publisher waits it out.
func refusedForGood(err error) bool {
	if errors.Is(err, nats.ErrMaxPayload) {
		return true
	}

	api, ok := errors.AsType[*jetstream.APIError](err)

	return ok && (api.ErrorCode == codeMessageTooLarge || api.ErrorCode == codeHeaderTooLarge)
}

// deliver publishes msg under a broker ID until the broker acknowledges it, pausing longer after
// every failure. It returns errStopped when ctx ends first, and the broker's error when giveUp,
// if set, says no retry will change it. Every attempt has its own deadline: a publish to a broker
// that is away would otherwise wait for it to come back.
func (l *Link) deliver(
	ctx context.Context, msg *nats.Msg, id string, failed func(err error, attempt int), giveUp func(error) bool,
) (*jetstream.PubAck, error) {
	pause := l.opts.RetryMin

	// The library's own retry is turned off: the pause between attempts is decided here.
	opts := []jetstream.PublishOpt{jetstream.WithRetryAttempts(0)}
	if id != "" {
		opts = append(opts, jetstream.WithMsgID(id))
	}

	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return nil, errStopped
		}

		call, cancel := context.WithTimeout(ctx, l.opts.PublishTimeout)
		ack, err := l.js.PublishMsg(call, msg, opts...)

		cancel()

		if err == nil {
			return ack, nil
		}

		if ctx.Err() != nil {
			return nil, errStopped
		}

		failed(err, attempt)

		if giveUp != nil && giveUp(err) {
			return nil, err
		}

		if !sleep(ctx, pause) {
			return nil, errStopped
		}

		pause = min(2*pause, l.opts.RetryMax)
	}
}

// sleep waits for d and reports whether ctx is still live.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
