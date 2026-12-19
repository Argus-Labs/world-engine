package server

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

// Preserve the instrumentation scope used by deployed dashboards.
const scopeName = "github.com/argus-labs/world-engine/pkg/world/host"

// Metric names. Keep them stable: dashboards and alerts key on them.
const (
	MetricTickDuration           = "world.tick.duration"
	MetricTickOverruns           = "world.tick.overruns"
	MetricTickCommands           = "world.tick.commands"
	MetricTickPhase              = "world.tick.phase.duration"
	MetricTickBehind             = "world.tick.behind"
	MetricTickSlipped            = "world.tick.slipped"
	MetricPhaseDuration          = "world.phase.duration"
	MetricCommitDuration         = "world.commit.duration"
	MetricSessionFrameSize       = "world.session.frame.size"
	MetricTickFrameSize          = "world.tick.frame.size"
	MetricSessions               = "world.sessions"
	MetricSessionsDropped        = "world.sessions.dropped"
	MetricSessionsRefused        = "world.sessions.refused"
	MetricSessionGoodbyes        = "world.sessions.goodbyes"
	MetricInputsAdmitted         = "world.inputs.admitted"
	MetricInputsRejected         = "world.inputs.rejected"
	MetricSnapshotLagTicks       = "world.snapshot.lag.ticks"
	MetricSnapshotEncodeDuration = "world.snapshot.encode.duration"
	MetricSnapshotDuration       = "world.snapshot.duration"
	MetricSnapshotSize           = "world.snapshot.size"
	MetricShardHalts             = "world.shard.halts"
)

// Span names and attribute keys.
const (
	spanTick           = "world.tick"
	spanCommit         = "world.commit"
	spanDispatch       = "world.events.dispatch"
	spanSnapshotEncode = "world.snapshot.encode"

	attrTickHeight    = attribute.Key("world.tick.height")
	attrTickInputs    = attribute.Key("world.tick.commands")
	attrTickPhase     = attribute.Key("world.tick.phase")
	attrPhaseName     = attribute.Key("world.phase.name")
	attrInputSource   = attribute.Key("world.input.source")
	attrRejectReason  = attribute.Key("world.input.reason")
	attrSessionReason = attribute.Key("world.session.reason")
	attrGoodbye       = attribute.Key("world.goodbye.outcome")
	attrHaltReason    = attribute.Key("world.halt.reason")
)

// durationBuckets resolve a tick's parts, from a phase of a few microseconds to a tick that
// blows a 20 Hz budget. In seconds, the OpenTelemetry unit for durations.
//
//nolint:gochecknoglobals // a constant bucket layout
var durationBuckets = []float64{
	0.000005, 0.00001, 0.000025, 0.00005, 0.0001, 0.00025, 0.0005,
	0.001, 0.0025, 0.005, 0.01, 0.0167, 0.025, 0.0333, 0.05, 0.075, 0.1, 0.25, 0.5, 1,
}

// sizeBuckets resolve a frame or snapshot, from an empty one to a large world. In bytes.
//
//nolint:gochecknoglobals // a constant bucket layout
var sizeBuckets = []float64{
	16, 64, 256, 1 << 10, 4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20, 4 << 20, 16 << 20, 64 << 20,
}

// metrics are the host's instruments. Everything the tick loop records is synchronous and
// allocates nothing; what other goroutines own is read by a callback when the metrics are
// collected.
type metrics struct {
	tracer trace.Tracer

	tickDuration   metric.Float64Histogram
	tickPhase      metric.Float64Histogram
	tickOverruns   metric.Int64Counter
	tickSlipped    metric.Int64Counter
	phaseDuration  metric.Float64Histogram
	commitDuration metric.Float64Histogram
	sessionFrame   metric.Int64Histogram
	tickFrame      metric.Int64Histogram
	snapshotEncode metric.Float64Histogram
	snapshotTime   metric.Float64Histogram
	snapshotSize   metric.Int64Histogram
	halts          metric.Int64Counter

	// The options of a value recorded every tick are slices made once: an option passed by itself
	// would be put in a new slice on every call.
	phaseAdmit, phaseTick, phaseBuild, phaseWrite, phaseSnapshot []metric.RecordOption
	phaseRelease                                                 []metric.RecordOption
	haltPanic, haltSnapshot, haltCrashLoop                       metric.AddOption

	// What the tick loop publishes for the collection callback.
	behind     atomic.Int64
	lagTicks   atomic.Int64
	linkInputs atomic.Int64

	registration metric.Registration
}

