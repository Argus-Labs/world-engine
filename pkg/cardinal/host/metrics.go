package host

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

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
)

// scopeName is the instrumentation scope of the host's metrics and spans.
const scopeName = "github.com/argus-labs/world-engine/pkg/cardinal/host"

// Metric names. Keep them stable: dashboards and alerts key on them. The first three are the
// names the first Cardinal used.
const (
	MetricTickDuration     = "cardinal.tick.duration"
	MetricTickOverruns     = "cardinal.tick.overruns"
	MetricTickCommands     = "cardinal.tick.commands"
	MetricTickPhase        = "cardinal.tick.phase.duration"
	MetricTickBehind       = "cardinal.tick.behind"
	MetricTickSlipped      = "cardinal.tick.slipped"
	MetricTickAborts       = "cardinal.tick.aborts"
	MetricSystemDuration   = "cardinal.system.duration"
	MetricCommitDuration   = "cardinal.commit.duration"
	MetricSessionFrameSize = "cardinal.session.frame.size"
	MetricTickFrameSize    = "cardinal.tick.frame.size"
	MetricRepliesHeld      = "cardinal.replies.held.duration"
	MetricRepliesHeldCount = "cardinal.replies.held"
	MetricRepliesReleased  = "cardinal.replies.released"
	MetricSessions         = "cardinal.sessions"
	MetricSessionsDropped  = "cardinal.sessions.dropped"
	MetricSessionGoodbyes  = "cardinal.sessions.goodbyes"
	MetricInputsAdmitted   = "cardinal.inputs.admitted"
	MetricInputsRejected   = "cardinal.inputs.rejected"
	MetricJournalLagTicks  = "cardinal.journal.lag.ticks"
	MetricJournalLagBytes  = "cardinal.journal.lag.bytes"
	MetricSnapshotDuration = "cardinal.snapshot.duration"
	MetricSnapshotSize     = "cardinal.snapshot.size"
	MetricShardHalts       = "cardinal.shard.halts"
)

// Span names and attribute keys. The tick span and its per-system children keep the shape the
// first Cardinal had.
const (
	spanTick     = "cardinal.tick"
	spanCommit   = "cardinal.commit"
	spanDispatch = "cardinal.events.dispatch"

	attrTickHeight   = attribute.Key("cardinal.tick.height")
	attrTickInputs   = attribute.Key("cardinal.tick.commands")
	attrTickPhase    = attribute.Key("cardinal.tick.phase")
	attrSystemName   = attribute.Key("cardinal.system.name")
	attrSystemHook   = attribute.Key("cardinal.system.hook")
	attrInputSource  = attribute.Key("cardinal.input.source")
	attrRejectReason = attribute.Key("cardinal.input.reason")
	attrDropReason   = attribute.Key("cardinal.session.reason")
	attrGoodbye      = attribute.Key("cardinal.goodbye.outcome")
	attrHaltPhase    = attribute.Key("cardinal.halt.phase")
)

// durationBuckets resolve a tick's parts, from a system of a few microseconds to a tick that
// blows a 20 Hz budget. In seconds, the OpenTelemetry unit for durations.
//
//nolint:gochecknoglobals // a constant bucket layout
var durationBuckets = []float64{
	0.000005, 0.00001, 0.000025, 0.00005, 0.0001, 0.00025, 0.0005,
	0.001, 0.0025, 0.005, 0.01, 0.0167, 0.025, 0.0333, 0.05, 0.075, 0.1, 0.25, 0.5, 1,
}

// sizeBuckets resolve a frame, from an empty one to a baseline of a large world. In bytes.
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
	tickAborts     metric.Int64Counter
	systemDuration metric.Float64Histogram
	commitDuration metric.Float64Histogram
	sessionFrame   metric.Int64Histogram
	tickFrame      metric.Int64Histogram
	repliesHeld    metric.Float64Histogram
	snapshotTime   metric.Float64Histogram
	snapshotSize   metric.Int64Histogram
	halts          metric.Int64Counter

	// The options of a value recorded every tick are slices made once: an option passed by itself
	// would be put in a new slice on every call.
	phaseAdmit, phaseTick, phaseJournal, phaseBuild, phaseWrite []metric.RecordOption
	phaseRelease                                                []metric.RecordOption
	haltRecovery, haltLive                                      metric.AddOption

	// What the tick loop publishes for the collection callback.
	behind     atomic.Int64
	lagTicks   atomic.Int64
	linkInputs atomic.Int64

	registration metric.Registration
}

