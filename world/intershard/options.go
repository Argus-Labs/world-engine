package intershard

import (
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/metric"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

var (
	// ErrOptions reports options a link cannot be built from.
	ErrOptions = errors.New("isc: invalid options")
	// ErrNoState reports a shard that did not register [NewState]: without it nothing records what
	// the shard has taken, and a durable message delivered twice would be applied twice.
	ErrNoState = errors.New("isc: the shard did not register intershard.NewState")
	// ErrHistory reports a history number of zero. The host draws a random non-zero number when
	// it initializes a shard's storage from nothing and keeps it in host.json; zero means it did
	// neither.
	ErrHistory = errors.New("isc: history must not be zero")
	// ErrStarted reports a second call to Recovered.
	ErrStarted = errors.New("isc: Recovered has already run")
	// ErrNotBound reports a catalog that was not bound to the shard the link was given, or an
	// outbox on the shard that has no wire codec bound.
	ErrNotBound = errors.New("isc: the catalog was not bound to this shard")
	// ErrState reports an Inbox the link cannot read: it was not written by this package.
	ErrState = errors.New("isc: the shard's Inbox is not valid")
	// ErrNotParked reports a Retry or a Drop for a destination the link has not parked.
	ErrNotParked = errors.New("isc: the destination is not parked")
)

// Defaults for the zero Options.
const (
	DefaultMaxInboundPerTick = 256
	DefaultMaxAcksPerTick    = 1024
	DefaultQueueSize         = 1024
	DefaultMaxAckPending     = 4096
	DefaultPublishTimeout    = 5 * time.Second
	DefaultRetryMin          = 20 * time.Millisecond
	DefaultRetryMax          = 2 * time.Second
	DefaultFetchWait         = time.Second
	DefaultAckWait           = 5 * time.Minute
	DefaultDuplicates        = 2 * time.Minute
	DefaultDeadMaxBytes      = 256 << 20
)

// Options configures a [Link].
type Options struct {
	// Address is the address of the shard the link belongs to: "<project>.<shard>".
	Address world.Address
	// Conn is the NATS connection, with JetStream enabled on the server. The link does not close
	// it.
	Conn *nats.Conn
	// Catalog is the shard's bound wire catalog: inbound message bodies are decoded with it.
	Catalog *wire.Catalog
	// TickRate is the shard's tick rate, which turns the age of the oldest outbox message from
	// ticks into time. Zero means world.DefaultTickRate.
	TickRate int
	// Log receives the link's log. The zero value discards it.
	Log zerolog.Logger
	// Meter is where the link's metrics are registered. Nil means the global meter provider.
	Meter metric.Meter

	// MaxInboundPerTick is how many durable messages (and, separately, how many live messages)
	// from other shards one tick may take, and MaxAcksPerTick how many confirmed durable outbox
	// IDs Committed returns per tick. What is over waits for the next tick, in order.
	MaxInboundPerTick int
	MaxAcksPerTick    int
	// QueueSize is how many durable deliveries (and, separately, how many live deliveries) may
	// wait for the tick loop. When the durable queue is full the reader stops pulling; when the
	// live queue is full new live deliveries are dropped.
	QueueSize int
	// MaxAckPending is how many durable deliveries the broker lets wait for their acknowledgement,
	// which comes only when their tick's snapshot is durable.
	MaxAckPending int
	// PublishTimeout bounds every call to the broker. RetryMin and RetryMax bound the pause
	// between attempts, which doubles from one to the other.
	PublishTimeout time.Duration
	RetryMin       time.Duration
	RetryMax       time.Duration
	// FetchWait is how long one pull waits for messages. A reader notices a reconnect or a stop
	// within it.
	FetchWait time.Duration
	// AckWait is how long the broker waits for an acknowledgement before it delivers again,
	// which makes the reader start over. It bounds how long a lost acknowledgement stays lost.
	AckWait time.Duration

	// Duplicates is the inbox stream's duplicate window, at least 100ms. The broker drops a
	// republish inside it; correctness does not depend on it.
	Duplicates time.Duration
	// Replicas is the number of replicas of the shard's streams. Zero means one.
	Replicas int
	// MaxBytes limits the inbox stream. When it is full the broker refuses new messages and the
	// senders hold them in their outboxes. Zero means no limit.
	MaxBytes int64
	// DeadMaxBytes limits the dead-letter stream, which drops its oldest messages when full.
	// Zero means DefaultDeadMaxBytes; a negative number means no limit.
	DeadMaxBytes int64
}

func (o *Options) normalize() error {
	switch {
	case o.Conn == nil:
		return fmt.Errorf("%w: no NATS connection", ErrOptions)
	case o.Catalog == nil:
		return fmt.Errorf("%w: no catalog", ErrOptions)
	case o.TickRate < 0 || o.TickRate > world.MaxTickRate:
		return fmt.Errorf("%w: TickRate must be between 0 and %d", ErrOptions, world.MaxTickRate)
	case o.MaxInboundPerTick < 0 || o.MaxAcksPerTick < 0 || o.QueueSize < 0 ||
		o.MaxAckPending < 0 || o.Replicas < 0 || o.MaxBytes < 0:
		return fmt.Errorf("%w: counts, limits and replicas cannot be negative", ErrOptions)
	case o.PublishTimeout < 0 || o.RetryMin < 0 || o.RetryMax < 0 || o.FetchWait < 0 || o.AckWait < 0:
		return fmt.Errorf("%w: durations cannot be negative", ErrOptions)
	case o.Duplicates != 0 && o.Duplicates < 100*time.Millisecond:
		return fmt.Errorf("%w: a duplicate window is at least 100ms", ErrOptions)
	}

	orDefault(&o.TickRate, world.DefaultTickRate)
	orDefault(&o.MaxInboundPerTick, DefaultMaxInboundPerTick)
	orDefault(&o.MaxAcksPerTick, DefaultMaxAcksPerTick)
	orDefault(&o.QueueSize, DefaultQueueSize)
	orDefault(&o.MaxAckPending, DefaultMaxAckPending)
	orDefault(&o.PublishTimeout, DefaultPublishTimeout)
	orDefault(&o.RetryMin, DefaultRetryMin)
	orDefault(&o.RetryMax, DefaultRetryMax)
	orDefault(&o.FetchWait, DefaultFetchWait)
	orDefault(&o.AckWait, DefaultAckWait)
	orDefault(&o.Duplicates, DefaultDuplicates)
	orDefault(&o.Replicas, 1)

	if o.DeadMaxBytes == 0 {
		o.DeadMaxBytes = DefaultDeadMaxBytes
	}

	o.RetryMax = max(o.RetryMax, o.RetryMin)

	return nil
}

func orDefault[T int | time.Duration](v *T, fallback T) {
	if *v == 0 {
		*v = fallback
	}
}
