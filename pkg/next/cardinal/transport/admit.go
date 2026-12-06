package transport

import (
	"fmt"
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
	messageExpired     = "transport: the sequence number is older than the shard remembers"
	messageNoSeq       = "transport: a command needs a sequence number from 1 to 4294967295"
	messageNoPlainSeq  = "transport: a command needs a sequence number from 1 to 9223372036854775807"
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
	// Unnamed counts the requests whose caller the authenticator did not name, for a session or
	// for a Send: each was refused before any handler ran.
	Unnamed uint64
	// Admitted counts the commands handed to a tick.
	Admitted uint64
	// Duplicate counts the commands dropped because their sequence number had been seen, and
	// Replayed the ones among them that were answered again from memory.
	Duplicate uint64
	Replayed  uint64
	// Stale counts the commands not run because their sequence number was older than the window.
	// One that came in on its identity's session was answered REPLY_CODE_EXPIRED.
	Stale uint64
	// RateLimited, Unknown and Malformed count the commands answered by the transport and never
	// handed to a tick.
	RateLimited uint64
	Unknown     uint64
	Malformed   uint64
	// Restarted counts the sequence spaces started in place of one the shard still remembered: a
	// client instance that took its identity over from another, or came back with a token the
	// shard no longer holds. Orphaned counts the commands dropped because their sequence space was
	// gone: the ones a replaced instance had waiting for a tick, the ones that arrived from its
	// sessions afterwards, and the ones of an identity the shard had forgotten since they were sent.
	Restarted uint64
	Orphaned  uint64
	// Stalled counts the sessions ended because the journal was too far behind: their frames were
	// held for ticks that were not durable until Options.HeldBytes of them waited.
	Stalled uint64
	// Notices counts the session signals handed to a tick.
	Notices uint64
	// FrameBytes counts the bytes of the frames and baselines queued for sessions.
	FrameBytes uint64
}

// Rejected returns how many commands the transport answered itself or dropped.
func (s Stats) Rejected() uint64 {
	return s.Duplicate + s.Stale + s.RateLimited + s.Unknown + s.Malformed + s.Orphaned
}

type counters struct {
	opened, closed, superseded, lagged, flooded, refused atomic.Uint64
	admitted, duplicate, replayed, stale                 atomic.Uint64
	rateLimited, unknown, malformed, notices, frameBytes atomic.Uint64
	restarted, orphaned, stalled, unnamed                atomic.Uint64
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
		Restarted: c.restarted.Load(), Orphaned: c.orphaned.Load(), Stalled: c.stalled.Load(),
		Unnamed: c.unnamed.Load(),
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
	// mem is what admission remembers of each identity.
	mem *Memory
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

	// held are the messages that wait for their tick to be durable, oldest first from heldHead
	// on, and heldBytes what they are charged. Their ticks never decrease.
	held      []held
	heldHead  int
	heldBytes int
	// released is the tick through which the journal is durable, as far as the server was told.
	released cardinal.TickNum
	// settled is the tick whose replies Committed took last, once it has taken any.
	settled    cardinal.TickNum
	hasSettled bool
}

