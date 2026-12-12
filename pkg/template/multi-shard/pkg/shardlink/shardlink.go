//cardinal:allow nondet this package wires a shard to its broker and is not part of the simulation

// Package shardlink connects a shard of the project to the others: it gives the Cardinal host
// the inter-shard link (isc) that publishes what the shard's systems post and feeds it what the
// other shards post to it, over the project's NATS server.
//
// A shard's main calls Configure before host.Main:
//
//	host.Configure(shardlink.Configure(bridge.GameShard))
//
// The link is built when the host has recovered the shard from its journal, so the binary's
// other modes (replay, schedule, version) never open a connection. It does not wait for the
// broker either: a shard started before NATS, or without it, serves its players as usual, keeps
// what it posts in its outbox, and delivers when the broker is there.
//
// Configure also bounds the shard's outboxes, so that Post.To refuses a message the broker would
// refuse, in the tick that posts it, and gives the link the host's meter provider for its
// metrics (cardinal.isc.*).
//
// # Operators
//
// A message the broker refuses all the same parks its destination: nothing more goes there until
// an operator retries it or drops the refused message. The link offers those operations to the
// host, which serves them, with the debug service, on the shard's management listener
// (CARDINAL_MANAGEMENT_LISTEN, 127.0.0.1:5001 by default). Every shard has one, so two shards run
// by hand on one machine need a CARDINAL_MANAGEMENT_LISTEN each, as they need a CARDINAL_LISTEN
// each. `world start` gives every shard its own.
//
// # Environment
//
//	CARDINAL_PROJECT   the project the shard belongs to (default "local"); `world start` sets it
//	                   from world.toml
//	CARDINAL_SHARD_ID  the shard's name in the project (default: the name its main passes)
//	NATS_URL           the project's NATS server (default nats://127.0.0.1:4222, where
//	                   `world start` publishes it)
//
// # Replaying a journal
//
// The project is part of each shard's configuration (it is in the address of the shard it posts
// to), and a replay verifies only the ticks of the configuration and the build it runs:
//
//	world replay game                          for the journal `world start` keeps: the image
//	                                           that wrote it replays it, under the container's
//	                                           environment (stop the shard first)
//	world replay ./shards/game --journal DIR   for a journal `go run ./shards/game` wrote: the
//	                                           shard is built under the environment, as by hand
//
// A replay under another configuration or another build replays every tick and verifies none:
// `world replay` says so, and exits with status 3.
package shardlink

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/isc"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
)

// DefaultProject is the project of a shard that is run with no CARDINAL_PROJECT, by hand.
const DefaultProject = "local"

// reconnectWait is the pause between two attempts to reach the broker.
const reconnectWait = time.Second

// Project returns the project the shard belongs to: CARDINAL_PROJECT, or DefaultProject. The
// address of every shard starts with it, so a shard's main hands it to the game's configuration.
func Project() string {
	if project := os.Getenv("CARDINAL_PROJECT"); project != "" {
		return project
	}

	return DefaultProject
}

// Configure returns the function a shard's main registers with host.Configure. It names the
// shard when the environment does not, and attaches the inter-shard link (see Attach), which
// reaches the broker at NATS_URL and logs to the standard error. shard is the shard's name in
// world.toml.
func Configure(shard string) func(*host.Options) {
	return func(opts *host.Options) {
		if opts.Project == "" {
			opts.Project = DefaultProject
		}

		if opts.ShardID == "" {
			opts.ShardID = shard
		}

		Attach(opts, os.Getenv("NATS_URL"), zerolog.New(os.Stderr).With().Timestamp().Logger())
	}
}

// Attach adds the inter-shard link of the shard opts names (Project and ShardID) to its links,
// built with its wire lock, codecs and tick rate, and sets what the link needs of the host, as
// package isc's documentation shows:
//
//   - The outbox limits. A message is measured as the link publishes it (isc.Sizer), and the
//     largest the shard may post is the broker's default max_payload, unless
//     CARDINAL_OUTBOX_MESSAGE_BYTES says otherwise. Post.To then refuses a message the broker
//     would refuse, and the systems see it in the tick that posts it, where it would otherwise
//     park its destination. The limits are part of the journal's config hash, so every mode of
//     the binary needs them, replay's too: a main that calls Attach in host.Configure has them.
//   - The link's metrics, on the host's meter provider: Options.MeterProvider, or else the
//     process's global one, which host.Run installs.
//
// url is the NATS server's URL (empty means nats.DefaultURL), and log receives the link's log.
func Attach(opts *host.Options, url string, log zerolog.Logger) {
	addr := cardinal.ShardAddress(opts.Project, opts.ShardID)

	opts.Outbox.Size = isc.Sizer(addr, opts.Lock, opts.Codecs...)
	if opts.Outbox.MessageBytes == 0 {
		opts.Outbox.MessageBytes = isc.DefaultMaxPayload
	}

	provider := opts.MeterProvider
	if provider == nil {
		provider = otel.GetMeterProvider()
	}

	opts.Links = append(opts.Links, New(Options{
		Address:  addr,
		URL:      url,
		Lock:     opts.Lock,
		Codecs:   opts.Codecs,
		TickRate: opts.TickRate,
		Meter:    provider.Meter(isc.MeterName),
		Log:      log,
	}))
}

