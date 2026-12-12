package transport

import (
	"reflect"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// The messages of the replies the transport makes itself. A client may show them.
const (
	messageRateLimited = "transport: rate limit exceeded"
	messageNoSeq       = "transport: a command needs a sequence number above zero"
	messageUnknown     = "transport: the shard has no command with this type ID"
	messageMalformed   = "transport: the payload does not decode"
)

// sweepEvery is how many polls pass between two sweeps for identities to forget.
const sweepEvery = 256

type arrivalKind uint8

const (
	arrivalOpen arrivalKind = iota + 1
	arrivalClose
	arrivalCommand
)

// arrival is one thing the handlers have for the tick loop: a session that opened, one that
// ended, or a command. The inbox holds them in the order they happened.
type arrival struct {
	kind    arrivalKind
	sess    *session
	seq     uint64
	typeID  uint32
	payload []byte
}

// Stats are a server's counters since it started, for the host's metrics. They are cumulative.
type Stats struct {
	// Opened and Closed count sessions. Superseded, Lagged, Flooded and Refused count the ones
	// that ended, or never began, for that reason.
	Opened     uint64
	Closed     uint64
	Superseded uint64
	Lagged     uint64
	Flooded    uint64
	Refused    uint64
	// Admitted counts the commands handed to a tick.
	Admitted uint64
	// Duplicate counts the commands dropped because their sequence number had been seen, and
	// Replayed the ones among them that were answered again from memory.
	Duplicate uint64
	Replayed  uint64
	// Stale counts the commands dropped because their sequence number was older than the window.
	Stale uint64
	// RateLimited, Unknown and Malformed count the commands answered by the transport and never
	// handed to a tick.
	RateLimited uint64
	Unknown     uint64
	Malformed   uint64
	// Notices counts the session signals handed to a tick.
	Notices uint64
	// FrameBytes counts the bytes of the frames and baselines queued for sessions.
	FrameBytes uint64
}

// Rejected returns how many commands the transport answered itself or dropped.
func (s Stats) Rejected() uint64 {
	return s.Duplicate + s.Stale + s.RateLimited + s.Unknown + s.Malformed
}

type counters struct {
	opened, closed, superseded, lagged, flooded, refused atomic.Uint64
	admitted, duplicate, replayed, stale                 atomic.Uint64
	rateLimited, unknown, malformed, notices, frameBytes atomic.Uint64
}

// Stats returns the server's counters. It may be called from any goroutine.
func (s *Server) Stats() Stats {
	c := &s.stats

	return Stats{
		Opened: c.opened.Load(), Closed: c.closed.Load(), Superseded: c.superseded.Load(),
		Lagged: c.lagged.Load(), Flooded: c.flooded.Load(), Refused: c.refused.Load(),
		Admitted: c.admitted.Load(), Duplicate: c.duplicate.Load(), Replayed: c.replayed.Load(),
		Stale: c.stale.Load(), RateLimited: c.rateLimited.Load(), Unknown: c.unknown.Load(),
		Malformed: c.malformed.Load(), Notices: c.notices.Load(), FrameBytes: c.frameBytes.Load(),
	}
}

// -------------------------------------------------------------------------------------------------
// The tick loop's side
// -------------------------------------------------------------------------------------------------

// tickSide is everything only the tick loop's goroutine touches.
type tickSide struct {
	srv *Server
	// live is each identity's session as the tick loop has seen the registry so far. It trails
	// the registry by at most one poll.
	live map[cardinal.Identity]*session
	// byReplica finds a frame's session.
	byReplica map[replica.SessionID]*session
	// seen is what admission remembers of each identity.
	seen map[cardinal.Identity]*sender
	// staged are the inputs waiting for a tick, in arrival order, and inflight the ones the tick
	// that is running took.
	staged   []stagedInput
	inflight []stagedInput
	types    map[uint32]*commandType
	// shared finds a piece of this tick's frames that was already copied for another session.
	shared map[span][]byte
	polls  uint64
	// refill is how many commands an identity's budget regains per poll, or zero for no limit.
	refill float64
}

// span identifies a piece of the builder's buffers: where it starts and how long it is.
type span struct {
	at *byte
	n  int
}

func spanOf(b []byte) span {
	return span{at: unsafe.SliceData(b), n: len(b)}
}

// stagedInput is one input waiting for a tick, with what its reply is recorded under.
type stagedInput struct {
	input cardinal.Input
	// from is the command's sender, or nil for a session signal.
	from *sender
	sess *session
	body pooledBody
	typ  *commandType
}

// commandType is one command type of the catalog, with the values its bodies are decoded into.
// The shard copies a body before its tick returns, so the values are reused from tick to tick and
// a command costs no allocation to admit.
type commandType struct {
	entry *wire.Entry
	free  []pooledBody
}

type pooledBody struct {
	ptr   unsafe.Pointer
	boxed any
}

func (t *commandType) take() pooledBody {
	if n := len(t.free); n > 0 {
		body := t.free[n-1]
		t.free = t.free[:n-1]

		return body
	}

	v := reflect.New(t.entry.Type)

	return pooledBody{ptr: v.UnsafePointer(), boxed: v.Interface()}
}

// sender is what admission remembers of one identity inside a stream epoch: which of its command
// sequence numbers the shard has taken, the reply to each, and its rate-limit budget.
type sender struct {
	identity cardinal.Identity
	// ring holds the most recent sequence numbers, each at index seq modulo its length.
	ring []answer
	// high is the highest sequence number taken.
	high uint64
	// tokens is the rate-limit budget as of the poll refilled.
	tokens   float64
	refilled uint64
	// idle is the poll at which the identity's last session ended, or zero while it has one.
	idle uint64
}

// spend takes one command out of the sender's budget, which regains refill per poll up to burst.
// It reports false when the budget is spent.
func (st *sender) spend(poll uint64, refill, burst float64) bool {
	st.tokens = min(burst, st.tokens+refill*float64(poll-st.refilled))
	st.refilled = poll

	if st.tokens < 1 {
		return false
	}

	st.tokens--

	return true
}

// answer is the outcome of one sequence number.
type answer struct {
	seq   uint64
	state answerState
	// tick is the tick that ran the command, for an answer that came from the shard: the reply
	// was in that tick's frame of every session the identity had then.
	tick cardinal.TickNum
	// to is the serial of the last session the transport queued the reply for: the one it made
	// the answer for, or the one it sent the answer to again. Zero when it queued it for none.
	to      uint64
	code    cardinalv2.ReplyCode
	message string
}

type answerState uint8

const (
	// answerPending: the command is waiting for its tick, or running in it.
	answerPending answerState = iota + 1
	// answerShard: the tick ran the command and its reply went out with the tick's frame.
	answerShard
	// answerLocal: the transport answered the command and queued the reply for one session.
	answerLocal
)

func (t *tickSide) init(srv *Server) {
	t.srv = srv
	t.live = make(map[cardinal.Identity]*session)
	t.byReplica = make(map[replica.SessionID]*session)
	t.seen = make(map[cardinal.Identity]*sender)
	t.types = make(map[uint32]*commandType)
	t.shared = make(map[span][]byte)

	entries := srv.opts.Catalog.Entries()
	for i := range entries {
		if entries[i].Kind == wire.KindCommand {
			t.types[entries[i].ID] = &commandType{entry: &entries[i]}
		}
	}

	if srv.opts.CommandRate > 0 {
		t.refill = srv.opts.CommandRate / float64(srv.opts.TickRate)
	}

	if srv.opts.Notices {
		t.notice(&Started{StreamEpoch: srv.opts.StreamEpoch})
	}
}

// Poll takes everything that arrived since the last call, in arrival order: it attaches the
// sessions that opened to the builder and queues their baselines, detaches the ones that ended,
// and admits commands. An admitted command is decoded and staged for the next tick; one that is
// malformed, unknown, over its sender's rate limit or a repeat is answered here and never reaches
// the shard.
//
// The tick loop calls it at every tick boundary, whether or not a tick follows: a shard that is
// paused still accepts sessions. It must be called between ticks, after the last tick's frames
// were published.
func (s *Server) Poll() {
	t := &s.tick

	s.mu.Lock()
	batch := s.inbox
	s.inbox = s.spare[:0]
	s.spare = nil
	s.mu.Unlock()

	t.polls++

	now := time.Now()

	for i := range batch {
		a := &batch[i]

		switch a.kind {
		case arrivalOpen:
			t.attach(a.sess, now)
		case arrivalClose:
			t.detach(a.sess)
		case arrivalCommand:
			t.admit(a)
		}
	}

	clear(batch)

	s.mu.Lock()
	s.spare = batch[:0]
	s.mu.Unlock()

	if t.polls%sweepEvery == 0 {
		t.sweep()
	}
}

// attach connects a session that opened to the builder and queues its baseline.
func (t *tickSide) attach(sess *session, now time.Time) {
	// A session that ended before the tick loop saw it never existed, as far as the shard goes.
	if sess.ctx.Err() != nil {
		return
	}

	opts := &t.srv.opts

	var interest replica.Interest
	if opts.Interest != nil {
		interest = opts.Interest(sess.identity)
	}

	id, err := opts.Builder.Connect(sess.identity, interest)
	if err != nil {
		opts.Log.Error().Err(err).Str("identity", string(sess.identity)).Msg("could not attach a session")
		sess.end(errClosing)

		return
	}

	parts, err := opts.Builder.Baseline(id)
	if err != nil {
		opts.Log.Error().Err(err).Str("identity", string(sess.identity)).Msg("could not take a baseline")
		_ = opts.Builder.Disconnect(id)

		sess.end(errClosing)

		return
	}

	sess.replica, sess.attached, sess.baselineTick = id, true, opts.Builder.Tick()
	t.byReplica[id] = sess

	previous := t.live[sess.identity]
	t.live[sess.identity] = sess

	st := t.sender(sess.identity)
	st.idle = 0

	if previous == nil {
		t.notice(&Connected{Identity: sess.identity})
	}

	for _, part := range parts {
		t.srv.stats.frameBytes.Add(uint64(len(part)))
		sess.enqueue(Message{Data: part}, now, queueOpening)
	}
}

// detach takes a session that ended out of the builder.
func (t *tickSide) detach(sess *session) {
	if !sess.attached {
		return
	}

	sess.attached = false
	delete(t.byReplica, sess.replica)

	if err := t.srv.opts.Builder.Disconnect(sess.replica); err != nil {
		t.srv.opts.Log.Error().Err(err).Msg("could not detach a session")
	}

	// A session that was replaced is not its identity's session any more: the identity is still
	// connected, through the newer one.
	if t.live[sess.identity] != sess {
		return
	}

	delete(t.live, sess.identity)

	if st := t.seen[sess.identity]; st != nil {
		st.idle = t.polls
	}

	t.notice(&Disconnected{Identity: sess.identity})
}

// notice stages one session signal, if the shard takes them.
func (t *tickSide) notice(body any) {
	if !t.srv.opts.Notices {
		return
	}

	t.staged = append(t.staged, stagedInput{input: cardinal.Input{Sender: cardinal.HostIdentity, Body: body}})
}

func (t *tickSide) sender(id cardinal.Identity) *sender {
	st := t.seen[id]
	if st == nil {
		st = &sender{
			identity: id,
			ring:     make([]answer, t.srv.opts.DedupeWindow),
			tokens:   float64(t.srv.opts.CommandBurst),
			refilled: t.polls,
		}
		t.seen[id] = st
	}

	return st
}

// admit decides what happens to one command.
func (t *tickSide) admit(a *arrival) {
	stats := &t.srv.stats
	st := t.sender(a.sess.identity)

	if a.seq == 0 {
		a.sess.pending.Add(-1)
		stats.malformed.Add(1)
		t.reply(st, 0, cardinalv2.ReplyCode_REPLY_CODE_MALFORMED, messageNoSeq)

		return
	}

	slot := &st.ring[a.seq%uint64(len(st.ring))]

	switch {
	case slot.seq == a.seq:
		a.sess.pending.Add(-1)
		stats.duplicate.Add(1)
		t.repeat(st, slot, a.sess)

		return
	case a.seq+uint64(len(st.ring)) <= st.high:
		// Too old to say whether it ran. A client that keeps fewer unanswered commands than the
		// window never sends one.
		a.sess.pending.Add(-1)
		stats.stale.Add(1)

		return
	}

	*slot = answer{seq: a.seq, state: answerPending}
	st.high = max(st.high, a.seq)

	code, message := t.stage(a, st)
	if code == cardinalv2.ReplyCode_REPLY_CODE_UNSPECIFIED {
		stats.admitted.Add(1)

		return
	}

	a.sess.pending.Add(-1)
	t.reply(st, a.seq, code, message)
}

// stage decodes a command and stages it. It returns the code and message of the reply when the
// command is refused instead.
func (t *tickSide) stage(a *arrival, st *sender) (cardinalv2.ReplyCode, string) {
	stats := &t.srv.stats

	if t.refill > 0 && !st.spend(t.polls, t.refill, float64(t.srv.opts.CommandBurst)) {
		stats.rateLimited.Add(1)

		return cardinalv2.ReplyCode_REPLY_CODE_REJECTED, messageRateLimited
	}

	typ, ok := t.types[a.typeID]
	if !ok {
		stats.unknown.Add(1)

		return cardinalv2.ReplyCode_REPLY_CODE_UNKNOWN, messageUnknown
	}

	body := typ.take()
	if err := typ.entry.Codec.Decode(a.payload, body.ptr); err != nil {
		typ.free = append(typ.free, body)

		stats.malformed.Add(1)

		return cardinalv2.ReplyCode_REPLY_CODE_MALFORMED, messageMalformed
	}

	t.staged = append(t.staged, stagedInput{
		input: cardinal.Input{Sender: st.identity, Seq: a.seq, Body: body.boxed},
		from:  st, sess: a.sess, body: body, typ: typ,
	})

	return cardinalv2.ReplyCode_REPLY_CODE_UNSPECIFIED, ""
}

// reply answers a command the transport refused, to the identity's session, and remembers the
// answer.
func (t *tickSide) reply(st *sender, seq uint64, code cardinalv2.ReplyCode, message string) {
	live := t.live[st.identity]

	var to uint64
	if live != nil {
		to = live.serial
		t.send(live, seq, code, message)
	}

	if seq != 0 {
		st.ring[seq%uint64(len(st.ring))] = answer{seq: seq, state: answerLocal, to: to, code: code, message: message}
	}
}

func (t *tickSide) send(sess *session, seq uint64, code cardinalv2.ReplyCode, message string) {
	if !sess.attached {
		return
	}

	if err := t.srv.opts.Builder.Reply(sess.replica, seq, code, message); err != nil {
		t.srv.opts.Log.Error().Err(err).Msg("could not queue a reply")
	}
}

// repeat handles a command whose sequence number was already taken: it never runs again. Its
// reply is sent again when the repeat came in on the identity's session and that session cannot
// have received the reply: it went out in a tick's frame before the session's baseline, or was
// queued for a session that is gone. It is sent again once to a session, however often the
// client repeats.
//
// A repeat that came in on another session than the identity's is not answered. It was sent
// before that session ended, and reaches the tick loop after its successor has: the reader of a
// stream can be overtaken by the session that replaces its own. What it asks for, its client
// either had on the old session or asks for again on the new one.
func (t *tickSide) repeat(st *sender, slot *answer, from *session) {
	live := t.live[st.identity]
	if live == nil || live != from || slot.to == live.serial {
		return
	}

	switch slot.state {
	case answerPending:
		// The reply follows the identity: the session gets it with the tick's frame.
		return
	case answerShard:
		if slot.tick > live.baselineTick {
			return // It was, or will be, in a frame of this session.
		}
	case answerLocal:
	}

	t.srv.stats.replayed.Add(1)

	slot.to = live.serial
	t.send(live, slot.seq, slot.code, slot.message)
}

// sweep forgets the identities that have had no session for Options.Retention.
func (t *tickSide) sweep() {
	keep := uint64(t.srv.opts.Retention.Seconds() * float64(t.srv.opts.TickRate))

	for id, st := range t.seen {
		if st.idle != 0 && t.polls-st.idle > keep {
			delete(t.seen, id)
		}
	}
}

// Inputs appends the inputs staged for the next tick to dst, in arrival order, and returns it:
// the admitted commands and, for a shard that takes them, the session signals. The tick loop
// calls it once for every tick it runs, and Committed after the tick.
func (s *Server) Inputs(dst []cardinal.Input) []cardinal.Input {
	t := &s.tick

	for i := range t.staged {
		in := &t.staged[i]
		dst = append(dst, in.input)

		if in.sess != nil {
			in.sess.pending.Add(-1)
		} else {
			s.stats.notices.Add(1)
		}
	}

	t.staged, t.inflight = t.inflight[:0], t.staged

	return dst
}

// Committed takes the replies of the tick that ran the inputs of the last Inputs call: replies
// holds one reply per input Inputs returned, in the same order. The shard's reply to each command
// is remembered, so that a client that repeats the command after a reconnect is answered without
// the command running twice.
func (s *Server) Committed(tick cardinal.TickNum, replies []cardinal.Reply) {
	t := &s.tick

	for i := range t.inflight {
		in := &t.inflight[i]
		if in.from == nil {
			continue
		}

		if i < len(replies) {
			slot := &in.from.ring[in.input.Seq%uint64(len(in.from.ring))]
			if slot.seq == in.input.Seq {
				*slot = answer{
					seq: slot.seq, state: answerShard, tick: tick,
					code: replyCode(replies[i].Code), message: replies[i].Message,
				}
			}
		}

		in.typ.free = append(in.typ.free, in.body)
	}

	clear(t.inflight)
	t.inflight = t.inflight[:0]
}

// replyCode maps a core reply code to the wire's.
func replyCode(code cardinal.ReplyCode) cardinalv2.ReplyCode {
	switch code {
	case cardinal.CodeOK:
		return cardinalv2.ReplyCode_REPLY_CODE_OK
	case cardinal.CodeRejected:
		return cardinalv2.ReplyCode_REPLY_CODE_REJECTED
	case cardinal.CodeInternal:
		return cardinalv2.ReplyCode_REPLY_CODE_INTERNAL
	case cardinal.CodeUnhandled:
		return cardinalv2.ReplyCode_REPLY_CODE_UNHANDLED
	case cardinal.CodeForbidden:
		return cardinalv2.ReplyCode_REPLY_CODE_FORBIDDEN
	case cardinal.CodeUnknown:
		return cardinalv2.ReplyCode_REPLY_CODE_UNKNOWN
	default:
		return cardinalv2.ReplyCode_REPLY_CODE_INTERNAL
	}
}

// Publish queues a tick's frames for their sessions. It never blocks: a session that cannot take
// its frame ends as lagged, and the others are not held up.
//
// The frames alias the builder's buffers, which its next Build overwrites, so they are copied
// here: once for everything the sessions share, and once more for what is a session's own.
func (s *Server) Publish(frames []replica.Frame) {
	t := &s.tick

	if len(frames) == 0 {
		return
	}

	// One allocation holds every frame of the tick. The sessions' writers hold slices of it, and
	// it is freed when the last of them has written.
	arena := make([]byte, 0, t.distinctBytes(frames))
	now := time.Now()

	for i := range frames {
		sess := t.byReplica[frames[i].Session]
		if sess == nil || sess.ctx.Err() != nil {
			continue
		}

		var pieces [4][]byte

		for j, part := range frames[i].Parts() {
			if len(part) == 0 {
				continue
			}

			key := spanOf(part)

			copied := t.shared[key]
			if copied == nil {
				at := len(arena)
				arena = append(arena, part...)
				copied = arena[at:len(arena):len(arena)]
				t.shared[key] = copied
			}

			pieces[j] = copied
		}

		msg := Message{Data: pieces[0], rest: [3][]byte{pieces[1], pieces[2], pieces[3]}}
		s.stats.frameBytes.Add(uint64(msg.size())) //nolint:gosec // a size

		sess.enqueue(msg, now, queueFrame)
	}

	clear(t.shared)
}

// distinctBytes returns the size of a tick's frames with each piece they share counted once. It
// leaves every piece in t.shared, with no copy yet.
func (t *tickSide) distinctBytes(frames []replica.Frame) int {
	total := 0

	for i := range frames {
		for _, part := range frames[i].Parts() {
			if len(part) == 0 {
				continue
			}

			if _, ok := t.shared[spanOf(part)]; !ok {
				t.shared[spanOf(part)] = nil
				total += len(part)
			}
		}
	}

	return total
}
