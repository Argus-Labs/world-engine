package intershard

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/argus-labs/world-engine/world"
)

// consumerName is the name of the one consumer of a shard's inbox stream.
const consumerName = "inbox"

// fetchBatch is how many messages one pull asks for.
const fetchBatch = 256

// DeadReason says why a durable message was dead-lettered instead of applied.
type DeadReason string

// Reasons a durable message becomes a dead letter.
const (
	// DeadMalformed: the bytes are not a valid durable envelope.
	DeadMalformed DeadReason = "malformed envelope"
	// DeadSender: the envelope names another sender than the subject it arrived on.
	DeadSender DeadReason = "sender mismatch"
	// DeadMisrouted: the envelope is addressed to another shard.
	DeadMisrouted DeadReason = "not addressed to this shard"
	// DeadUnknownType: the receiver has no type of that wire name.
	DeadUnknownType DeadReason = "unknown type"
	// DeadNotCommand: the receiver has a type of that name and it is neither a command nor an
	// input.
	DeadNotCommand DeadReason = "not a command"
	// DeadForbidden: the command or input does not accept shards as senders.
	DeadForbidden DeadReason = "sender not allowed"
	// DeadUndecodable: the body is not a valid encoding of the command or input.
	DeadUndecodable DeadReason = "undecodable body"
	// DeadPanicked: the message's broker ID was recorded in halt.json after a tick panicked and
	// passed to [Link.Recovered] in poisoned.
	DeadPanicked DeadReason = "tick panicked"
	// DeadUnhandled: no typed reader visited the command.
	DeadUnhandled DeadReason = "unhandled"
	// DeadRefused: the shard refused the input as forbidden or unknown.
	DeadRefused DeadReason = "refused by the shard"
	// DeadUnroutable: game code posted to something that is not a shard address.
	DeadUnroutable DeadReason = "unroutable address"
	// DeadRejected: the broker refused a posted message for good, and an operator dropped it
	// ([Link.Drop]). The dead letter is in the posting shard's own stream and has no body.
	DeadRejected DeadReason = "rejected by the broker"
)

// deadPrefix starts the broker ID of a dead letter, so that it never collides with the ID of
// the message it was.
const deadPrefix = "dead/"

// maxDeadHeaderBytes bounds each diagnostic header on a dead letter so an untrusted envelope or
// long error message cannot trip NATS's header size limit (code 10097) and wedge dead-lettering.
const maxDeadHeaderBytes = 2048

// verdict is what the reader decided to do with a durable delivery.
type verdict uint8

const (
	// verdictTake: admit the command or input and its Arrived input.
	verdictTake verdict = iota + 1
	// verdictMark: the message cannot be applied and is already a dead letter. Admit Arrived
	// alone, so that the mark passes it.
	verdictMark
	// verdictRepeat: the message is at or below its sender's mark. Admit nothing.
	verdictRepeat
	// verdictSkip: the message has no sender and ID that can be trusted, and is already a dead
	// letter. Admit nothing and move no mark.
	verdictSkip
	// verdictBuried: the message is at or below its sender's mark, Inbox owes its dead letter,
	// and the broker has that dead letter now. Admit Buried alone.
	verdictBuried
)

// delivery is one durable message from JetStream on its way through the link.
type delivery struct {
	// session is the reader's session that delivered it, and stream its sequence in the stream.
	session uint64
	stream  uint64
	msg     jetstream.Msg
	verdict verdict
	// priorVerdict records the reader's verdict when Admit tentatively converts a delivery to
	// verdictRepeat, so giveBack restores it cleanly if the tick fails to commit.
	priorVerdict verdict

	key      markKey
	id       world.OutboxID
	brokerID string
	typ      string
	sender   world.Identity
	// body points at the decoded command/input and signal at the Arrived that goes with it.
	body   any
	signal *Arrived

	// inputs is how many inputs Admit appended for it.
	inputs int
	// dead is set by Committed when the tick showed that the message cannot be applied, and by
	// Admit for a repeat whose dead letter Inbox owes: its dead letter is published before its
	// acknowledgement.
	dead   DeadReason
	detail string
	// owed is set when Inbox records that dead letter as owed. The delivery then goes back to the
	// tick loop once the broker has the dead letter, as verdictBuried, and is acknowledged after
	// the tick that admitted its Buried input is durable.
	owed     bool
	owedTick world.TickNum
	// buried is the Buried input of a verdictBuried delivery.
	buried *Buried
}