// held is one message of a session that waits for a tick to be durable: a frame waits for its own
// tick, and a baseline for the tick it was taken at.
type held struct {
	tick cardinal.TickNum
	sess *session
	msg  Message
	mode queueMode
	// charge is what the message counts against Options.HeldBytes.
	charge int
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
	// from is the command's sender, or nil for a session signal, and space the sequence space its
	// number was counted in.
	from  *sender
	space uint32
	sess  *session
	body  pooledBody
	typ   *commandType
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
	// space is the sequence space the numbers below are counted in: the one of the last session
	// of the identity the tick loop has seen open, or, in a memory that a recovery has rebuilt,
	// the one of the last command of the identity that ran. Zero until there is one.
	space uint32
	// plain is set while the space is one of a client from before the reconnect token: its
	// numbers are handed to the shard as the client sent them, and nothing of it is stored.
	plain bool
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

// number returns the number a command of the sender is handed to the shard under: the client's
// own with its sequence space above it, or the client's own alone in a space that is plain.
func (st *sender) number(seq uint64) uint64 {
	if st.plain {
		return seq
	}

	return seal(st.space, seq)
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
	t.mem = srv.opts.Memory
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

	// What a recovery brought back is of identities that have no session yet: each has its whole
	// budget, and is forgotten like any other if it stays away.
	for _, st := range t.mem.senders {
		st.tokens, st.refilled, st.idle = float64(srv.opts.CommandBurst), 0, 1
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
			t.attach(a.sess)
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

	// A baseline of a tick that is durable already goes out now.
	t.flush(now)

	if t.polls%sweepEvery == 0 {
		t.sweep()
	}
}

// attach connects a session that opened to the builder and queues its baseline.
func (t *tickSide) attach(sess *session) {
	// The session's sequence space becomes its identity's, whether or not the session is still
	// there: the handler that opened it has told its client so, and has told every client since
	// that the space before it is gone. The tick loop sees sessions open in the order the handlers
	// registered them, so what it remembers is always of the space the handlers last named.
	st := t.sender(sess.identity)
	if st.space != sess.space {
		t.restart(st, sess.space, sess.plain)
	}

	// A session that ended before the tick loop saw it never existed, as far as the shard goes.
	if sess.ctx.Err() != nil {
		if st.idle == 0 && t.live[sess.identity] == nil {
			st.idle = t.polls
		}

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

	st.idle = 0

	if previous == nil {
		t.notice(&Connected{Identity: sess.identity})
	}

	// The baseline is the state after a tick, and waits like that tick's frames until the tick
	// is durable: a client must hold nothing a crash can take back.
	t.room()

	for _, part := range parts {
		t.srv.stats.frameBytes.Add(uint64(len(part)))
		t.hold(held{
			tick: sess.baselineTick, sess: sess, msg: Message{Data: part}, mode: queueOpening,
			charge: len(part) + outboundOverhead,
		})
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

	if st := t.mem.senders[sess.identity]; st != nil {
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
	st := t.mem.senders[id]
	if st == nil {
		st = t.mem.sender(id)
		st.tokens, st.refilled = float64(t.srv.opts.CommandBurst), t.polls
	}

	return st
}

// restart starts a sender's sequence memory over in another sequence space: a client instance
// that counts its commands from 1 has taken the identity over, or the client came back with a
// token of a space the shard no longer holds. Nothing of the space before it may reach the new
// one's sessions: its numbers are forgotten, and its commands that still wait for a tick are
// dropped, since their replies would come out under numbers the new instance uses for its own.
// The instance that sent them learns from its next ServerHello that their outcome is lost.
func (t *tickSide) restart(st *sender, space uint32, plain bool) {
	if st.space == 0 {
		// The first space the tick loop sees for this identity: there is nothing to forget.
		st.space, st.plain = space, plain

		return
	}

	t.srv.stats.restarted.Add(1)

	clear(st.ring)
	st.high, st.space, st.plain = 0, space, plain

	kept := t.staged[:0]

	for i := range t.staged {
		in := &t.staged[i]
		if in.from != st {
			kept = append(kept, *in)

			continue
		}

		in.sess.pending.Add(-1)
		in.typ.free = append(in.typ.free, in.body)

		t.srv.stats.orphaned.Add(1)
	}

	clear(t.staged[len(kept):])
	t.staged = kept
}

// admit decides what happens to one command.
func (t *tickSide) admit(a *arrival) {
	stats := &t.srv.stats

	// A session's commands follow its opening in the inbox, and the opening made the sender. So a
	// command with no sender is of an identity the sweep has forgotten since, and one whose sender
	// counts in another space is of a space that was replaced after its session opened. Either
	// way its number means nothing now, and it must not make a sender: only an opening does.
	st := t.mem.senders[a.sess.identity]
	if st == nil || a.sess.space != st.space {
		a.sess.pending.Add(-1)
		stats.orphaned.Add(1)

		return
	}

	// A number that cannot be counted: zero is no number, and one above MaxSeq does not fit beside
	// its sequence space in the number the shard, and with it the journal, is handed. A client
	// from before the token is handed on as it counts, and only a number that would read as a
	// sealed one is none. Nothing is remembered of any of them.
	limit, message := uint64(MaxSeq), messageNoSeq
	if st.plain {
		limit, message = sealedBit-1, messageNoPlainSeq
	}

	if a.seq == 0 || a.seq > limit {
		a.sess.pending.Add(-1)
		stats.malformed.Add(1)

		if live := t.live[st.identity]; live != nil {
			t.send(live, a.seq, cardinalv2.ReplyCode_REPLY_CODE_MALFORMED, message)
		}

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
		// Too old to say whether it ran, so it does not run now. A client that keeps its numbers
		// within the window of its oldest unanswered command never sends one.
		a.sess.pending.Add(-1)
		stats.stale.Add(1)
		t.expire(st, a)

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

		return cardinalv2.ReplyCode_REPLY_CODE_THROTTLED, messageRateLimited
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
		input: cardinal.Input{Sender: st.identity, Seq: st.number(a.seq), Body: body.boxed},
		from:  st, space: st.space, sess: a.sess, body: body, typ: typ,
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

// expire answers a command whose number is older than the sender's window: REPLY_CODE_EXPIRED, to
// the session it came in on when that is the identity's session, as a repeat is answered only
// where it was asked. Nothing is remembered of the answer, because the number's place in the
// window belongs to a newer one: a client that sends the command again is told the same again.
func (t *tickSide) expire(st *sender, a *arrival) {
	if live := t.live[st.identity]; live != nil && live == a.sess {
		t.send(live, a.seq, cardinalv2.ReplyCode_REPLY_CODE_EXPIRED, messageExpired)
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

// sweep forgets the identities that have had no session for Options.Retention: their sequence
// memory, and the token that names it to the handlers, together and under the registry's lock.
//
// No client may be told that its sequence space is still there once the memory of it has gone:
// its commands would run again. A handler tells a client so when it finds the identity's token,
// under the same lock, and from then on the session it registered is in one of three places, each
// of which keeps the identity:
//
//   - in the registry, which the sweep looks at;
//   - in the inbox, as an opening the tick loop has yet to take, even when the session has ended
//     and left the registry since: the sweep looks there too;
//   - taken by the tick loop, in this poll or an earlier one. Its commands that the same poll took
//     were checked against the memory the sweep is about to drop. Any that arrive later find a
//     sender that counts in no space, or in the space of a later session, and are dropped: only an
//     opening gives a sender its space, and this session's opening has been taken.
func (t *tickSide) sweep() {
	keep := uint64(t.srv.opts.Retention.Seconds() * float64(t.srv.opts.TickRate))

	t.srv.mu.Lock()
	defer t.srv.mu.Unlock()

	var opening map[cardinal.Identity]struct{}

	for id, st := range t.mem.senders {
		if st.idle == 0 || t.polls-st.idle <= keep {
			continue
		}

		if _, registered := t.srv.sessions[id]; registered {
			continue
		}

		if opening == nil {
			opening = make(map[cardinal.Identity]struct{})

			for i := range t.srv.inbox {
				if a := &t.srv.inbox[i]; a.kind == arrivalOpen {
					opening[a.sess.identity] = struct{}{}
				}
			}
		}

		if _, waiting := opening[id]; waiting {
			continue
		}

		delete(t.mem.senders, id)
		delete(t.srv.spaces, id)
	}
}

// Inputs appends the inputs staged for the next tick to dst, in arrival order, and returns it:
// the admitted commands and, for a shard that takes them, the session signals. The tick loop
// calls it once for every tick it runs, and Committed after the tick.
//
// A command's Seq is not its client's number alone: above it is the sequence space the number is
// counted in, which is how a journal that logs the input keeps the space with it. See Memory.
// Committed puts the client's number back in the reply. The commands of a client from before the
// token are handed on under the client's number as it stands.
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
//
// It also rewrites each command's reply to carry the number its client counts in, in place of the
// one Inputs handed the shard. The tick loop therefore calls it before it builds the tick's
// frames, which carry the replies to the clients: Publish refuses the frames of a tick that
// Committed has not seen.
func (s *Server) Committed(tick cardinal.TickNum, replies []cardinal.Reply) {
	t := &s.tick

	for i := range t.inflight {
		in := &t.inflight[i]
		if in.from == nil {
			continue
		}

		if i < len(replies) {
			_, seq := unseal(in.input.Seq)
			replies[i].Seq = seq

			// An answer is remembered in the sequence space its command was counted in, and nowhere else.
			if in.space == in.from.space {
				slot := &in.from.ring[seq%uint64(len(in.from.ring))]
				if slot.seq == seq {
					*slot = answer{
						seq: seq, state: answerShard, tick: tick,
						code: replyCode(replies[i].Code), message: replies[i].Message,
					}
				}
			}
		}

		in.typ.free = append(in.typ.free, in.body)
	}

	clear(t.inflight)
	t.inflight = t.inflight[:0]
	t.settled, t.hasSettled = tick, true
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

// Publish takes the frames of a tick for their sessions. It never blocks, and it does not hand
// the frames to the sessions yet: they wait until Release says that the tick is durable, so that
// no client holds anything of a tick a crash can take back.
//
// The frames alias the builder's buffers, which its next Build overwrites, so they are copied
// here: once for everything the sessions share, and once more for what is a session's own.
//
// The frames must have been built after Committed took the tick's replies, which is what puts the
// clients' own numbers in them. Publish panics when that did not happen: a tick loop that calls
// the two in the other order would send every reply under a number no client waits for.
func (s *Server) Publish(tick cardinal.TickNum, frames []replica.Frame) {
	t := &s.tick

	if !t.hasSettled || t.settled != tick {
		panic(fmt.Sprintf("transport: Publish of tick %d before Committed took its replies", tick))
	}

	if len(frames) == 0 {
		return
	}

	t.room()

	// One allocation holds every frame of the tick. The sessions' writers hold slices of it, and
	// it is freed when the last of them has written.
	size := t.distinctBytes(frames)
	arena := make([]byte, 0, size)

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

		// The tick's one allocation is charged to the first of its messages.
		t.hold(held{tick: tick, sess: sess, msg: msg, mode: queueFrame, charge: size + outboundOverhead})
		size = 0
	}

	clear(t.shared)
}

// Release tells the server that the journal is durable through a tick: every held frame of a tick
// up to it, and every held baseline taken at one, is queued for its session, in the order it was
// held. The tick loop calls it whenever the journal's watermark has moved, and once before its
// first tick with the tick the shard was recovered to. A shard with no journal calls it after
// every Publish, with the tick it published.
//
// A frame's age, which Options.LagLimit bounds, counts from here: a client is behind when it does
// not read what it could have had, not when the disk was slow.
func (s *Server) Release(through cardinal.TickNum) {
	t := &s.tick

	t.released = max(t.released, through)
	t.flush(time.Now())
}

// Held returns how many messages wait for their tick to be durable, and the bytes they are
// charged. It belongs to the tick loop's goroutine.
func (s *Server) Held() (int, int) {
	return len(s.tick.held) - s.tick.heldHead, s.tick.heldBytes
}

func (t *tickSide) hold(h held) {
	t.held = append(t.held, h)
	t.heldBytes += h.charge
}

// flush queues the held messages of the ticks that are durable.
func (t *tickSide) flush(now time.Time) {
	n := t.heldHead

	for n < len(t.held) && t.held[n].tick <= t.released {
		h := &t.held[n]

		if h.sess.ctx.Err() == nil {
			h.sess.enqueue(h.msg, now, h.mode)
		}

		t.heldBytes -= h.charge
		*h = held{}
		n++
	}

	t.heldHead = n

	switch {
	case n == len(t.held):
		t.held, t.heldHead = t.held[:0], 0
	case n >= compactHeld && n >= len(t.held)/2:
		// The journal is behind, and the released messages are most of the slice: move the rest
		// down, so that the slice does not grow by what has already gone.
		kept := copy(t.held, t.held[n:])
		clear(t.held[kept:])
		t.held, t.heldHead = t.held[:kept], 0
	}
}

// compactHeld is how many released messages the held slice may keep in front of the rest.
const compactHeld = 1024

// room makes sure the held messages are within Options.HeldBytes before more are held. The bound
// is checked against what is already waiting, so one tick's frames, or one baseline, larger than
// the whole bound are still held by a shard whose journal keeps up.
//
// When they are not within it, the journal has made nothing durable for as long as it took to
// fill the bound, and the tick loop must neither wait for it nor keep what it produces without
// limit. Every session with a held message is ended, as stalled, and what was held is dropped. A
// session cannot be left with a frame missing, so dropping only some would end those sessions
// just the same. Their clients are told that the shard is unavailable, open new sessions, and are
// answered from memory for the commands whose replies went with the dropped frames.
func (t *tickSide) room() {
	if t.heldBytes < t.srv.opts.HeldBytes {
		return
	}

	for i := t.heldHead; i < len(t.held); i++ {
		t.held[i].sess.end(errStalled)
	}

	clear(t.held)
	t.held, t.heldHead, t.heldBytes = t.held[:0], 0, 0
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