func phase(name string) []metric.RecordOption {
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
		tracer:       tracers.Tracer(scopeName),
		phaseAdmit:   phase("admit"),
		phaseTick:    phase("tick"),
		phaseJournal: phase("journal"),
		phaseBuild:   phase("build"),
		phaseWrite:   phase("write"),
		phaseRelease: phase("release"),
		haltRecovery: metric.WithAttributeSet(attribute.NewSet(attrHaltPhase.String("recovery"))),
		haltLive:     metric.WithAttributeSet(attribute.NewSet(attrHaltPhase.String("live"))),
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
		"Wall time of each tick: admitting its inputs, logging and running it, and queueing its frames "+
			"for the sessions.")
	m.tickPhase = duration(MetricTickPhase,
		"Wall time of each part of a tick on the tick loop: admit (taking the inputs), tick (systems and "+
			"commit), journal (logging the tick, and encoding a snapshot when one is due), build (the frames), "+
			"write (handing out the replies and queueing the frames for the sessions). And release, which is "+
			"no part of a tick's duration: queueing the replies to durable commands of the ticks the journal "+
			"has made durable for their sessions, and telling the links, whenever it has.")
	m.repliesHeld = duration(MetricRepliesHeld,
		"How long each batch of replies to durable commands waited for the journal: from the end of the "+
			"tick that answered them to being queued for their session, once the tick was durable.")
	m.systemDuration = duration(MetricSystemDuration, "Wall time of each run of a system, by system.")
	m.commitDuration = duration(MetricCommitDuration,
		"Wall time of each tick's commit: settling its changes and its digest.")
	m.snapshotTime = duration(MetricSnapshotDuration, "Wall time of each snapshot's write to storage.")
	m.sessionFrame = size(MetricSessionFrameSize, "Size of each frame queued for a session.")
	m.tickFrame = size(MetricTickFrameSize, "Size of all the frames of a tick together.")
	m.snapshotSize = size(MetricSnapshotSize, "Size of each snapshot written to storage.")
	m.tickOverruns = counter(MetricTickOverruns, "{tick}",
		"Ticks that ran longer than the tick interval, putting the shard behind its tick rate.")
	m.tickSlipped = counter(MetricTickSlipped, "{tick}",
		"Ticks the schedule gave up making up for: the shard ran this many ticks fewer than its rate asks.")
	m.tickAborts = counter(MetricTickAborts, "{tick}", "Ticks that aborted because a system panicked.")
	m.halts = counter(MetricShardHalts, "{halt}",
		"Ticks that aborted twice and stopped the shard, by when: found at recovery, or live.")

	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("host: create the metrics: %w", err)
	}

	// A counter exists for a collector from its first Add. The ones a healthy shard never adds to
	// start at zero, so that a dashboard shows nothing wrong and not nothing at all.
	ctx := context.Background()

	m.tickOverruns.Add(ctx, 0)
	m.tickSlipped.Add(ctx, 0)
	m.tickAborts.Add(ctx, 0)
	m.halts.Add(ctx, 0, m.haltRecovery)
	m.halts.Add(ctx, 0, m.haltLive)

	return m, nil
}