// liveDelivery is one at-most-once message from the core NATS live subscription.
type liveDelivery struct {
	from   string
	typ    string
	sender world.Identity
	body   any
}

var (
	errReconnected = errors.New("the connection to the broker was lost and made again")
	errOutOfOrder  = errors.New("a delivery was not the next message of the stream")
	errStopped     = errors.New("the link stopped")
)

// read runs sessions until the link stops.
func (l *Link) read(ctx context.Context) {
	pause := l.opts.RetryMin

	for ctx.Err() == nil {
		before := l.count.received.Load()

		err := l.runSession(ctx)
		if ctx.Err() != nil {
			return
		}

		// A session that read something got somewhere: the next one starts at once.
		if l.count.received.Load() != before {
			pause = l.opts.RetryMin
		}

		l.log.Warn().Err(err).Dur("pause", pause).
			Msg("the inbox reader lost its place; starting over at the oldest unacknowledged message")

		if !sleep(ctx, pause) {
			return
		}

		pause = min(2*pause, l.opts.RetryMax)
	}
}

// runSession reads the shard's inbox stream from its oldest message on, in stream order, until
// something breaks that order or the link stops.
//
// A session is the unit of "in order". The stream is a work queue: it holds what has not been
// acknowledged, and a consumer of one always starts at the oldest message. Deleting the consumer
// and creating it again therefore puts the reader back at the oldest unacknowledged message,
// with nothing skipped, however the last session ended. Within the session every delivery must
// be a first delivery and the next in the consumer's count; anything else means a message went
// missing between the broker and the link or is being delivered again behind newer ones, and
// the only safe answer to either is to start over.
func (l *Link) runSession(ctx context.Context) error {
	// Everything an earlier session queued is now of unknown position: Admit drops it.
	session := l.session.Add(1)
	l.count.sessions.Add(1)

	reconnects := l.opts.Conn.Stats().Reconnects

	cons, err := l.openInbox(ctx)
	if err != nil {
		return err
	}

	// last is the consumer's count of the last delivery: the next must be one more.
	var last uint64

	for ctx.Err() == nil {
		// A message the broker sent while the connection was down is counted as delivered and is
		// not sent again before AckWait. At the end of the stream nothing would show it missing.
		if l.opts.Conn.Stats().Reconnects != reconnects {
			return errReconnected
		}

		batch, err := cons.Fetch(fetchBatch, jetstream.FetchMaxWait(l.opts.FetchWait))
		if err != nil {
			return fmt.Errorf("pull: %w", err)
		}

		msgs := batch.Messages()

		for msg, more := nextOf(ctx, msgs); more; msg, more = nextOf(ctx, msgs) {
			if err := l.receive(ctx, msg, session, last); err != nil {
				return err
			}

			last++
		}

		if err := batch.Error(); err != nil && !errors.Is(err, nats.ErrTimeout) {
			return fmt.Errorf("pull: %w", err)
		}
	}

	return errStopped
}

// nextOf returns the next message of a batch, and false when the batch is over or the link
// stops: a reader that waited for the batch to run out would hold Close up for as long.
func nextOf(ctx context.Context, msgs <-chan jetstream.Msg) (jetstream.Msg, bool) {
	select {
	case msg, more := <-msgs:
		return msg, more
	case <-ctx.Done():
		return nil, false
	}
}

