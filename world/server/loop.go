package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/snapshot"
)

// errStopped reports a request to a tick loop that has stopped.
var errStopped = errors.New("host: the tick loop has stopped")

// loop is the state of the tick loop. Its goroutine owns the world, session.Memory, the sync
// builder and the links while it runs.
type loop struct {
	// requests are functions other goroutines want run between ticks, on the loop's goroutine:
	// the debug and link services'.
	requests chan func()
	// stopped is closed when the loop has ended.
	stopped chan struct{}
	// stopping is closed when Serve's context is cancelled.
	stopping <-chan struct{}
	// wake holds a token whenever the snapshot writer has advanced durability or failed. Capacity 1.
	wake chan struct{}

	paused bool
	// failed is the error that stops the loop.
	failed error
	// recovered is how many links completed Recovered and must be closed at shutdown.
	recovered int

	// inputs are the inputs of the tick being run: the sessions' first, then each link's (ending
	// at ends[i]).
	inputs     []world.InputItem
	ends       []int
	linkMsgIDs []string

	// durable is the watermark the links were last told.
	durable world.TickNum
	// lastSubmitted is the latest tick submitted to the snapshot writer (or restored at boot).
	lastSubmitted world.TickNum
	// clearHaltPending triggers a snapshot on the first post-recovery committed tick so the writer
	// clears halt.json once the shard proves it recovered cleanly.
	clearHaltPending bool

	// memoryBuf is reused to encode session.Memory into snapshots without per-snapshot allocs.
	memoryBuf []byte
	// frameSizes are the sizes of the frames of the tick being run, recorded once the tick is done.
	frameSizes []int64
}

// run is the tick loop. It returns when ctx ends, or with the error that stopped the shard.
func (h *Server) run(ctx context.Context, first chan<- struct{}) error {
	l := &h.loop
	l.stopping = ctx.Done()

	defer close(l.stopped)
	defer h.health.playing.Store(false)

	l.ends = make([]int, len(h.opts.Links))
	l.durable = h.recovery.Snapshot
	l.lastSubmitted = h.recovery.Snapshot
	l.clearHaltPending = h.recovery.Halt != nil

	for i, link := range h.opts.Links {
		if err := link.Recovered(h.world, h.meta.History, l.durable, h.poisoned); err != nil {
			l.failed = fmt.Errorf("host: link %d could not recover: %w", i, err)
			return l.failed
		}

		l.recovered = i + 1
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
			h.drainWriter(context.Background(), time.Now())
		case <-timer.C:
			h.boundary(interval)

			if l.failed == nil {
				h.health.progress()
				h.health.playing.Store(!l.paused)

				if first != nil && !l.paused {
					close(first)
					first = nil
				}
			}

			next = h.schedule(timer, next, interval)
		}

		if l.failed != nil {
			return l.failed
		}
	}
}