// observe registers the instruments that are read when metrics are collected: what the session
// service and the journal count on their own goroutines.
func (m *metrics) observe(
	meters metric.MeterProvider, sessions *transport.Server, log *journal.Journal,
) error {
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
	lagTicks := gauge(MetricJournalLagTicks, "{tick}",
		"Ticks that ran and are not yet durable: what a crash now would lose.")
	lagBytes := gauge(MetricJournalLagBytes, "By", "Bytes of log waiting for the journal's writer.")
	commands := counter(MetricTickCommands, "{command}", "Commands handed to ticks.")
	admitted := counter(MetricInputsAdmitted, "{input}",
		"Inputs handed to ticks, by source: session (commands), notice (session signals), link.")
	rejected := counter(MetricInputsRejected, "{input}",
		"Commands the session service answered itself or dropped, by reason.")
	dropped := counter(MetricSessionsDropped, "{session}",
		"Sessions the shard ended, by reason: superseded, lagged, flooded, stalled.")
	held := counter(MetricRepliesHeldCount, "{reply}",
		"Replies to durable commands that were held until their tick was durable.")
	released := counter(MetricRepliesReleased, "{reply}",
		"Held replies to durable commands that were queued for their session. The others wait, or were "+
			"dropped with a session that ended.")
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
		superseded, lagged = with(attrDropReason, "superseded"), with(attrDropReason, "lagged")
		flooded, stalled   = with(attrDropReason, "flooded"), with(attrDropReason, "stalled")
		observeGoodbyes    = goodbyeObserver(goodbyes, sessions)
	)

	registration, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		stats := sessions.Stats()

		o.ObserveInt64(open, int64(sessions.Sessions()))
		o.ObserveInt64(behind, m.behind.Load())
		o.ObserveInt64(lagTicks, m.lagTicks.Load())
		o.ObserveInt64(lagBytes, int64(log.Stats().PendingBytes))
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
		o.ObserveInt64(dropped, count(stats.Stalled), stalled)
		o.ObserveInt64(held, count(stats.RepliesHeld))
		o.ObserveInt64(released, count(stats.RepliesReleased))
		observeGoodbyes(o)

		return nil
	}, open, behind, lagTicks, lagBytes, commands, admitted, rejected, dropped, held, released, goodbyes)
	if err != nil {
		return fmt.Errorf("host: register the metrics callback: %w", err)
	}

	m.registration = registration

	return nil
}

