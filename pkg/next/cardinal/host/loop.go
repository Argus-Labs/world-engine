package host

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// errStopped reports a request to a tick loop that has stopped.
var errStopped = errors.New("host: the tick loop has stopped")

// loop is the state of the tick loop. Its goroutine owns the shard, the journal's driver, the
// replica builder and the links: nothing else touches them while it runs.
type loop struct {
	// requests are functions other goroutines want run between ticks, on the loop's goroutine:
	// the debug service's.
	requests chan func()
	// stopped is closed when the loop has ended.
	stopped chan struct{}
	// wake holds a token whenever the journal's writer has made more of the log durable since the
	// loop last looked: the loop then releases the frames that waited for it, without waiting for
	// its next tick. Capacity 1.
	wake chan struct{}

	paused bool
	// failed is the error that stops the loop, once a tick has returned one.
	failed error

	// own are the inputs the host itself has for the next tick: the debug service's.
	own []cardinal.Input
	// inputs are the inputs of the tick being run: the sessions', then the host's own, which end
	// at fromHost, then each link's, which end at ends[i].
	inputs   []cardinal.Input
	fromHost int
	ends     []int
	// durable is the watermark the sessions and the links were last told.
	durable cardinal.TickNum
	// holds are the ticks whose frames wait for the journal, oldest first from holdHead on, with
	// when each was built: what the hold-time metric is measured from.
	holds    []hold
	holdHead int
	// frameSizes are the sizes of the frames of the tick being run, which are recorded once the
	// tick is done.
	frameSizes []int64
}

// hold is a tick whose frames wait to be durable.
type hold struct {
	tick cardinal.TickNum
	at   time.Time
}

// run is the tick loop. It returns when ctx ends, or with the error that stopped the shard.
func (h *Host) run(ctx context.Context) (err error) {
	l := &h.loop

	defer close(l.stopped)

	l.ends = make([]int, len(h.opts.Links))
	l.durable = h.journal.Durable()

	// The tick the shard was recovered to is durable: a session that opens before the first tick
	// gets its baseline at once.
	h.sessions.Release(l.durable)

	// Every link that recovered is closed, whatever happens next.
	recovered := 0
	defer func() { err = errors.Join(err, h.finish(recovered)) }()

	for i, link := range h.opts.Links {
		if err := link.Recovered(h.shard, h.meta.History, l.durable); err != nil {
			return fmt.Errorf("host: link %d could not recover: %w", i, err)
		}

		recovered = i + 1
	}

	h.observer.live = true
	defer func() { h.observer.live = false }()

	// The schedule is fixed: boundary n is due at start + n intervals, however long the ticks
	// before it took.
	interval := time.Second / time.Duration(h.opts.TickRate)
	next := time.Now().Add(interval)

	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case request := <-l.requests:
			request()
		case <-l.wake:
			h.released(context.Background(), time.Now())
		case <-timer.C:
			h.boundary(interval)

			next = h.schedule(timer, next, interval)
		}

		if l.failed != nil {
			return l.failed
		}
	}
}

// boundary is what happens between two ticks: the sessions and the links are told what became
// durable, the sessions' arrivals are taken, and, unless the shard is paused, the next tick runs.
func (h *Host) boundary(interval time.Duration) {
	began := time.Now()

	// What the journal made durable since the loop last looked goes out first. That is the release
	// phase and no part of the tick: the tick's clock starts when it is over.
	start := h.released(context.Background(), began)

	// At every boundary, paused or not: a paused shard still accepts sessions.
	h.sessions.Poll()

	if h.loop.paused {
		return
	}

	h.tick(start)

	// The interval is the budget of everything the boundary did.
	if time.Since(began) > interval {
		h.metrics.tickOverruns.Add(context.Background(), 1)
	}
}

// schedule arms the timer for the boundary after the one that just ran, and returns when it is
// due. A loop that is late runs its boundaries back to back until it has caught up. One that is
// later than Options.MaxCatchUp ticks gives the excess up: the schedule slips by it, so that a
// stall is not followed by a burst as long as the stall.
func (h *Host) schedule(timer *time.Timer, due time.Time, interval time.Duration) time.Time {
	next := due.Add(interval)
	now := time.Now()

	behind := int64(0)
	if late := now.Sub(next); late > 0 {
		behind = int64(late/interval) + 1
	}

	if limit := int64(h.opts.MaxCatchUp); behind > limit {
		slip := behind - limit
		next = next.Add(time.Duration(slip) * interval)
		behind = limit

		h.metrics.tickSlipped.Add(context.Background(), slip)
	}

	h.metrics.behind.Store(behind)
	timer.Reset(max(0, next.Sub(now)))

	return next
}

