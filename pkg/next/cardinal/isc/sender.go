package isc

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// destination is one address a shard posts to, with the messages waiting to go there.
type destination struct {
	addr cardinal.Address
	// subject is where its messages are published.
	subject string
	// unroutable is why addr is not a shard address, when it is not. Its messages then go to the
	// posting shard's own dead letters.
	unroutable error

	// queue, head and running are guarded by the sender's lock. queue[head:] holds the released
	// messages in ID order; running is set while a publisher works on it.
	queue   []*outMsg
	head    int
	running bool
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

// sender publishes a shard's posted messages, without the tick ever waiting for the broker.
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
	// ctx ends when the link stops.
	ctx context.Context //nolint:containedctx // the publishers outlive every call that starts one

	mu sync.Mutex
	// done holds the IDs of the messages the broker has accepted and the shard has not been told
	// about yet. accepted is its length, readable without the lock.
	done     []cardinal.OutboxID
	accepted atomic.Int64
}

// enqueue hands released messages, in ID order, to their destinations' publishers.
func (s *sender) enqueue(l *Link, msgs []*outMsg) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, m := range msgs {
		dest := m.dest
		dest.queue = append(dest.queue, m)

		if !dest.running && s.ctx.Err() == nil {
			dest.running = true

			l.wg.Go(func() { l.publish(dest) })
		}
	}
}

// take moves up to limit accepted IDs to dst.
func (s *sender) take(dst []cardinal.OutboxID, limit int) []cardinal.OutboxID {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := min(limit, len(s.done))
	dst = append(dst, s.done[:n]...)
	s.done = append(s.done[:0], s.done[n:]...)
	s.accepted.Store(int64(len(s.done)))

	return dst
}

// giveBack returns IDs whose acknowledgement did not commit. They go first.
func (s *sender) giveBack(ids []cardinal.OutboxID) {
	if len(ids) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.done = append(append(make([]cardinal.OutboxID, 0, len(ids)+len(s.done)), ids...), s.done...)
	s.accepted.Store(int64(len(s.done)))
}

// publish sends a destination's messages until its queue is empty. The check and the hand-off
// in enqueue share a lock, so enqueue either appends to a queue this loop will still see or
// starts a new publisher after this one has finished.
func (l *Link) publish(dest *destination) {
	s := &l.send

	for {
		s.mu.Lock()

		m := dest.first()
		if m == nil || s.ctx.Err() != nil {
			dest.running = false
			s.mu.Unlock()

			return
		}

		s.mu.Unlock()

		if !l.publishOne(dest, m) {
			continue
		}

		s.mu.Lock()

		dest.pop()

		s.done = append(s.done, m.id)
		s.accepted.Store(int64(len(s.done)))
		s.mu.Unlock()
	}
}

// publishOne publishes one message and reports whether the broker accepted it. It returns false
// only when the link has stopped.
func (l *Link) publishOne(dest *destination, m *outMsg) bool {
	msg := &nats.Msg{Subject: dest.subject, Data: m.data, Header: nats.Header{}}
	id := brokerID(l.opts.Address, l.history, m.id)

	if dest.unroutable != nil {
		msg.Header.Set(HeaderDeadReason, string(DeadUnroutable))
		msg.Header.Set(HeaderDeadDetail, dest.unroutable.Error())

		id = deadPrefix + id
	}

	ack, ok := l.deliver(l.send.ctx, msg, id, func(err error, attempt int) {
		l.count.pubErrors.Add(1)

		// Every power of two: a destination that is down for a day says so about seventeen times.
		if attempt&(attempt-1) == 0 {
			l.log.Warn().Err(err).Str("to", string(dest.addr)).Stringer("id", m.id).Int("attempt", attempt).
				Msg("a message for another shard was not accepted by the broker; it stays in the outbox")
		}
	})
	if !ok {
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

// deliver publishes msg under a broker ID until the broker acknowledges it, pausing longer after
// every failure. It returns false when ctx ends first. Every attempt has its own deadline: a
// publish to a broker that is away would otherwise wait for it to come back.
func (l *Link) deliver(
	ctx context.Context, msg *nats.Msg, id string, failed func(err error, attempt int),
) (*jetstream.PubAck, bool) {
	pause := l.opts.RetryMin

	// The library's own retry is turned off: the pause between attempts is decided here.
	opts := []jetstream.PublishOpt{jetstream.WithRetryAttempts(0)}
	if id != "" {
		opts = append(opts, jetstream.WithMsgID(id))
	}

	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return nil, false
		}

		call, cancel := context.WithTimeout(ctx, l.opts.PublishTimeout)
		ack, err := l.js.PublishMsg(call, msg, opts...)

		cancel()

		if err == nil {
			return ack, true
		}

		if ctx.Err() != nil {
			return nil, false
		}

		failed(err, attempt)

		if !sleep(ctx, pause) {
			return nil, false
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