// goodbyeObserver returns what observes the session service's goodbyes on counter, one series per
// outcome: the goodbyes said, and the streams waited for after them by how they ended.
func goodbyeObserver(counter metric.Int64ObservableCounter, sessions *transport.Server) func(metric.Observer) {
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

// observer times each system and each commit of the live ticks, and opens their spans. The shard
// calls it on the tick loop's goroutine.
//
// It does not record what it measures while the tick runs. A histogram's Record takes a lock and
// walks the collector's own memory, once per system: cheap on a processor that has just done the
// same, and several times dearer at a game's tick rate, where the processor has gone on to other
// things between two ticks. For a shard of some forty systems at 20 Hz that was measured at about
// 15 µs of a tick's median, more on a busy machine, and it stood between a tick's inputs and its
// frames. So the observer keeps the durations, and the tick loop records them, with flush, once
// the tick's frames are with the sessions: the same values, in the same tick's span, a moment
// later.
type observer struct {
	m *metrics
	// live is set by the tick loop while it runs live ticks. The ticks a recovery replays are not
	// timed: they are not the shard's performance.
	live bool
	// ctx is the live tick's context, carrying its span. traced is set when that span records,
	// and the systems then get spans of their own.
	ctx    context.Context //nolint:containedctx // the tick's, set and cleared around each tick
	traced bool

	systems []observed
	inits   []observed

	began time.Time
	span  trace.Span

	// tickBegan is when the run of the tick in progress began, and inTick the time the shard has
	// spent in runs since the tick loop last cleared it: a tick that aborts runs twice.
	tickBegan time.Time
	inTick    time.Duration

	// pending holds what the systems and the commits took since the last flush, in the order
	// they ended. bind gives it room for a tick that runs twice, so that keeping a duration
	// allocates nothing.
	pending []measured
}

// measured is one duration the observer has measured and not yet recorded: a system's, with the
// options that name the system, or a commit's, with none.
type measured struct {
	seconds float64
	system  []metric.RecordOption
}

// observed is one system as the observer reports it.
type observed struct {
	name   string
	record []metric.RecordOption
	start  trace.SpanStartOption
}

// bind tells the observer the shard's systems, which exist only once the shard is built.
func (o *observer) bind(shard *cardinal.Shard) {
	describe := func(systems []cardinal.ScheduledSystem, hook string) []observed {
		out := make([]observed, len(systems))
		for i := range systems {
			name := systems[i].Name
			out[i] = observed{
				name: name,
				record: []metric.RecordOption{
					metric.WithAttributeSet(attribute.NewSet(attrSystemName.String(name))),
				},
				start: trace.WithAttributes(attrSystemName.String(name), attrSystemHook.String(hook)),
			}
		}

		return out
	}

	o.systems = describe(shard.Schedule(), "update")
	o.inits = describe(shard.InitSchedule(), "init")

	// A tick runs every system once and commits once, with the Init systems before it when a run
	// begins; a tick that aborts runs again.
	o.pending = make([]measured, 0, 2*(len(o.systems)+len(o.inits)+1))
}

// flush records what the observer has measured since it was last called. The tick loop calls it
// once per tick, after the tick's frames are queued and while the tick's span is still open.
func (o *observer) flush() {
	for i := range o.pending {
		if p := &o.pending[i]; p.system != nil {
			o.m.systemDuration.Record(o.ctx, p.seconds, p.system...)
		} else {
			o.m.commitDuration.Record(o.ctx, p.seconds)
		}
	}

	clear(o.pending)
	o.pending = o.pending[:0]
}

func (o *observer) system(index int, init bool) *observed {
	systems := o.systems
	if init {
		systems = o.inits
	}

	if index < 0 || index >= len(systems) {
		return nil
	}

	return &systems[index]
}

// TickBegin implements cardinal.Observer.
func (o *observer) TickBegin(cardinal.TickNum) {
	if o.live {
		o.tickBegan = time.Now()
	}
}

// SystemBegin implements cardinal.Observer.
func (o *observer) SystemBegin(index int, init bool) {
	if !o.live {
		return
	}

	if o.traced {
		if sys := o.system(index, init); sys != nil {
			//nolint:spancheck // ended by SystemEnd
			_, o.span = o.m.tracer.Start(o.ctx, sys.name, sys.start)
		}
	}

	o.began = time.Now()
}

// SystemEnd implements cardinal.Observer.
func (o *observer) SystemEnd(index int, init bool) {
	if !o.live {
		return
	}

	elapsed := time.Since(o.began)

	if o.span != nil {
		o.span.End()
		o.span = nil
	}

	if sys := o.system(index, init); sys != nil {
		o.pending = append(o.pending, measured{seconds: elapsed.Seconds(), system: sys.record})
	}
}

// CommitBegin implements cardinal.Observer.
func (o *observer) CommitBegin() {
	if !o.live {
		return
	}

	if o.traced {
		_, o.span = o.m.tracer.Start(o.ctx, spanCommit) //nolint:spancheck // ended by CommitEnd
	}

	o.began = time.Now()
}

// CommitEnd implements cardinal.Observer.
func (o *observer) CommitEnd() {
	if !o.live {
		return
	}

	elapsed := time.Since(o.began)

	if o.span != nil {
		o.span.End()
		o.span = nil
	}

	o.pending = append(o.pending, measured{seconds: elapsed.Seconds()})
}

// TickEnd implements cardinal.Observer.
func (o *observer) TickEnd(cardinal.TickNum, cardinal.TickOutcome) {
	// A system that panicked left its span open.
	if o.span != nil {
		o.span.End()
		o.span = nil
	}

	if o.live {
		o.inTick += time.Since(o.tickBegan)
	}
}

// -------------------------------------------------------------------------------------------------
// Snapshots
// -------------------------------------------------------------------------------------------------

// meteredStorage times the snapshots the journal writes. The journal writes them from its own
// goroutine, behind the tick loop's back.
type meteredStorage struct {
	journal.Storage

	m *metrics
}

// WriteSnapshot implements journal.Storage.
func (s meteredStorage) WriteSnapshot(ctx context.Context, tick uint64, data []byte) error {
	start := time.Now()

	if err := s.Storage.WriteSnapshot(ctx, tick, data); err != nil {
		return err //nolint:wrapcheck // the journal's own storage error, passed through
	}

	s.m.snapshotTime.Record(ctx, time.Since(start).Seconds())
	s.m.snapshotSize.Record(ctx, int64(len(data)))

	return nil
}
