package isc

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// MeterName is the instrumentation scope of the link's metrics: the name to take Options.Meter by
// from a meter provider, such as the host's.
const MeterName = "github.com/argus-labs/world-engine/pkg/next/cardinal/isc"

// Metric names. Keep these stable: dashboards and alerts key on them.
const (
	metricOutboxDepth  = "cardinal.isc.outbox.depth"
	metricOutboxAge    = "cardinal.isc.outbox.oldest_age"
	metricOutboxParked = "cardinal.isc.outbox.parked"
	metricPublished    = "cardinal.isc.outbox.published"
	metricPublishRetry = "cardinal.isc.outbox.publish_errors"
	metricInboxApplied = "cardinal.isc.inbox.applied"
	metricInboxDups    = "cardinal.isc.inbox.duplicates"
	metricInboxDead    = "cardinal.isc.inbox.dead_letters"
	metricInboxOwed    = "cardinal.isc.inbox.dead_letters_owed"
	metricInboxRefused = "cardinal.isc.inbox.replies_not_ok"
	metricInboxQueued  = "cardinal.isc.inbox.queued"
	metricSessions     = "cardinal.isc.inbox.sessions"
)

// Stats is a link's counters. The counts start at zero in every process: they say what this
// process did, not what the shard has done since its genesis.
type Stats struct {
	// OutboxDepth is how many posted messages the shard still holds: posted and not yet
	// acknowledged by a committed OutboxAck. It is exact from Recovered on.
	OutboxDepth int
	// OutboxOldest is the tick that posted the oldest of them, or zero when there is none, and
	// OutboxAge how long ago that was in the shard's own time: ticks since, at the tick rate.
	OutboxOldest cardinal.TickNum
	OutboxAge    time.Duration

	// Posted counts the messages the link learnt of, from the outboxes in Recovered and from
	// committed ticks since. Released counts those handed to a publisher, which happens only once
	// their tick is durable. Published counts the broker's acknowledgements, Republished those
	// among them the broker called duplicates, and PublishErrors the attempts that failed and
	// were made again.
	Posted        uint64
	Released      uint64
	Published     uint64
	Republished   uint64
	PublishErrors uint64
	// Unroutable counts posted messages whose address is not a shard address. They are
	// dead-lettered at the sender and are part of Published.
	Unroutable uint64
	// Parked is how many destinations are parked now: the broker refused the oldest message for
	// each for good, and nothing goes to it until an operator calls Retry or Drop. Dropped counts
	// the messages operators dropped; they are dead-lettered at the sender and are part of
	// DeadLetters.
	Parked  int
	Dropped uint64
	// AcksAdmitted counts the OutboxAcks the link admitted and AcksCommitted the messages they
	// removed.
	AcksAdmitted  uint64
	AcksCommitted uint64

	// Received counts the deliveries the reader took from the broker, a redelivery included.
	Received uint64
	// Admitted counts the messages taken: admitted with their mark. Applied counts those among
	// them whose command a system accepted.
	Admitted uint64
	Applied  uint64
	// Duplicates counts the deliveries of a message at or below its sender's mark.
	Duplicates uint64
	// DeadLetters counts the messages dead-lettered, for any reason.
	DeadLetters uint64
	// DeadLettersOwed is how many dead letters the shard's Inbox records as owed: messages a tick
	// took and lost the commands of, whose dead letters a tick has not yet seen accepted. It is
	// state, read at Recovered and after every tick that changes it.
	DeadLettersOwed int
	// RepliesNotOK counts the inbound commands answered with anything but ok.
	RepliesNotOK uint64
	// Stale counts the deliveries dropped because their session had ended. They come again.
	Stale uint64
	// BrokerAcks counts the deliveries acknowledged to the broker.
	BrokerAcks uint64
	// Sessions counts the reader's sessions: one, plus one for each time it lost its place.
	Sessions uint64
	// Queued is how many deliveries wait for the tick loop.
	Queued int
}

// counters is the link's counters, written from several goroutines.
type counters struct {
	depth      atomic.Int64
	oldest     atomic.Uint64
	tick       atomic.Uint64
	posted     atomic.Uint64
	released   atomic.Uint64
	published  atomic.Uint64
	republish  atomic.Uint64
	pubErrors  atomic.Uint64
	unroutable atomic.Uint64
	ackIn      atomic.Uint64
	ackDone    atomic.Uint64
	received   atomic.Uint64
	admitted   atomic.Uint64
	applied    atomic.Uint64
	duplicates atomic.Uint64
	dead       atomic.Uint64
	notOK      atomic.Uint64
	stale      atomic.Uint64
	brokerAcks atomic.Uint64
	sessions   atomic.Uint64
	owed       atomic.Int64
	dropped    atomic.Uint64
}