func phaseOption(name string) []metric.RecordOption {
	return []metric.RecordOption{metric.WithAttributeSet(attribute.NewSet(attrTickPhase.String(name)))}
}

func newMetrics(meters metric.MeterProvider, tracers trace.TracerProvider) (*metrics, error) {
	if meters == nil {
		meters = otel.GetMeterProvider()
	}

	if tracers == nil {
		tracers = otel.GetTracerProvider()
	}

	meter := meters.Meter(scopeName)
	m := &metrics{
		tracer:        tracers.Tracer(scopeName),
		phaseAdmit:    phaseOption("admit"),
		phaseTick:     phaseOption("tick"),
		phaseBuild:    phaseOption("build"),
		phaseWrite:    phaseOption("write"),
		phaseSnapshot: phaseOption("snapshot"),
		phaseRelease:  phaseOption("release"),
		haltPanic:     metric.WithAttributeSet(attribute.NewSet(attrHaltReason.String("panic"))),
		haltSnapshot:  metric.WithAttributeSet(attribute.NewSet(attrHaltReason.String("snapshot"))),
		haltCrashLoop: metric.WithAttributeSet(attribute.NewSet(attrHaltReason.String("crash_loop"))),
	}

	var errs []error

	duration := func(name, description string) metric.Float64Histogram {
		h, err := meter.Float64Histogram(name, metric.WithUnit("s"), metric.WithDescription(description),
			metric.WithExplicitBucketBoundaries(durationBuckets...))
		errs = append(errs, err)

		return h
	}
	size := func(name, description string) metric.Int64Histogram {
		h, err := meter.Int64Histogram(name, metric.WithUnit("By"), metric.WithDescription(description),
			metric.WithExplicitBucketBoundaries(sizeBuckets...))
		errs = append(errs, err)

		return h
	}
	counter := func(name, unit, description string) metric.Int64Counter {
		c, err := meter.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(description))
		errs = append(errs, err)

		return c
	}

	m.tickDuration = duration(MetricTickDuration,
		"Wall time of each tick: admitting its inputs, running and committing it, queueing its frames, "+
			"and encoding a snapshot when one is due.")
	m.tickPhase = duration(MetricTickPhase,
		"Wall time of each part of a tick on the tick loop: admit (taking the inputs), tick (update and "+
			"commit), build (the frames), write (handing out the replies and queueing the frames), snapshot "+
			"(encoding a snapshot when due). And release, which is no part of a tick's duration: telling "+
			"links how far snapshots are durable.")
	m.phaseDuration = duration(MetricPhaseDuration, "Wall time of each named ctx.Phase, by world.phase.name.")
	m.commitDuration = duration(MetricCommitDuration, "Wall time of each tick's commit: settling its changes.")
	m.snapshotEncode = duration(MetricSnapshotEncodeDuration, "Wall time spent encoding a snapshot on the tick loop.")
	m.snapshotTime = duration(MetricSnapshotDuration, "Wall time from snapshot submission to fsync on disk.")
	m.sessionFrame = size(MetricSessionFrameSize, "Size of each frame queued for a session.")
	m.tickFrame = size(MetricTickFrameSize, "Size of all the frames of a tick together.")
	m.snapshotSize = size(MetricSnapshotSize, "Size of each snapshot written to storage.")
	m.tickOverruns = counter(MetricTickOverruns, "{tick}",
		"Ticks that ran longer than the tick interval, putting the shard behind its tick rate.")
	m.tickSlipped = counter(MetricTickSlipped, "{tick}",
		"Ticks the schedule gave up making up for: the shard ran this many ticks fewer than its rate asks.")
	m.halts = counter(MetricShardHalts, "{halt}",
		"Shard halts, by world.halt.reason: panic, snapshot or crash_loop.")

	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("host: create the metrics: %w", err)
	}

	// A counter exists for a collector from its first Add. The ones a healthy shard never adds to
	// start at zero, so that a dashboard shows nothing wrong and not nothing at all.
	ctx := context.Background()

	m.tickOverruns.Add(ctx, 0)
	m.tickSlipped.Add(ctx, 0)
	m.halts.Add(ctx, 0, m.haltPanic)
	m.halts.Add(ctx, 0, m.haltSnapshot)
	m.halts.Add(ctx, 0, m.haltCrashLoop)

	return m, nil
}