// tick admits the inputs of one tick, runs it, and hands out what it produced. start is when the
// boundary began on the tick, before the sessions' arrivals were taken.
func (h *Host) tick(start time.Time) {
	l, m := &h.loop, h.metrics

	ctx, span := m.tracer.Start(context.Background(), spanTick)
	defer span.End()

	h.observer.ctx, h.observer.traced = ctx, span.IsRecording()

	defer func() { h.observer.ctx, h.observer.traced = context.Background(), false }()

	// What the observer measured of the tick's systems is recorded when the tick is over, however
	// it ends, and before the observer lets go of the tick's context.
	defer h.observer.flush()

	// Admit: the sessions' inputs first, in arrival order, then each link's, in link order.
	inputs := h.sessions.Inputs(l.inputs[:0])
	fromSessions := len(inputs)

	inputs = append(inputs, l.own...)
	l.own = l.own[:0]
	l.fromHost = len(inputs)

	for i, link := range h.opts.Links {
		before := len(inputs)

		inputs = link.Admit(inputs)
		if len(inputs) < before {
			l.failed = fmt.Errorf("host: link %d dropped inputs that were not its own", i)

			return
		}

		l.ends[i] = len(inputs)
	}

	l.inputs = inputs
	h.observer.inTick = 0
	admitted := time.Now()

	res, err := h.driver.Tick(cardinal.TickInput{Inputs: inputs})
	if err != nil {
		h.fail(span, err)

		return
	}

	ran := time.Now()

	if h.observer.traced {
		span.SetAttributes(
			attrTickHeight.Int64(int64(res.Tick)), //nolint:gosec // a tick number
			attrTickInputs.Int(len(inputs)),
		)
	}

	built, err := h.publish(ctx, &res, fromSessions)
	if err != nil {
		h.fail(span, err)

		return
	}

	// The bodies belong to whoever admitted them, and are reused from here on.
	clear(l.inputs)

	done := time.Now()

	// What the journal made durable while the tick ran goes to the sessions before anything is
	// recorded: no session waits for a collector. It is not part of the tick's duration.
	h.released(ctx, done)

	// The driver's call is the shard's run of the tick, which the observer timed, and the
	// journal's work around it. A tick that aborted ran twice, and both runs are the tick's.
	inTick := h.observer.inTick
	inJournal := max(ran.Sub(admitted)-inTick, 0)

	m.tickPhase.Record(ctx, admitted.Sub(start).Seconds(), m.phaseAdmit...)
	m.tickPhase.Record(ctx, inTick.Seconds(), m.phaseTick...)
	m.tickPhase.Record(ctx, inJournal.Seconds(), m.phaseJournal...)
	m.tickPhase.Record(ctx, built.Sub(ran).Seconds(), m.phaseBuild...)
	m.tickPhase.Record(ctx, done.Sub(built).Seconds(), m.phaseWrite...)
	m.tickDuration.Record(ctx, done.Sub(start).Seconds())

	h.recordFrames(ctx)
	m.linkInputs.Add(int64(len(inputs) - l.fromHost))
	m.lagTicks.Store(int64(res.Tick - l.durable)) //nolint:gosec // a small difference
}

// recordFrames records the sizes of a tick's frames, which publish left in the loop: like the
// phases, they are recorded after the tick's last timestamp, so that no session waits for a
// collector.
func (h *Host) recordFrames(ctx context.Context) {
	m := h.metrics
	total := int64(0)

	for _, size := range h.loop.frameSizes {
		total += size

		m.sessionFrame.Record(ctx, size)
	}

	m.tickFrame.Record(ctx, total)
}