// Options says which shard a link belongs to and how it reaches the others.
type Options struct {
	// Address is the shard's own address: "<project>.<shard>".
	Address cardinal.Address
	// URL is the NATS server's URL. Empty means nats.DefaultURL.
	URL string
	// Lock and Codecs are the game's wire lock and generated codecs, as host.Wire takes them:
	// message bodies are encoded and decoded with them.
	Lock   string
	Codecs []wire.Generated
	// TickRate is the shard's tick rate. Zero means cardinal.DefaultTickRate.
	TickRate int
	// Meter receives the link's metrics. Nil means the process's global meter provider's.
	Meter metric.Meter
	// Log receives the link's log. The zero value discards it.
	Log zerolog.Logger
}

// Link is a host.Link that connects to NATS and builds the isc link when the host calls
// Recovered, which is the first moment the shard it serves exists. It is a host.OperableLink:
// the host serves its Parked, Retry and Drop to operators.
type Link struct {
	opts  Options
	conn  *nats.Conn
	inner *isc.Link
}

var _ host.OperableLink = (*Link)(nil)

// New returns a link that has not connected to anything yet.
func New(opts Options) *Link {
	return &Link{opts: opts}
}

// Recovered implements host.Link: it binds the wire catalog to the recovered shard, starts
// connecting to the broker, and starts the isc link.
func (l *Link) Recovered(shard *cardinal.Shard, history uint64, durable cardinal.TickNum) error {
	catalog, err := wire.BindText(shard.Schema(), l.opts.Lock, l.opts.Codecs...)
	if err != nil {
		return fmt.Errorf("shardlink: bind the wire catalog: %w", err)
	}

	url := l.opts.URL
	if url == "" {
		url = nats.DefaultURL
	}

	log := l.opts.Log

	// The connection is made in the background and remade whenever it is lost: the link holds
	// what it could not publish and tries again.
	conn, err := nats.Connect(url,
		nats.Name(string(l.opts.Address)),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(reconnectWait),
		nats.RetryOnFailedConnect(true),
		nats.ConnectHandler(func(*nats.Conn) { log.Info().Str("url", url).Msg("connected to NATS") }),
		nats.ReconnectHandler(func(*nats.Conn) { log.Info().Str("url", url).Msg("reconnected to NATS") }),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			// A connection that the link closed itself reports no error.
			if err != nil {
				log.Warn().Err(err).Str("url", url).Msg("disconnected from NATS; posted messages wait in the outbox")
			}
		}),
	)
	if err != nil {
		return fmt.Errorf("shardlink: connect to NATS at %s: %w", url, err)
	}

	inner, err := isc.New(isc.Options{
		Address:  l.opts.Address,
		Conn:     conn,
		Catalog:  catalog,
		TickRate: l.opts.TickRate,
		Meter:    l.opts.Meter,
		Log:      log,
	})
	if err != nil {
		conn.Close()

		return fmt.Errorf("shardlink: build the link of %s: %w", l.opts.Address, err)
	}

	if err := inner.Recovered(shard, history, durable); err != nil {
		conn.Close()

		return fmt.Errorf("shardlink: start the link of %s: %w", l.opts.Address, err)
	}

	l.conn, l.inner = conn, inner

	return nil
}

// Admit implements host.Link.
func (l *Link) Admit(dst []cardinal.Input) []cardinal.Input {
	if l.inner == nil {
		return dst
	}

	return l.inner.Admit(dst)
}

// Committed implements host.Link.
func (l *Link) Committed(res *cardinal.TickResult, replies []cardinal.Reply) {
	if l.inner != nil {
		l.inner.Committed(res, replies)
	}
}

// Durable implements host.Link.
func (l *Link) Durable(through cardinal.TickNum) {
	if l.inner != nil {
		l.inner.Durable(through)
	}
}

// Close implements host.Link: it stops the isc link and then closes the connection. A link that
// never started has nothing to close.
func (l *Link) Close(ctx context.Context) error {
	if l.inner == nil {
		return nil
	}

	err := l.inner.Close(ctx)
	l.conn.Close()

	if err != nil {
		return fmt.Errorf("shardlink: close the link of %s: %w", l.opts.Address, err)
	}

	return nil
}

// Parked implements host.OperableLink: the destinations the isc link has parked. A link that
// has not started has parked none.
func (l *Link) Parked() []host.ParkedDestination {
	if l.inner == nil {
		return nil
	}

	return l.inner.Parked()
}

// Retry implements host.OperableLink.
func (l *Link) Retry(to cardinal.Address) error {
	if l.inner == nil {
		return fmt.Errorf("shardlink: retry %s: %w", to, isc.ErrNotParked)
	}

	if err := l.inner.Retry(to); err != nil {
		return fmt.Errorf("shardlink: retry %s: %w", to, err)
	}

	return nil
}

// Drop implements host.OperableLink.
func (l *Link) Drop(to cardinal.Address) error {
	if l.inner == nil {
		return fmt.Errorf("shardlink: drop the refused message of %s: %w", to, isc.ErrNotParked)
	}

	if err := l.inner.Drop(to); err != nil {
		return fmt.Errorf("shardlink: drop the refused message of %s: %w", to, err)
	}

	return nil
}
