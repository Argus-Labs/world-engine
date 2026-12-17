// The link's inbox admission and settlement bridge the reader goroutine's queue to the tick
// loop: what enters the tick is recorded by the journal as inputs.
//
//world:allow nondet the inbox bridges the link's reader goroutine to Admit; the tick sees only Admit

package intershard

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/argus-labs/world-engine/world"
)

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
		if d.priorVerdict != 0 && d.verdict == verdictRepeat {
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

// settle closes the batch of the tick that just committed.
func (l *Link) settle(tick world.TickNum, replies []world.Reply) {
	l.checkAcks()

	cur := replyCursor{replies: replies, at: len(l.batch.acks)}
	intact := true

	// debts is set when the tick may have changed Inbox.Owed: it took messages whose commands it
	// lost, or forgot debts.
	debts := false

	for _, d := range l.batch.items {
		d.priorVerdict = 0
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