// Stats returns the link's counters. It may be called from any goroutine.
func (l *Link) Stats() Stats {
	c := &l.count
	oldest := cardinal.TickNum(c.oldest.Load())

	stats := Stats{
		OutboxDepth:     int(c.depth.Load()),
		OutboxOldest:    oldest,
		Posted:          c.posted.Load(),
		Released:        c.released.Load(),
		Published:       c.published.Load(),
		Republished:     c.republish.Load(),
		PublishErrors:   c.pubErrors.Load(),
		Unroutable:      c.unroutable.Load(),
		Parked:          int(l.send.stalled.Load()),
		Dropped:         c.dropped.Load(),
		AcksAdmitted:    c.ackIn.Load(),
		AcksCommitted:   c.ackDone.Load(),
		Received:        c.received.Load(),
		Admitted:        c.admitted.Load(),
		Applied:         c.applied.Load(),
		Duplicates:      c.duplicates.Load(),
		DeadLetters:     c.dead.Load(),
		DeadLettersOwed: int(c.owed.Load()),
		RepliesNotOK:    c.notOK.Load(),
		Stale:           c.stale.Load(),
		BrokerAcks:      c.brokerAcks.Load(),
		Sessions:        c.sessions.Load(),
		Queued:          len(l.queue),
	}

	if tick := cardinal.TickNum(c.tick.Load()); oldest != 0 && tick > oldest {
		//nolint:gosec // G115: a tick count is far below 2^63 nanoseconds' worth.
		stats.OutboxAge = time.Duration(tick-oldest) * time.Second / time.Duration(l.opts.TickRate)
	}

	return stats
}

// register makes the link's counters observable through OpenTelemetry. The instruments read the
// counters when they are collected, so recording costs the tick loop nothing.
func (l *Link) register() error {
	meter := l.opts.Meter
	if meter == nil {
		meter = otel.Meter(MeterName)
	}

	var (
		errs error
		list []metric.Observable
	)

	gauge := func(name, unit, desc string) metric.Int64ObservableGauge {
		g, err := meter.Int64ObservableGauge(name, metric.WithUnit(unit), metric.WithDescription(desc))
		list = append(list, g)
		errs = errors.Join(errs, err)

		return g
	}

	counter := func(name, unit, desc string) metric.Int64ObservableCounter {
		c, err := meter.Int64ObservableCounter(name, metric.WithUnit(unit), metric.WithDescription(desc))
		list = append(list, c)
		errs = errors.Join(errs, err)

		return c
	}

	depth := gauge(metricOutboxDepth, "{message}",
		"Messages posted to other shards and not yet acknowledged out of the outboxes.")
	queued := gauge(metricInboxQueued, "{message}", "Deliveries from other shards waiting for the tick loop.")
	parked := gauge(metricOutboxParked, "{destination}",
		"Destinations whose oldest message the broker refused for good, waiting for an operator.")
	published := counter(metricPublished, "{message}", "Posted messages the broker accepted.")
	retries := counter(metricPublishRetry, "{attempt}", "Publish attempts that failed and were made again.")
	applied := counter(metricInboxApplied, "{message}", "Messages from other shards a system accepted.")
	dups := counter(metricInboxDups, "{message}", "Deliveries of a message that was already taken.")
	dead := counter(metricInboxDead, "{message}", "Messages dead-lettered instead of applied.")
	owed := gauge(metricInboxOwed, "{message}",
		"Dead letters the shard's state records as owed and no tick has yet seen the broker accept.")
	refused := counter(metricInboxRefused, "{message}", "Inbound commands answered with anything but ok.")
	sessions := counter(metricSessions, "{session}",
		"Times the reader started over at the oldest unacknowledged message.")

	age, err := meter.Float64ObservableGauge(metricOutboxAge, metric.WithUnit("s"),
		metric.WithDescription("Shard time since the oldest unacknowledged outbox message was posted."))
	list = append(list, age)

	errs = errors.Join(errs, err)
	if errs != nil {
		return errs
	}

	attrs := metric.WithAttributes(attribute.String("cardinal.shard", string(l.opts.Address)))

	l.unregister, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		stats := l.Stats()

		o.ObserveInt64(depth, int64(stats.OutboxDepth), attrs)
		o.ObserveInt64(queued, int64(stats.Queued), attrs)
		o.ObserveInt64(parked, int64(stats.Parked), attrs)
		o.ObserveFloat64(age, stats.OutboxAge.Seconds(), attrs)
		o.ObserveInt64(published, signed(stats.Published), attrs)
		o.ObserveInt64(retries, signed(stats.PublishErrors), attrs)
		o.ObserveInt64(applied, signed(stats.Applied), attrs)
		o.ObserveInt64(dups, signed(stats.Duplicates), attrs)
		o.ObserveInt64(dead, signed(stats.DeadLetters), attrs)
		o.ObserveInt64(owed, int64(stats.DeadLettersOwed), attrs)
		o.ObserveInt64(refused, signed(stats.RepliesNotOK), attrs)
		o.ObserveInt64(sessions, signed(stats.Sessions), attrs)

		return nil
	}, list...)

	return err
}

func signed(n uint64) int64 {
	return int64(n) //nolint:gosec // G115: a count of messages does not reach 2^63.
}
