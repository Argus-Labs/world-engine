package intershard

import (
	"fmt"
	"maps"
	"reflect"

	"github.com/argus-labs/world-engine/world"
)

// admitted is what one Admit added to a tick's inputs.
type admitted struct {
	// items are the durable deliveries the Admit dealt with, in order. One with inputs set has
	// that many inputs: the command/input and its Arrived, Arrived alone, or Buried alone.
	items []*delivery
	// live are the at-most-once live deliveries admitted after items, one input each.
	live []liveDelivery
	// parkings are the Parking inputs, last among the admitted inputs.
	parkings []Parking
}

func (a *admitted) empty() bool {
	return len(a.items) == 0 && len(a.live) == 0 && len(a.parkings) == 0
}

// owedID names a message whose dead letter Inbox records as owed.
type owedID struct {
	key markKey
	id  world.OutboxID
}

// settledAt is a durable delivery and the tick whose snapshot must be durable before the broker
// may be told.
type settledAt struct {
	tick world.TickNum
	d    *delivery
}

// inboxOf reads the shard's Inbox var from sim's StateView.
func inboxOf(sim *world.World) Inbox {
	v, ok := sim.View().VarByName(inboxVarName)
	if !ok || v.Entry().Type != reflect.TypeFor[Inbox]() {
		return Inbox{}
	}

	return *(*Inbox)(v.Ptr())
}

// outboundOf reads the shard's Outbound var from sim's StateView.
func outboundOf(sim *world.World) Outbound {
	v, ok := sim.View().VarByName(outboundVarName)
	if !ok || v.Entry().Type != reflect.TypeFor[Outbound]() {
		return Outbound{}
	}

	return *(*Outbound)(v.Ptr())
}

// loadMarks replaces the link's copies of the marks and of the dead letters owed with what the
// shard's Inbox holds. markTick records the tick at which those loaded marks are known to exist.
func (l *Link) loadMarks(sim *world.World, markTick world.TickNum) error {
	inbox := inboxOf(sim)

	marks := make(map[markKey]world.OutboxID, len(inbox.Marks))
	markTicks := make(map[markKey]world.TickNum, len(inbox.Marks))

	for text, mark := range inbox.Marks {
		key, ok := parseMarkKey(text)
		if !ok {
			return fmt.Errorf("%w: mark %q", ErrState, text)
		}

		marks[key] = mark.ID()
		markTicks[key] = markTick
	}

	if err := l.loadOwed(inbox); err != nil {
		return err
	}

	l.mu.Lock()
	l.marks = marks
	l.mu.Unlock()

	l.markTick = markTicks

	return nil
}

// loadOwed replaces the link's copy of the dead letters owed with what inbox holds.
func (l *Link) loadOwed(inbox Inbox) error {
	clear(l.owed)

	for text, debt := range inbox.Owed {
		key, id, ok := parseOwedKey(text)
		if !ok {
			return fmt.Errorf("%w: owed dead letter %q", ErrState, text)
		}

		l.owed[owedID{key: key, id: id}] = debt
	}

	l.count.owed.Store(int64(len(l.owed)))

	return nil
}

// taken reports whether the durable message with this ID from this sender is at or below the
// sender's mark as of the last committed tick. The reader calls it; a true answer never becomes
// false.
func (l *Link) taken(key markKey, id world.OutboxID) bool {
	l.mu.Lock()
	mark := l.marks[key]
	l.mu.Unlock()

	return id.Compare(mark) <= 0
}