// receive checks that msg is the delivery after the one the consumer counted as last, decides
// what to do with it and queues it for the tick loop.
func (l *Link) receive(ctx context.Context, msg jetstream.Msg, session, last uint64) error {
	meta, err := msg.Metadata()
	if err != nil {
		return fmt.Errorf("delivery metadata: %w", err)
	}

	if meta.NumDelivered != 1 || meta.Sequence.Consumer != last+1 {
		return fmt.Errorf("%w: consumer sequence %d after %d, delivery %d of stream sequence %d",
			errOutOfOrder, meta.Sequence.Consumer, last, meta.NumDelivered, meta.Sequence.Stream)
	}

	l.count.received.Add(1)

	d := l.examine(ctx, msg)
	if d == nil {
		return errStopped
	}

	d.session, d.stream = session, meta.Sequence.Stream

	select {
	case l.queue <- d:
		return nil
	case <-ctx.Done():
		return errStopped
	}
}

// onLiveMsg handles one core NATS live message on "<to>.live.<from>". Live messages are at most
// once: any invalid message or queue overflow is logged and dropped without dead-lettering or
// touching durable state.
func (l *Link) onLiveMsg(msg *nats.Msg) {
	l.count.liveReceived.Add(1)

	from, ok := liveSenderOf(l.self, msg.Subject)
	env, err := DecodeEnvelope(msg.Data)

	if err != nil || !env.Live || !ok || env.From != from || env.To != l.opts.Address {
		l.count.liveDropped.Add(1)
		l.log.Warn().Err(err).Str("subject", msg.Subject).Bool("live", env.Live).
			Msg("dropping invalid live inter-shard message")

		return
	}

	if _, err := parseAddress(from); err != nil {
		l.count.liveDropped.Add(1)
		l.log.Warn().Err(err).Str("from", string(from)).Msg("dropping live message with invalid sender")

		return
	}

	typ, known := l.inbound[env.Type]
	if !known || (typ.kind != world.KindCommand && typ.kind != world.KindInput) || !typ.shards {
		l.count.liveDropped.Add(1)
		l.log.Warn().Str("from", string(from)).Str("type", env.Type).
			Msg("dropping live message with unknown or disallowed type")

		return
	}

	body := reflect.New(typ.typ)
	if err := typ.codec.Decode(env.Body, body.UnsafePointer()); err != nil {
		l.count.liveDropped.Add(1)
		l.log.Warn().Err(err).Str("from", string(from)).Str("type", env.Type).
			Msg("dropping undecodable live message")

		return
	}

	ld := liveDelivery{
		from:   string(from),
		typ:    env.Type,
		sender: from.Identity(),
		body:   body.Interface(),
	}

	select {
	case l.liveQueue <- ld:
	default:
		l.count.liveDropped.Add(1)
	}
}

// openInbox makes sure the shard's streams exist and returns a new consumer of the inbox.
func (l *Link) openInbox(ctx context.Context) (jetstream.Consumer, error) {
	ctx, cancel := context.WithTimeout(ctx, l.opts.PublishTimeout)
	defer cancel()

	// The inbox must never lose a message its sender has stopped keeping: no age limit, and at a
	// size limit the broker refuses new messages, which the senders then hold in their outboxes.
	inbox, err := l.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:        l.self.stream,
		Description: "Messages from other shards to " + string(l.opts.Address) + ", until it has applied them durably.",
		Subjects:    []string{inboxSubject(l.self, ">")},
		Retention:   jetstream.WorkQueuePolicy,
		Storage:     jetstream.FileStorage,
		Discard:     jetstream.DiscardNew,
		MaxBytes:    unlimited(l.opts.MaxBytes),
		Duplicates:  l.opts.Duplicates,
		Replicas:    l.opts.Replicas,
	})
	if err != nil {
		return nil, fmt.Errorf("inbox stream %s: %w", l.self.stream, err)
	}

	// Dead letters are for people to read. Losing the oldest when the stream is full is better
	// than holding up the inbox.
	_, err = l.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:        l.self.deadStream,
		Description: "Messages " + string(l.opts.Address) + " could not apply, with the reason in the headers.",
		Subjects:    []string{deadSubject(l.self, ">")},
		Retention:   jetstream.LimitsPolicy,
		Storage:     jetstream.FileStorage,
		Discard:     jetstream.DiscardOld,
		MaxBytes:    unlimited(l.opts.DeadMaxBytes),
		Duplicates:  l.opts.Duplicates,
		Replicas:    l.opts.Replicas,
	})
	if err != nil {
		return nil, fmt.Errorf("dead-letter stream %s: %w", l.self.deadStream, err)
	}

	if err := inbox.DeleteConsumer(ctx, consumerName); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
		return nil, fmt.Errorf("delete consumer: %w", err)
	}

	// MaxDeliver stays unlimited: the link never lets the broker give up on a message.
	cons, err := inbox.CreateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       consumerName,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       l.opts.AckWait,
		MaxAckPending: l.opts.MaxAckPending,
	})
	if err != nil {
		return nil, fmt.Errorf("create consumer: %w", err)
	}

	return cons, nil
}