// publish hands a committed tick to everyone who consumes it: the session service and the links
// get their replies, and the session service the tick's frames, which it holds until the tick is
// durable. It returns when the frames were built.
func (h *Host) publish(ctx context.Context, res *cardinal.TickResult, fromSessions int) (time.Time, error) {
	l, m := &h.loop, h.metrics

	var span trace.Span
	if h.observer.traced {
		_, span = m.tracer.Start(ctx, spanDispatch)
		defer span.End()
	}

	replies := res.Replies
	if len(replies) != len(l.inputs) {
		return time.Time{}, fmt.Errorf(
			"host: tick %d has %d replies for %d inputs", res.Tick, len(replies), len(l.inputs))
	}

	// The session service first: it remembers the replies to its commands, and puts the numbers
	// its clients count in back into them, which the frames then carry.
	h.sessions.Committed(res.Tick, replies[:fromSessions])

	frames, err := h.builder.Build(*res)
	if err != nil {
		return time.Time{}, fmt.Errorf("host: build the frames of tick %d: %w", res.Tick, err)
	}

	built := time.Now()

	// Taken before the next tick: the frames alias the builder's buffers, which the next Build
	// overwrites. The session service copies them here, and holds them until the journal says
	// that the tick is durable.
	h.sessions.Publish(res.Tick, frames)
	l.holds = append(l.holds, hold{tick: res.Tick, at: built})

	l.frameSizes = l.frameSizes[:0]
	for i := range frames {
		l.frameSizes = append(l.frameSizes, int64(frames[i].Len()))
	}

	at := l.fromHost

	for i, link := range h.opts.Links {
		link.Committed(res, replies[at:l.ends[i]])
		at = l.ends[i]
	}

	return built, nil
}

// fail records the error that stops the loop.
func (h *Host) fail(span trace.Span, err error) {
	span.RecordError(err)

	if errors.Is(err, cardinal.ErrShardHalted) {
		h.metrics.halts.Add(context.Background(), 1, h.metrics.haltLive)
	}

	h.loop.failed = err
}

// wakeDurable is the journal's OnDurable: its writer calls it when more of the log is durable. It
// leaves a token for the tick loop, which is the only goroutine that may ask the journal how far.
func (h *Host) wakeDurable() {
	select {
	case h.loop.wake <- struct{}{}:
	default: // The loop has not looked since the last one.
	}
}

// released tells the sessions and the links how far the journal is durable, when that has moved:
// the sessions get the frames that waited for it. began is when the caller started on it, for the
// release phase of the tick metrics, and the time it returns is when it was done: began itself
// when the watermark had not moved, so that a caller that goes on timing reads no second clock.
//
// It runs at every tick boundary, after every tick, and whenever the journal's writer wakes the
// loop between two ticks: a frame waits for its tick's commit record to reach the disk, which it
// does with the next tick's record, and not for the boundary after that as well.
func (h *Host) released(ctx context.Context, began time.Time) time.Time {
	l, m := &h.loop, h.metrics

	durable := h.journal.Durable()
	if durable <= l.durable {
		return began
	}

	l.durable = durable

	// The sessions first: clients wait for these.
	h.sessions.Release(durable)

	now := time.Now()

	n := l.holdHead
	for n < len(l.holds) && l.holds[n].tick <= durable {
		m.framesHeld.Record(ctx, now.Sub(l.holds[n].at).Seconds())
		n++
	}

	if l.holdHead = n; n == len(l.holds) {
		l.holds, l.holdHead = l.holds[:0], 0
	}

	for _, link := range h.opts.Links {
		link.Durable(durable)
	}

	done := time.Now()
	m.tickPhase.Record(ctx, done.Sub(began).Seconds(), m.phaseRelease...)

	return done
}

// finish ends the loop's side of a shutdown, on the loop's goroutine: everything that ran is
// synced, the links are told so, and they are closed.
func (h *Host) finish(recovered int) error {
	ctx, cancel := context.WithTimeout(context.Background(), h.opts.ShutdownTimeout)
	defer cancel()

	var errs []error

	// A halted shard's journal has already made durable what it could.
	if err := h.journal.Sync(ctx); err != nil && h.loop.failed == nil {
		errs = append(errs, fmt.Errorf("host: sync the journal: %w", err))
	}

	h.released(ctx, time.Now())
	h.metrics.lagTicks.Store(int64(h.shard.TickNum() - h.loop.durable)) //nolint:gosec // a small difference

	for i, link := range h.opts.Links[:recovered] {
		if err := link.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("host: close link %d: %w", i, err))
		}
	}

	return errors.Join(errs...)
}

// between runs f on the tick loop's goroutine, between two ticks, and waits for it. It is how
// another goroutine reads or steers the shard.
func (h *Host) between(ctx context.Context, f func()) error {
	l := &h.loop
	done := make(chan struct{})

	request := func() {
		defer close(done)

		f()
	}

	select {
	case l.requests <- request:
	case <-l.stopped:
		return errStopped
	case <-ctx.Done():
		return ctx.Err() //nolint:wrapcheck // the caller's own context
	}

	select {
	case <-done:
		return nil
	case <-l.stopped:
		// The loop may have run the request just before it stopped.
		select {
		case <-done:
			return nil
		default:
			return errStopped
		}
	}
}