// Admit appends the inputs the link wants in the next tick to dst and returns the extended slice
// along with the broker message IDs of every durable message admitted in this tick (for halt.json
// recording on panic).
//
// Durable arrivals set InputItem.Durable = true so [world.World.Tick] requests a snapshot before
// the broker is acknowledged. Live arrivals set InputItem.Durable = false, do not appear in
// msgIDs, and never touch Inbox.Marks or Inbox.Owed.
//
// The bodies of admitted inputs point at values the link owns until the following Admit.
func (l *Link) Admit(dst []world.InputItem) ([]world.InputItem, []string) {
	if l.shard == nil {
		return dst, nil
	}

	// A tick that never committed left its batch behind. Nothing of it happened: durable
	// deliveries and parkings are offered again in the same order.
	if !l.batch.empty() {
		l.giveBack()
	}

	// Dead letters the broker now has, whose debts a tick can forget. Their order among the
	// deliveries does not matter: a Buried input moves no mark.
	if l.returned.count.Load() > 0 {
		l.carry = l.returned.take(l.carry)
	}

	var msgIDs []string

	if l.carryHead < len(l.carry) || len(l.queue) > 0 {
		dst, msgIDs = l.admitDeliveries(dst)
	}

	if len(l.liveQueue) > 0 {
		dst = l.admitLive(dst)
	}

	if l.send.noticed.Load() > 0 {
		l.batch.parkings = l.send.takeParkings(l.batch.parkings[:0])

		for i := range l.batch.parkings {
			dst = append(dst, world.InputItem{
				Sender:  world.HostIdentity,
				Body:    &l.batch.parkings[i],
				Durable: true,
			})
		}
	}

	return dst, msgIDs
}