func unlimited(n int64) int64 {
	if n <= 0 {
		return -1
	}

	return n
}

// examine decides what to do with a durable message and returns its delivery, or nil when the link
// stopped first. A message that cannot be applied for a reason visible here (including one listed
// in poisoned) becomes a dead letter here, before the tick loop is told to pass it: once the mark
// has passed a message, a redelivery of it is a repeat and nobody looks at it again.
func (l *Link) examine(ctx context.Context, msg jetstream.Msg) *delivery {
	d := &delivery{msg: msg}

	from, ok := senderOf(l.self, msg.Subject())
	env, err := DecodeEnvelope(msg.Data())

	reason, detail := l.checkEnvelope(from, ok, &env, err)
	if reason != "" {
		d.verdict = verdictSkip

		if !l.bury(ctx, msg, "", reason, detail) {
			return nil
		}

		return d
	}

	d.key = markKey{sender: string(from), history: env.History}
	d.id, d.typ = env.ID, env.Type
	d.brokerID = env.BrokerID()

	// A repeat is not looked at further. In particular it is not dead-lettered a second time.
	if l.taken(d.key, d.id) {
		d.verdict = verdictRepeat

		return d
	}

	d.sender = from.Identity()
	d.signal = &Arrived{
		Sender:  string(from),
		History: env.History,
		Epoch:   env.ID.Epoch,
		Tick:    uint64(env.ID.Tick),
		Seq:     env.ID.Seq,
	}

	reason, detail = l.decodeInbound(&env, d)
	if reason == "" {
		d.verdict, d.signal.Command = verdictTake, true

		return d
	}

	d.verdict = verdictMark

	detail = fmt.Sprintf("type %q, sender epoch %d, sender schema %x: %s", env.Type, env.Epoch, env.Schema, detail)
	if !l.bury(ctx, msg, d.brokerID, reason, detail) {
		return nil
	}

	return d
}

func (l *Link) checkEnvelope(from world.Address, ok bool, env *Envelope, err error) (DeadReason, string) {
	switch {
	case err != nil:
		return DeadMalformed, err.Error()
	case env.Live:
		return DeadMalformed, "live envelope received on durable inbox stream"
	case !ok || env.From != from:
		// The subject is what a broker permission can pin a sender to. An envelope that claims
		// another sender must not move that sender's mark.
		return DeadSender, fmt.Sprintf("subject says %q, envelope says %q", from, env.From)
	case env.To != l.opts.Address:
		return DeadMisrouted, fmt.Sprintf("addressed to %q", env.To)
	}

	if _, err := parseAddress(from); err != nil {
		return DeadSender, err.Error()
	}

	return "", ""
}

func (l *Link) decodeInbound(env *Envelope, d *delivery) (DeadReason, string) {
	typ, known := l.inbound[env.Type]

	switch {
	case !known:
		return DeadUnknownType, ""
	case typ.kind != world.KindCommand && typ.kind != world.KindInput:
		return DeadNotCommand, "it is a " + string(typ.kind)
	case !typ.shards:
		return DeadForbidden, ""
	}

	body := reflect.New(typ.typ)
	if err := typ.codec.Decode(env.Body, body.UnsafePointer()); err != nil {
		return DeadUndecodable, err.Error()
	}

	if _, poisoned := l.poisoned[d.brokerID]; poisoned {
		return DeadPanicked, "poisoned by a prior panic halt"
	}

	d.body = body.Interface()

	return "", ""
}