// observe registers the instruments that are read when metrics are collected: what the session
// service and tick loop track asynchronously.
func (m *metrics) observe(meters metric.MeterProvider, sessions *session.Server) error {
	if meters == nil {
		meters = otel.GetMeterProvider()
	}

	meter := meters.Meter(scopeName)

	var errs []error

	gauge := func(name, unit, description string) metric.Int64ObservableGauge {
		g, err := meter.Int64ObservableGauge(name, metric.WithUnit(unit), metric.WithDescription(description))
		errs = append(errs, err)

		return g
	}
	counter := func(name, unit, description string) metric.Int64ObservableCounter {
		c, err := meter.Int64ObservableCounter(name, metric.WithUnit(unit), metric.WithDescription(description))
		errs = append(errs, err)

		return c
	}

	open := gauge(MetricSessions, "{session}", "Open sessions.")
	behind := gauge(MetricTickBehind, "{tick}", "Ticks the loop is behind its schedule.")
	lagTicks := gauge(MetricSnapshotLagTicks, "{tick}",
		"Ticks that committed since the last durable snapshot: what a crash now would lose.")
	commands := counter(MetricTickCommands, "{command}", "Commands handed to ticks.")
	admitted := counter(MetricInputsAdmitted, "{input}",
		"Inputs handed to ticks, by source: session (commands), notice (session signals), link.")
	rejected := counter(MetricInputsRejected, "{input}",
		"Commands the session service answered itself or dropped, by reason.")
	dropped := counter(MetricSessionsDropped, "{session}",
		"Sessions the shard ended, by reason: superseded, lagged, flooded.")
	refused := counter(MetricSessionsRefused, "{session}", "New sessions refused by reason: capacity or schema.")
	goodbyes := counter(MetricSessionGoodbyes, "{session}",
		"Sessions the shard ended and said goodbye to (said), and the streams it waited for after, by "+
			"how they ended: answered, gone, unanswered, cut, unwritten.")

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("host: create the metrics: %w", err)
	}

	with := func(key attribute.Key, value string) metric.ObserveOption {
		return metric.WithAttributeSet(attribute.NewSet(key.String(value)))
	}

	var (
		fromSession, fromNotice, fromLink = with(attrInputSource, "session"), with(attrInputSource, "notice"),
			with(attrInputSource, "link")
		duplicate, stale, limited = with(attrRejectReason, "duplicate"), with(attrRejectReason, "stale"),
			with(attrRejectReason, "rate_limited")
		unknown, malformed = with(attrRejectReason, "unknown"), with(attrRejectReason, "malformed")
		orphaned           = with(attrRejectReason, "orphaned")
		superseded, lagged = with(attrSessionReason, "superseded"), with(attrSessionReason, "lagged")
		flooded            = with(attrSessionReason, "flooded")
		capacity, schema   = with(attrSessionReason, "capacity"), with(attrSessionReason, "schema")
		observeGoodbyes    = goodbyeObserver(goodbyes, sessions)
	)

	registration, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		stats := sessions.Stats()

		o.ObserveInt64(open, int64(sessions.Sessions()))
		o.ObserveInt64(behind, m.behind.Load())
		o.ObserveInt64(lagTicks, m.lagTicks.Load())
		o.ObserveInt64(commands, count(stats.Admitted))
		o.ObserveInt64(admitted, count(stats.Admitted), fromSession)
		o.ObserveInt64(admitted, count(stats.Notices), fromNotice)
		o.ObserveInt64(admitted, m.linkInputs.Load(), fromLink)
		o.ObserveInt64(rejected, count(stats.Duplicate), duplicate)
		o.ObserveInt64(rejected, count(stats.Stale), stale)
		o.ObserveInt64(rejected, count(stats.RateLimited), limited)
		o.ObserveInt64(rejected, count(stats.Unknown), unknown)
		o.ObserveInt64(rejected, count(stats.Malformed), malformed)
		o.ObserveInt64(rejected, count(stats.Orphaned), orphaned)
		o.ObserveInt64(dropped, count(stats.Superseded), superseded)
		o.ObserveInt64(dropped, count(stats.Lagged), lagged)
		o.ObserveInt64(dropped, count(stats.Flooded), flooded)
		o.ObserveInt64(refused, count(stats.AtCapacity), capacity)
		o.ObserveInt64(refused, count(stats.Refused), schema)
		observeGoodbyes(o)

		return nil
	}, open, behind, lagTicks, commands, admitted, rejected, dropped, refused, goodbyes)
	if err != nil {
		return fmt.Errorf("host: register the metrics callback: %w", err)
	}

	m.registration = registration

	return nil
}