func (l *Link) giveBack() {
	l.send.giveBackParkings(l.batch.parkings)

	for _, d := range l.batch.items {
		d.inputs = 0
		if d.priorVerdict != 0 && d.verdict == verdictRepeat {
			d.verdict, d.priorVerdict = d.priorVerdict, 0
			d.owed, d.owedTick, d.dead, d.detail = false, 0, "", ""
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

// next returns the next durable delivery for the tick loop, or nil when none waits.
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

func (l *Link) admitDeliveries(dst []world.InputItem) ([]world.InputItem, []string) {
	// The budget is in durable messages taken. What a tick looks at is bounded too, so that a long
	// run of repeats cannot hold the tick up.
	const lookFactor = 4

	var msgIDs []string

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
			dst = append(dst, world.InputItem{
				Sender: world.HostIdentity, Seq: d.stream, Body: d.buried, Durable: true,
			})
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
			dst = append(dst, world.InputItem{
				Sender: d.sender, Seq: d.stream, Body: d.body, Durable: true,
			})
			d.inputs++
		}

		dst = append(dst, world.InputItem{
			Sender: world.HostIdentity, Seq: d.stream, Body: d.signal, Durable: true,
		})
		d.inputs++
		msgIDs = append(msgIDs, d.brokerID)
		budget--
	}

	return dst, msgIDs
}

func (l *Link) admitLive(dst []world.InputItem) []world.InputItem {
	budget := l.opts.MaxInboundPerTick

	for budget > 0 {
		select {
		case ld := <-l.liveQueue:
			l.batch.live = append(l.batch.live, ld)
			dst = append(dst, world.InputItem{Sender: ld.sender, Body: ld.body, Durable: false})
			budget--
		default:
			return dst
		}
	}

	return dst
}

// owes notes, for a repeat, whether Inbox owes its dead letter.
func (l *Link) owes(d *delivery) {
	debt, owed := l.owed[owedID{key: d.key, id: d.id}]
	if !owed {
		return
	}

	d.owed, d.owedTick, d.dead = true, world.TickNum(debt.Tick), DeadReason(debt.Reason)
	d.detail = fmt.Sprintf("owed since tick %d of this shard, which took the message and lost its command", debt.Tick)
}

// settle closes the batch of the tick that just committed.
func (l *Link) settle(tick world.TickNum, replies []world.Reply) {
	cur := replyCursor{replies: replies}
	intact := true
	debts := false

	l.settleBuf = l.settleBuf[:0]

	for _, d := range l.batch.items {
		d.priorVerdict = 0
		ok, owes, need := l.settleOne(tick, d, &cur)
		intact, debts = intact && ok, debts || owes

		l.settleBuf = append(l.settleBuf, settledAt{tick: need, d: d})
	}

	for i := range l.batch.live {
		l.judgeLive(&l.batch.live[i], cur.next())
	}

	for range l.batch.parkings {
		if r := cur.next(); r == nil || !r.OK() {
			l.log.Error().Uint64("tick", uint64(tick)).Msg("the shard refused a Parking input")
		}
	}

	l.raiseMarks(tick)

	// The shard refused an Arrived input, or the host passed other replies than the batch's.
	// Either way the copy of the marks may be ahead of the state: read the state and hold acks
	// until this tick is durable.
	if !intact {
		l.log.Error().Uint64("tick", uint64(tick)).Int("replies", len(replies)).
			Msg("the replies to the link's inputs are not the ones expected; reading the marks from state")

		if err := l.loadMarks(l.shard, tick); err != nil {
			l.log.Error().Err(err).Msg("the marks cannot be read from state")
		}

		for i := range l.settleBuf {
			l.settleBuf[i].tick = tick
		}
	} else if debts {
		l.readDebts()
	}

	l.acksReady = l.acksReady[:0]

	for _, s := range l.settleBuf {
		if s.tick <= l.durable {
			l.acksReady = append(l.acksReady, s)
		} else {
			l.settled = append(l.settled, s)
		}
	}

	if len(l.acksReady) > 0 {
		l.acks.push(l.acksReady)
		clear(l.acksReady)
		l.acksReady = l.acksReady[:0]
	}

	clear(l.settleBuf)
	l.settleBuf = l.settleBuf[:0]

	clear(l.batch.items)
	clear(l.batch.live)
	clear(l.batch.parkings)
	l.batch.items = l.batch.items[:0]
	l.batch.live = l.batch.live[:0]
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

// settleOne reads the replies to one durable delivery's inputs. It reports whether its bookkeeping
// input was accepted, whether the tick changed Inbox.Owed, and the durable tick required before
// acknowledging the delivery to JetStream.
func (l *Link) settleOne(tick world.TickNum, d *delivery, cur *replyCursor) (bool, bool, world.TickNum) {
	if d.inputs == 2 {
		l.judge(d, cur.next())
	}

	switch {
	case d.inputs == 0:
		if d.verdict == verdictSkip {
			return true, false, 0
		}

		if d.verdict == verdictRepeat {
			l.count.duplicates.Add(1)
		}

		need := l.markTick[d.key]
		if _, raised := l.pending[d.key]; raised {
			need = tick
		}

		if d.owed {
			need = max(need, d.owedTick)
		}

		return true, false, need
	case d.verdict == verdictBuried:
		r := cur.next()

		return r != nil && r.OK(), true, tick
	default:
		l.count.admitted.Add(1)

		r := cur.next()

		return r != nil && r.OK(), false, tick
	}
}

// readDebts reads Inbox.Owed after a tick that changed it.
func (l *Link) readDebts() {
	inbox := inboxOf(l.shard)
	if err := l.loadOwed(inbox); err != nil {
		l.log.Error().Err(err).Msg("the dead letters owed cannot be read from state")
	}
}

// raiseMarks makes the marks the batch raised the reader's too, now that their tick has committed.
func (l *Link) raiseMarks(tick world.TickNum) {
	if len(l.pending) == 0 {
		return
	}

	l.mu.Lock()
	maps.Copy(l.marks, l.pending)
	l.mu.Unlock()

	for k := range l.pending {
		l.markTick[k] = tick
	}

	clear(l.pending)
}

// judge reads the reply to a durable inbound command or input. The sender is never told: a reply
// goes nowhere in this version. A reply that is not ok is logged and counted, and one that says no
// reader visited the command makes the message a dead letter.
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
	case world.CodeUnhandled:
		d.dead = DeadUnhandled
	case world.CodeForbidden, world.CodeUnknown:
		d.dead = DeadRefused
	case world.CodeOK, world.CodeRejected, world.CodeInternal:
	}

	if d.dead != "" {
		d.detail = string(reply.Code) + ": " + reply.Message
	}

	l.log.Warn().Str("from", d.key.sender).Str("type", d.typ).Stringer("id", d.id).
		Str("code", string(reply.Code)).Str("message", reply.Message).AnErr("cause", reply.Err).
		Str("dead", string(d.dead)).Msg("a message from another shard was not accepted")
}

// judgeLive records the outcome of an at-most-once live inbound message. Live messages are never
// dead-lettered.
func (l *Link) judgeLive(ld *liveDelivery, reply *world.Reply) {
	if reply == nil {
		return
	}

	if reply.OK() {
		l.count.liveApplied.Add(1)

		return
	}

	l.count.notOK.Add(1)
	l.log.Warn().Str("from", ld.from).Str("type", ld.typ).
		Str("code", string(reply.Code)).Str("message", reply.Message).AnErr("cause", reply.Err).
		Msg("a live message from another shard was not accepted")
}