// bury publishes a message to the shard's dead letters and reports whether the broker has it.
// It returns false only when ctx ended first.
func (l *Link) bury(ctx context.Context, msg jetstream.Msg, id string, reason DeadReason, detail string) bool {
	from := deadFrom(l.self, msg.Subject())
	detail = truncateHeader(detail, maxDeadHeaderBytes)

	dead := &nats.Msg{Subject: deadSubject(l.self, from), Data: msg.Data(), Header: nats.Header{}}
	dead.Header.Set(HeaderDeadReason, string(reason))
	dead.Header.Set(HeaderDeadDetail, detail)
	dead.Header.Set(HeaderDeadSubject, truncateHeader(msg.Subject(), maxDeadHeaderBytes))

	if id != "" {
		id = deadPrefix + id
	}

	failed := func(err error, attempt int) {
		if attempt&(attempt-1) == 0 {
			l.log.Warn().Err(err).Int("attempt", attempt).
				Msg("a dead letter was not accepted by the broker; the inbox waits for it")
		}
	}

	_, err := l.deliver(ctx, dead, id, failed, refusedForGood)
	if err != nil && !errors.Is(err, errStopped) {
		// The message with the dead letter's headers is more than the broker takes. The headers
		// say what it was; the body is left out so the inbox does not stall.
		dead.Header.Set(HeaderDeadBytes, strconv.Itoa(len(dead.Data)))
		dead.Data = nil

		_, err = l.deliver(ctx, dead, id, failed, refusedForGood)
		if err != nil && !errors.Is(err, errStopped) {
			// Even the bodyless truncated dead letter was refused for good; do not wedge the inbox,
			// and do not count or log it as a published dead letter.
			l.log.Error().Err(err).Str("from", from).Str("reason", string(reason)).Str("detail", detail).Str("id", id).
				Msg("a dead letter was refused for good by the broker even without its body; dropping it")

			return true
		}
	}

	if err != nil {
		return false
	}

	l.count.dead.Add(1)
	l.log.Error().Str("from", from).Str("reason", string(reason)).Str("detail", detail).Str("id", id).
		Msg("a message from another shard was dead-lettered")

	return true
}

// deadFrom returns a NATS-safe subject suffix for a dead letter's sender, falling back to
// "unknown" when the original subject has no valid sender suffix.
func deadFrom(to route, subject string) string {
	from, ok := senderOf(to, subject)
	if !ok || !validSubjectSuffix(string(from)) {
		return "unknown"
	}

	return string(from)
}

// validSubjectSuffix reports whether s is non-empty, has no empty tokens, and contains no NATS
// wildcards or whitespace.
func validSubjectSuffix(s string) bool {
	if s == "" || s[0] == '.' || s[len(s)-1] == '.' {
		return false
	}

	prevDot := false

	for i := range len(s) {
		switch c := s[i]; {
		case c == '.':
			if prevDot {
				return false
			}

			prevDot = true
		case c <= ' ' || c == '*' || c == '>' || c == 0x7f:
			return false
		default:
			prevDot = false
		}
	}

	return true
}

// truncateHeader trims s to at most limit bytes on a valid UTF-8 rune boundary.
func truncateHeader(s string, limit int) string {
	if len(s) <= limit {
		return s
	}

	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}

	return s[:limit]
}

// acknowledger tells the broker which durable deliveries are done, off the tick loop.
type acknowledger struct {
	mu       sync.Mutex
	ready    []*delivery
	inFlight bool
	wake     chan struct{}
	idle     chan struct{}
	// done is closed when the acknowledger has stopped.
	done chan struct{}
	// drained is set when the acknowledger finished its final Close drain without cancellation.
	drained atomic.Bool
}