// goodbyeObserver returns what observes the session service's goodbyes on counter, one series per
// outcome: the goodbyes said, and the streams waited for after them by how they ended.
func goodbyeObserver(counter metric.Int64ObservableCounter, sessions *session.Server) func(metric.Observer) {
	outcome := func(value string) metric.ObserveOption {
		return metric.WithAttributeSet(attribute.NewSet(attrGoodbye.String(value)))
	}

	said, answered, gone := outcome("said"), outcome("answered"), outcome("gone")
	unanswered, cut, unwritten := outcome("unanswered"), outcome("cut"), outcome("unwritten")

	return func(o metric.Observer) {
		byes := sessions.Goodbyes()
		o.ObserveInt64(counter, count(byes.Said), said)
		o.ObserveInt64(counter, count(byes.Answered), answered)
		o.ObserveInt64(counter, count(byes.Gone), gone)
		o.ObserveInt64(counter, count(byes.Unanswered), unanswered)
		o.ObserveInt64(counter, count(byes.Cut), cut)
		o.ObserveInt64(counter, count(byes.Unwritten), unwritten)
	}
}

func count(n uint64) int64 {
	return int64(n) //nolint:gosec // a count
}

// close stops the collection callback.
func (m *metrics) close() {
	if m.registration != nil {
		_ = m.registration.Unregister()
	}
}

// -------------------------------------------------------------------------------------------------
// The shard's observer
// -------------------------------------------------------------------------------------------------

// observer times each ctx.Phase and commit of live ticks, and opens their spans. The shard calls
// it on the tick loop's goroutine.
//
// Measurements are buffered in pending and recorded by flush once the tick's frames are queued so
// histogram locks stay off the critical path between inputs and client frames.
type observer struct {
	m *metrics
	// live is set by the tick loop while it runs live ticks.
	live bool
	// ctx is the live tick's context, carrying its span. traced is set when that span records,
	// and phases/commits then get child spans of their own.
	ctx    context.Context //nolint:containedctx // the tick's, set and cleared around each tick
	traced bool

	// phaseOpts caches RecordOption slices per phase name to avoid per-tick allocations.
	phaseOpts map[string][]metric.RecordOption
	// stack holds currently open nested ctx.Phase entries.
	stack []openPhase

	commitBegan time.Time
	commitSpan  trace.Span

	// tickBegan is when the run of the tick in progress began, and inTick the time spent in
	// World.TickAt during the current tick.
	tickBegan time.Time
	inTick    time.Duration

	// pending holds what phases and commits took since the last flush.
	pending []measured
}

var _ world.Observer = (*observer)(nil)

type openPhase struct {
	name  string
	began time.Time
	ctx   context.Context //nolint:containedctx // child span context for nested phases
	span  trace.Span
}

