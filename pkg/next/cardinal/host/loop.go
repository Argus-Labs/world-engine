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
	// durable is the watermark the links were last told.
	durable cardinal.TickNum
	// frameSizes are the sizes of the frames of the tick being run, which are recorded once the
	// tick is done.
	frameSizes []int64
}

// run is the tick loop. It returns when ctx ends, or with the error that stopped the shard.
func (h *Host) run(ctx context.Context) (err error) {
	l := &h.loop

	defer close(l.stopped)

	l.ends = make([]int, len(h.opts.Links))
	l.durable = h.journal.Durable()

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
		case <-timer.C:
			h.boundary(interval)

			next = h.schedule(timer, next, interval)
		}

		if l.failed != nil {
			return l.failed
		}
	}
}

// boundary is what happens between two ticks: the sessions' arrivals are taken, the links are
// told what became durable, and, unless the shard is paused, the next tick runs.
func (h *Host) boundary(interval time.Duration) {
	start := time.Now()

	// At every boundary, paused or not: a paused shard still accepts sessions.
	h.sessions.Poll()
	h.reportDurable()

	if h.loop.paused {
		return
	}

	h.tick(start)

	if time.Since(start) > interval {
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
// boundary began, before the sessions' arrivals were taken.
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

	// The sizes of the frames, which publish left here: like the phases, they are recorded after
	// the tick's last timestamp, so that no session waits for a collector.
	total := int64(0)

	for _, size := range l.frameSizes {
		total += size

		m.sessionFrame.Record(ctx, size)
	}

	m.tickFrame.Record(ctx, total)
	m.linkInputs.Add(int64(len(inputs) - l.fromHost))
	m.lagTicks.Store(int64(res.Tick - l.durable)) //nolint:gosec // a small difference
}

// publish hands a committed tick to everyone who consumes it: the sessions get its frames, the
// session service and the links their replies. It returns when the frames were built.
func (h *Host) publish(ctx context.Context, res *cardinal.TickResult, fromSessions int) (time.Time, error) {
	l, m := &h.loop, h.metrics

	var span trace.Span
	if h.observer.traced {
		_, span = m.tracer.Start(ctx, spanDispatch)
		defer span.End()
	}

	frames, err := h.builder.Build(*res)
	if err != nil {
		return time.Time{}, fmt.Errorf("host: build the frames of tick %d: %w", res.Tick, err)
	}

	built := time.Now()

	// Queued before the next tick: the frames alias the builder's buffers, which the next Build
	// overwrites. The session service copies them here.
	h.sessions.Publish(frames)

	l.frameSizes = l.frameSizes[:0]
	for i := range frames {
		l.frameSizes = append(l.frameSizes, int64(frames[i].Len()))
	}

	replies := res.Replies
	if len(replies) != len(l.inputs) {
		return built, fmt.Errorf("host: tick %d has %d replies for %d inputs", res.Tick, len(replies), len(l.inputs))
	}

	h.sessions.Committed(res.Tick, replies[:fromSessions])

	at := l.fromHost

	for i, link := range h.opts.Links {
		link.Committed(res, replies[at:l.ends[i]])
		at = l.ends[i]
	}

	h.reportDurable()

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

// reportDurable tells the links how far the journal is synced, when that has moved.
func (h *Host) reportDurable() {
	l := &h.loop

	durable := h.journal.Durable()
	if durable <= l.durable {
		return
	}

	l.durable = durable

	for _, link := range h.opts.Links {
		link.Durable(durable)
	}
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

	h.reportDurable()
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