// push hands over deliveries whose tick is durable.
func (a *acknowledger) push(settled []settledAt) {
	if len(settled) == 0 {
		return
	}

	a.mu.Lock()
	for _, s := range settled {
		a.ready = append(a.ready, s.d)
	}
	a.mu.Unlock()

	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// take returns what was handed over and leaves spare, emptied, to collect what comes next.
func (a *acknowledger) take(spare []*delivery) []*delivery {
	clear(spare)

	a.mu.Lock()
	defer a.mu.Unlock()

	ready := a.ready
	a.ready = spare[:0]
	a.inFlight = len(ready) > 0

	return ready
}

// finish marks the current batch complete and wakes Flush if nothing more waits.
func (a *acknowledger) finish() {
	a.mu.Lock()
	a.inFlight = false
	empty := len(a.ready) == 0
	a.mu.Unlock()

	if empty {
		select {
		case a.idle <- struct{}{}:
		default:
		}
	}
}

// acknowledge acknowledges deliveries to the broker as their ticks become durable. A delivery
// that Committed marked dead has its dead letter published first.
func (l *Link) acknowledge(ctx context.Context) {
	defer close(l.acks.done)

	// Two buffers take turns: Durable fills one while this goroutine works through the other.
	var ready []*delivery

	for {
		ready = l.acks.take(ready)
		if len(ready) > 0 {
			ok := l.acknowledgeReady(ctx, ready)
			l.acks.finish()

			if !ok {
				return
			}

			continue
		}

		select {
		case <-l.acks.wake:
		case <-l.drain:
			// Close: one more look, for what the last Durable handed over, and the
			// acknowledgements are pushed out before the link lets go of the connection.
			ready = l.acks.take(ready)
			ok := len(ready) == 0 || l.acknowledgeReady(ctx, ready)
			l.acks.finish()

			if !ok {
				return
			}

			if l.opts.Conn.IsConnected() {
				flushCtx, cancel := context.WithTimeout(ctx, l.opts.PublishTimeout)
				_ = l.opts.Conn.FlushWithContext(flushCtx)

				cancel()
			}

			if ctx.Err() == nil {
				l.acks.drained.Store(true)
			}

			return
		case <-ctx.Done():
			return
		}
	}
}

// acknowledgeReady deals with the deliveries handed over and reports whether ctx is still live.
func (l *Link) acknowledgeReady(ctx context.Context, ready []*delivery) bool {
	for _, d := range ready {
		if d.dead != "" && !l.bury(ctx, d.msg, owedKey(d.key, d.id), d.dead, d.detail) {
			return false
		}

		// Inbox still records this dead letter as owed. The message stays in the stream until a
		// durable tick has forgotten the debt: a crash before that finds the debt in state and the
		// message in the stream, and publishes the dead letter again under the same broker ID.
		if d.owed {
			l.returned.push(d)

			continue
		}

		// An acknowledgement that is lost, or that is for a consumer that is gone, leaves the
		// message in the stream: it comes again and is found a repeat.
		if err := d.msg.Ack(); err == nil {
			l.count.brokerAcks.Add(1)
		}
	}

	return ctx.Err() == nil
}

// returned carries deliveries whose owed dead letter the broker has accepted from the
// acknowledger back to the tick loop, which admits a Buried input for each.
type returned struct {
	mu    sync.Mutex
	list  []*delivery
	count atomic.Int64
}

func (r *returned) push(d *delivery) {
	r.mu.Lock()
	defer r.mu.Unlock()

	d.verdict, d.priorVerdict, d.inputs, d.dead, d.detail, d.owed, d.owedTick = verdictBuried, 0, 0, "", "", false, 0
	d.buried = &Buried{
		Sender:  d.key.sender,
		History: d.key.history,
		Epoch:   d.id.Epoch,
		Tick:    uint64(d.id.Tick),
		Seq:     d.id.Seq,
	}

	r.list = append(r.list, d)
	r.count.Add(1)
}

// take appends what was handed back to dst.
func (r *returned) take(dst []*delivery) []*delivery {
	r.mu.Lock()
	defer r.mu.Unlock()

	dst = append(dst, r.list...)
	clear(r.list)
	r.list = r.list[:0]
	r.count.Store(0)

	return dst
}