// boundary is what happens between two ticks: durable snapshot notifications and writer errors are
// drained, sessions' arrivals are taken, and, unless paused, the next tick runs.
func (h *Server) boundary(interval time.Duration) {
	began := time.Now()

	// Drain monotonic durable notifications and fatal writer errors before running a tick.
	start := h.drainWriter(context.Background(), began)
	if h.loop.failed != nil {
		return
	}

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
// later than Options.MaxCatchUp ticks gives the excess up: the schedule slips by it.
func (h *Server) schedule(timer *time.Timer, due time.Time, interval time.Duration) time.Time {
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

// tick admits the inputs of one tick, runs it, publishes its frames and replies, acknowledges
// confirmed outbox entries, and submits a snapshot when due.
func (h *Server) tick(start time.Time) {
	l, m := &h.loop, h.metrics

	ctx, span := m.tracer.Start(context.Background(), spanTick)
	defer span.End()

	h.observer.ctx, h.observer.traced = ctx, span.IsRecording()
	defer func() { h.observer.ctx, h.observer.traced = context.Background(), false }()

	// Record buffered phase and commit durations once the tick finishes.
	defer h.observer.flush()

	// Admit: sessions first in arrival order, then each link in link order.
	inputs, fromSessions, err := h.admitInputs()
	if err != nil {
		l.failed = err
		span.RecordError(err)

		return
	}

	l.inputs = inputs
	h.observer.inTick = 0
	admitted := time.Now()

	res, err := h.world.TickAt(admitted, inputs...)
	if err != nil {
		h.handleTickError(span, err)
		clear(l.inputs)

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
		span.RecordError(err)
		l.failed = err
		clear(l.inputs)

		return
	}

	// The bodies belong to whoever admitted them, and are reused from here on.
	clear(l.inputs)

	written := time.Now()

	periodicDue := h.opts.SnapshotRate > 0 && uint64(res.Tick-l.lastSubmitted) >= h.opts.SnapshotRate
	if res.SnapshotNeeded || periodicDue || l.clearHaltPending {
		if err = h.submitSnapshot(ctx, res.Tick); err != nil {
			span.RecordError(err)
			l.failed = err

			return
		}
	}

	done := time.Now()

	// Drain any durable notifications that arrived while the tick ran, outside tick duration.
	h.drainWriter(ctx, done)

	m.tickPhase.Record(ctx, admitted.Sub(start).Seconds(), m.phaseAdmit...)
	m.tickPhase.Record(ctx, ran.Sub(admitted).Seconds(), m.phaseTick...)
	m.tickPhase.Record(ctx, built.Sub(ran).Seconds(), m.phaseBuild...)
	m.tickPhase.Record(ctx, written.Sub(built).Seconds(), m.phaseWrite...)
	m.tickPhase.Record(ctx, done.Sub(written).Seconds(), m.phaseSnapshot...)
	m.tickDuration.Record(ctx, done.Sub(start).Seconds())

	h.recordFrames(ctx)
	m.linkInputs.Add(int64(len(inputs) - fromSessions))
	m.lagTicks.Store(int64(res.Tick - l.durable)) //nolint:gosec // a small difference
}

func (h *Server) admitInputs() ([]world.InputItem, int, error) {
	l := &h.loop

	inputs := h.sessions.Inputs(l.inputs[:0])
	fromSessions := len(inputs)
	l.linkMsgIDs = l.linkMsgIDs[:0]

	for i, link := range h.opts.Links {
		before := len(inputs)

		var msgIDs []string

		inputs, msgIDs = link.Admit(inputs)

		if len(inputs) < before {
			return nil, 0, fmt.Errorf("host: link %d dropped inputs that were not its own", i)
		}

		l.ends[i] = len(inputs)
		if len(msgIDs) > 0 {
			l.linkMsgIDs = append(l.linkMsgIDs, msgIDs...)
		}
	}

	return inputs, fromSessions, nil
}

// handleTickError handles a mid-tick panic (crash-only halt): logs phase/panic/stack, stops the
// async writer so no older queued snapshot races with halt.json, records halt.json with the exact
// latest durable snapshot tick and the fatal tick's inputs, and halts the loop without writing a
// shutdown snapshot.
func (h *Server) handleTickError(span trace.Span, err error) {
	span.RecordError(err)

	panicErr, isPanic := errors.AsType[*world.PanicError](err)
	if !isPanic {
		h.loop.failed = err
		return
	}

	h.metrics.halts.Add(context.Background(), 1, h.metrics.haltPanic)

	h.log.Error().
		Str("phase", panicErr.Phase).
		Str("panic", fmt.Sprint(panicErr.Panic)).
		Uint64("fatal_tick", uint64(h.world.TickNum()+1)).
		Str("stack", string(panicErr.Stack)).
		Msg("game code panicked: halting shard without writing a shutdown snapshot")

	// Collect in-flight player commands before stopping anything.
	inFlight := h.sessions.InFlight()

	var cmdSeqs []snapshot.CommandSeq
	if len(inFlight) > 0 {
		cmdSeqs = make([]snapshot.CommandSeq, len(inFlight))
		for i, c := range inFlight {
			cmdSeqs[i] = snapshot.CommandSeq{Identity: c.Identity, Space: c.Space, Seq: c.Seq}
		}
	}

	// Stop the writer BEFORE recording halt.json so any previously queued snapshot finishes (or
	// fails) first and cannot later clear halt.json or advance past rec.SnapshotTick.
	snapTick := h.recovery.Snapshot
	if h.writer != nil {
		_ = h.writer.Close()
		if d, ok := h.writer.DurableTick(); ok && d > snapTick {
			snapTick = d
		}

		h.writer = nil
	}

	rec := snapshot.HaltRecord{
		SnapshotTick: snapTick,
		FatalTick:    h.world.TickNum() + 1,
		CommandSeqs:  cmdSeqs,
		LinkMsgIDs:   slices.Clone(h.loop.linkMsgIDs),
		Phase:        panicErr.Phase,
		Panic:        fmt.Sprint(panicErr.Panic),
	}

	if written, recErr := snapshot.RecordHalt(h.opts.SnapshotDir, rec); recErr != nil {
		h.log.Error().Err(recErr).Msg("failed to write halt.json after panic")
	} else {
		h.log.Error().
			Uint64("snapshot_tick", uint64(written.SnapshotTick)).
			Uint64("fatal_tick", uint64(written.FatalTick)).
			Int("halt_count", written.HaltCount).
			Int("command_seqs", len(written.CommandSeqs)).
			Int("link_msg_ids", len(written.LinkMsgIDs)).
			Msg("recorded halt.json for crash-loop protection")
	}

	h.loop.failed = panicErr
}

// submitSnapshot synchronously encodes the world view and session memory into a writer buffer and
// submits it to the async snapshot writer. Must run on the tick loop goroutine (or after the loop
// stops during shutdown).
func (h *Server) submitSnapshot(ctx context.Context, tick world.TickNum) error {
	if h.writer == nil {
		return nil
	}

	var span trace.Span
	if h.observer.traced {
		_, span = h.metrics.tracer.Start(ctx, spanSnapshotEncode)
		defer span.End()
	}

	began := time.Now()
	l := &h.loop
	l.memoryBuf = h.memory.AppendEncode(l.memoryBuf[:0])

	buf, err := snapshot.AppendEncode(
		h.writer.Buffer(),
		h.world.View(),
		h.catalog,
		snapshot.Extra{SessionMemory: l.memoryBuf},
	)
	if err != nil {
		return fmt.Errorf("host: encode snapshot at tick %d: %w", tick, err)
	}

	h.metrics.snapshotEncode.Record(ctx, time.Since(began).Seconds())

	h.snapshots.submitted(tick, len(buf))
	h.writer.Submit(tick, buf)
	l.lastSubmitted = tick
	l.clearHaltPending = false

	return nil
}

// recordFrames records the sizes of a tick's frames after publish completes.
func (h *Server) recordFrames(ctx context.Context) {
	m := h.metrics
	total := int64(0)

	for _, size := range h.loop.frameSizes {
		total += size

		m.sessionFrame.Record(ctx, size)
	}

	m.tickFrame.Record(ctx, total)
}

// publish hands a committed tick to everyone who consumes it: sessions remember replies and get
// frames queued, links get their replies and return broker-confirmed OutboxIDs which are
// acknowledged out of the world before any snapshot for this tick is encoded.
func (h *Server) publish(ctx context.Context, res *world.TickResult, fromSessions int) (time.Time, error) {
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

	// Remember session replies and restore client sequence numbers before building frames.
	framed := *res
	framed.Replies = h.sessions.Committed(res.Tick, replies[:fromSessions])

	frames, err := h.builder.Build(framed)
	if err != nil {
		return time.Time{}, fmt.Errorf("host: build the frames of tick %d: %w", res.Tick, err)
	}

	built := time.Now()

	// Copy and queue frames for sessions before the next Build reuses buffers.
	h.sessions.Publish(res.Tick, frames)

	l.frameSizes = l.frameSizes[:0]
	for i := range frames {
		l.frameSizes = append(l.frameSizes, int64(frames[i].Len()))
	}

	at := fromSessions

	for i, link := range h.opts.Links {
		acked := link.Committed(res, replies[at:l.ends[i]])
		if len(acked) > 0 {
			h.world.AckOutbox(acked...)
		}

		at = l.ends[i]
	}

	return built, nil
}

// wakeLoop leaves a token for the tick loop when snapshot durability advances or fails.
func (h *Server) wakeLoop() {
	select {
	case h.loop.wake <- struct{}{}:
	default:
	}
}

// drainWriter checks for a fatal snapshot writer failure and notifies links when the durable
// snapshot watermark has moved forward.
func (h *Server) drainWriter(ctx context.Context, began time.Time) time.Time {
	l, m := &h.loop, h.metrics

	if err := h.writerError(); err != nil {
		if l.failed == nil {
			m.halts.Add(context.Background(), 1, m.haltSnapshot)

			l.failed = err
		}

		return began
	}

	durable := world.TickNum(h.durableTick.Load())
	if durable <= l.durable {
		return began
	}

	l.durable = durable

	for _, link := range h.opts.Links[:l.recovered] {
		link.Durable(durable)
	}

	done := time.Now()
	m.tickPhase.Record(ctx, done.Sub(began).Seconds(), m.phaseRelease...)

	if cur := h.world.TickNum(); cur >= l.durable {
		m.lagTicks.Store(int64(cur - l.durable)) //nolint:gosec // a small difference
	}

	return done
}

// between runs f on the tick loop's goroutine, between two ticks, and waits for it.
func (h *Server) between(ctx context.Context, f func()) error {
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
		return ctx.Err()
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