// measured is one duration the observer has measured and not yet recorded: a named phase's, with
// the options that name it, or a commit's, with none.
type measured struct {
	seconds float64
	phase   []metric.RecordOption
}

func newObserver(m *metrics) *observer {
	return &observer{
		m:         m,
		ctx:       context.Background(),
		phaseOpts: make(map[string][]metric.RecordOption),
		pending:   make([]measured, 0, 16),
	}
}

func (o *observer) phaseOpt(name string) []metric.RecordOption {
	if opt, ok := o.phaseOpts[name]; ok {
		return opt
	}

	opt := []metric.RecordOption{metric.WithAttributeSet(attribute.NewSet(attrPhaseName.String(name)))}
	o.phaseOpts[name] = opt

	return opt
}

// flush records what the observer has measured since it was last called. The tick loop calls it
// once per tick, after the tick's frames are queued and while the tick's span is still open.
func (o *observer) flush() {
	for i := range o.pending {
		if p := &o.pending[i]; p.phase != nil {
			o.m.phaseDuration.Record(o.ctx, p.seconds, p.phase...)
		} else {
			o.m.commitDuration.Record(o.ctx, p.seconds)
		}
	}

	clear(o.pending)
	o.pending = o.pending[:0]
}

// TickBegin implements world.Observer.
func (o *observer) TickBegin(world.TickNum) {
	if o.live {
		o.tickBegan = time.Now()
	}
}

// PhaseBegin implements world.Observer.
func (o *observer) PhaseBegin(name string) {
	if !o.live {
		return
	}

	parentCtx := o.ctx
	if n := len(o.stack); n > 0 && o.stack[n-1].ctx != nil {
		parentCtx = o.stack[n-1].ctx
	}

	var (
		childCtx context.Context
		span     trace.Span
	)

	if o.traced {
		childCtx, span = o.m.tracer.Start(parentCtx, name, trace.WithAttributes(attrPhaseName.String(name)))
	}

	o.stack = append(o.stack, openPhase{
		name:  name,
		began: time.Now(),
		ctx:   childCtx,
		span:  span,
	})
}

// PhaseEnd implements world.Observer.
func (o *observer) PhaseEnd(name string) {
	if !o.live {
		return
	}

	n := len(o.stack)
	if n == 0 {
		return
	}

	top := o.stack[n-1]
	o.stack[n-1] = openPhase{}
	o.stack = o.stack[:n-1]

	elapsed := time.Since(top.began)

	if top.span != nil {
		top.span.End()
	}

	phaseName := top.name
	if phaseName == "" {
		phaseName = name
	}

	o.pending = append(o.pending, measured{seconds: elapsed.Seconds(), phase: o.phaseOpt(phaseName)})
}

// CommitBegin implements world.Observer.
func (o *observer) CommitBegin() {
	if !o.live {
		return
	}

	if o.traced {
		_, o.commitSpan = o.m.tracer.Start(o.ctx, spanCommit) //nolint:spancheck // ended by CommitEnd or TickEnd
	}

	o.commitBegan = time.Now()
}

// CommitEnd implements world.Observer.
func (o *observer) CommitEnd() {
	if !o.live {
		return
	}

	elapsed := time.Since(o.commitBegan)

	if o.commitSpan != nil {
		o.commitSpan.End()
		o.commitSpan = nil
	}

	o.pending = append(o.pending, measured{seconds: elapsed.Seconds()})
}

// TickEnd implements world.Observer.
func (o *observer) TickEnd(world.TickNum, world.TickOutcome) {
	// Unwind any phase or commit spans left open by a panic.
	for i := len(o.stack) - 1; i >= 0; i-- {
		if o.stack[i].span != nil {
			o.stack[i].span.End()
		}

		o.stack[i] = openPhase{}
	}

	o.stack = o.stack[:0]

	if o.commitSpan != nil {
		o.commitSpan.End()
		o.commitSpan = nil
	}

	if o.live {
		o.inTick += time.Since(o.tickBegan)
	}
}
