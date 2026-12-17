//world:allow nondet this package wires a shard to its broker and is not part of the simulation

// Package shardlink connects a shard of the project to the others: it gives the World host
// the inter-shard link that publishes what the shard's systems post and feeds it what the
// other shards post to it, over the project's NATS server.
//
// Configure configures the link and project used by both the game and its journal.
//
// The link is built when the host has recovered the shard from its journal, so the binary's
// other modes (replay, schedule, version) never open a connection. It does not wait for the
// broker either: a shard started before NATS, or without it, serves its players as usual, keeps
// what it posts in its outbox, and delivers when the broker is there.
//
// Configure also bounds the shard's outboxes, so that Post.To refuses a message the broker would
// refuse, in the tick that posts it, and gives the link the host's meter provider for its
// metrics (world.isc.*).
//
// # Operators
//
// A message the broker refuses all the same parks its destination: nothing more goes there until
// an operator retries it or drops the refused message. The link offers those operations to the
// host, which serves them, with the debug service, on the shard's management listener
// (WORLD_MANAGEMENT_LISTEN, 127.0.0.1:5001 by default). Every shard has one, so two shards run
// by hand on one machine need a WORLD_MANAGEMENT_LISTEN each, as they need a WORLD_LISTEN
// each. `world start` gives every shard its own.
//
// # Environment
//
//	WORLD_PROJECT   the project the shard belongs to (default "local"); `world start` sets it
//	                   from world.toml
//	WORLD_SHARD_ID  the shard's name in the project (default: the name its main passes)
//	NATS_URL           the project's NATS server (default nats://127.0.0.1:4222, where
//	                   `world start` publishes it)
//
// # Replaying a journal
//
// The project is part of each shard's configuration (it is in the address of the shard it posts
// to), and a replay verifies only the ticks of the configuration and the build it runs:
//
//	world replay game --docker                 for the journal `world start` keeps: the image
//	                                           that wrote it replays it, under the container's
//	                                           environment (stop the shard first)
//	world replay ./server/game --journal DIR   for a journal `go run ./server/game` wrote: the
//	                                           shard is built under the environment, as by hand
//
// A replay under another configuration or another build replays every tick and verifies none:
// `world replay` says so, and exits with status 3.
package shardlink

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/wire"
)

// DefaultProject is the project of a shard that is run with no WORLD_PROJECT, by hand.
const DefaultProject = "local"

// reconnectWait is the pause between two attempts to reach the broker.
const reconnectWait = time.Second

// invalidNATSURL replaces a NATS URL that cannot be parsed, since the raw string may hold credentials.
const invalidNATSURL = "<invalid NATS URL>"

// errInvalidNATSURL replaces any [*url.Error] so neither the raw URL nor its inner error
// (which can echo password fragments on malformed URLs) can surface in logs or error text.
var errInvalidNATSURL = errors.New("invalid NATS URL")

// Project resolves the address namespace shared by the systems and the link.
func Project() string {
	if project := os.Getenv("WORLD_PROJECT"); project != "" {
		return project
	}

	return DefaultProject
}

// Configure attaches the link after the generated definition supplies its
// protocol. The journal records the same configuration as the systems.
func Configure(shard, project string, config []byte) func(*server.Options) {
	return func(opts *server.Options) {
		opts.Project = project
		opts.ModuleConfig = config

		if opts.ShardID == "" {
			opts.ShardID = shard
		}

		Attach(opts, os.Getenv("NATS_URL"), configureLogger(opts.Log))
	}
}

// configureLogger preserves an existing logger configured on server.Options, or falls back to
// stderr honoring LOG_LEVEL when none was provided.
func configureLogger(existing zerolog.Logger) zerolog.Logger {
	if !reflect.ValueOf(existing).IsZero() {
		return existing
	}

	log := zerolog.New(os.Stderr).With().Timestamp().Logger()

	if raw := os.Getenv("LOG_LEVEL"); raw != "" {
		if level, err := zerolog.ParseLevel(strings.ToLower(raw)); err == nil && level != zerolog.NoLevel {
			log = log.Level(level)
		}
	}

	return log
}

// Attach adds the inter-shard link of the shard opts names (Project and ShardID) to its links,
// built with its wire lock, codecs and tick rate, and sets what the link needs of the host, as
// package intershard's documentation shows:
//
//   - The outbox limits. A message is measured as the link publishes it (intershard.Sizer), and the
//     largest the shard may post is the broker's default max_payload, unless
//     WORLD_OUTBOX_MESSAGE_BYTES says otherwise. Post.To then refuses a message the broker
//     would refuse, and the systems see it in the tick that posts it, where it would otherwise
//     park its destination. The limits are part of the journal's config hash, so every mode of
//     the binary needs them, including replay. Configure sets them before server.Main.
//   - The link's metrics, on the host's meter provider: Options.MeterProvider, or else the
//     process's global one, which server.Run installs.
//
// url is the NATS server's URL (empty means nats.DefaultURL), and log receives the link's log.
func Attach(opts *server.Options, url string, log zerolog.Logger) {
	addr := world.ShardAddress(opts.Project, opts.ShardID)

	opts.Outbox.Size = intershard.Sizer(addr, opts.Lock, opts.Codecs...)
	if opts.Outbox.MessageBytes == 0 {
		opts.Outbox.MessageBytes = intershard.DefaultMaxPayload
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
		Meter:    provider.Meter(intershard.MeterName),
		Log:      log,
	}))
}

// Options says which shard a link belongs to and how it reaches the others.
type Options struct {
	// Address is the shard's own address: "<project>.<shard>".
	Address world.Address
	// URL is the NATS server's URL. Empty means nats.DefaultURL.
	URL string
	// Lock and Codecs are the game's wire lock and generated codecs:
	// message bodies are encoded and decoded with them.
	Lock   string
	Codecs []wire.Generated
	// TickRate is the shard's tick rate. Zero means world.DefaultTickRate.
	TickRate int
	// Meter receives the link's metrics. Nil means the process's global meter provider's.
	Meter metric.Meter
	// Log receives the link's log. The zero value discards it.
	Log zerolog.Logger
}

// Link is a server.Link that connects to NATS and builds the inter-shard link when the host calls
// Recovered, which is the first moment the shard it serves exists. It is a server.OperableLink:
// the host serves its Parked, Retry and Drop to operators.
type Link struct {
	opts Options

	mu    sync.RWMutex
	conn  *nats.Conn
	inner *intershard.Link
}

var _ server.OperableLink = (*Link)(nil)

// New returns a link that has not connected to anything yet.
func New(opts Options) *Link {
	return &Link{opts: opts}
}

// Recovered implements server.Link: it binds the wire catalog to the recovered shard, starts
// connecting to the broker, and starts the inter-shard link.
func (l *Link) Recovered(shard *world.World, history uint64, durable world.TickNum) error {
	catalog, err := wire.BindText(shard.Schema(), l.opts.Lock, l.opts.Codecs...)
	if err != nil {
		return fmt.Errorf("shardlink: bind the wire catalog: %w", err)
	}

	rawURL := l.opts.URL
	if rawURL == "" {
		rawURL = nats.DefaultURL
	}

	safeURL := redactNATSURL(rawURL)
	log := l.opts.Log

	// The connection is made in the background and remade whenever it is lost: the link holds
	// what it could not publish and tries again.
	conn, err := nats.Connect(rawURL, l.natsOptions(safeURL)...)
	if err != nil {
		return fmt.Errorf("shardlink: connect to NATS at %s: %w", safeURL, sanitizeURLError(err))
	}

	inner, err := intershard.New(intershard.Options{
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

	l.mu.Lock()
	l.conn, l.inner = conn, inner
	l.mu.Unlock()

	return nil
}

func (l *Link) innerLink() *intershard.Link {
	l.mu.RLock()
	inner := l.inner
	l.mu.RUnlock()

	return inner
}

// Admit implements server.Link.
func (l *Link) Admit(dst []world.Input) []world.Input {
	inner := l.innerLink()
	if inner == nil {
		return dst
	}

	return inner.Admit(dst)
}

// Committed implements server.Link.
func (l *Link) Committed(res *world.TickResult, replies []world.Reply) {
	if inner := l.innerLink(); inner != nil {
		inner.Committed(res, replies)
	}
}

// Durable implements server.Link.
func (l *Link) Durable(through world.TickNum) {
	if inner := l.innerLink(); inner != nil {
		inner.Durable(through)
	}
}

// Close implements server.Link: it stops the inter-shard link and then closes the connection. A link that
// never started, or was already closed, has nothing to close.
func (l *Link) Close(ctx context.Context) error {
	l.mu.Lock()
	inner, conn := l.inner, l.conn
	l.inner, l.conn = nil, nil
	l.mu.Unlock()

	if inner == nil {
		return nil
	}

	err := inner.Close(ctx)
	conn.Close()

	if err != nil {
		return fmt.Errorf("shardlink: close the link of %s: %w", l.opts.Address, err)
	}

	return nil
}

// Parked implements server.OperableLink: the destinations the inter-shard link has parked. A link that
// has not started has parked none.
func (l *Link) Parked() []server.ParkedDestination {
	inner := l.innerLink()
	if inner == nil {
		return nil
	}

	return inner.Parked()
}

// Retry implements server.OperableLink.
func (l *Link) Retry(to world.Address) error {
	inner := l.innerLink()
	if inner == nil {
		return fmt.Errorf("shardlink: retry %s: %w", to, intershard.ErrNotParked)
	}

	if err := inner.Retry(to); err != nil {
		return fmt.Errorf("shardlink: retry %s: %w", to, err)
	}

	return nil
}

// Drop implements server.OperableLink.
func (l *Link) Drop(to world.Address) error {
	inner := l.innerLink()
	if inner == nil {
		return fmt.Errorf("shardlink: drop the refused message of %s: %w", to, intershard.ErrNotParked)
	}

	if err := inner.Drop(to); err != nil {
		return fmt.Errorf("shardlink: drop the refused message of %s: %w", to, err)
	}

	return nil
}

// natsOptions builds the nats.Connect options for the link, redacting any credentials from
// URLs and URL errors logged by connection lifecycle handlers.
func (l *Link) natsOptions(safeURL string) []nats.Option {
	log := l.opts.Log
	loggedURL := func(nc *nats.Conn) string {
		if nc != nil {
			if connected := redactNATSServerURL(nc.ConnectedUrl()); connected != "" {
				return connected
			}
		}

		return safeURL
	}

	return []nats.Option{
		nats.Name(string(l.opts.Address)),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(reconnectWait),
		nats.RetryOnFailedConnect(true),
		nats.ConnectHandler(func(nc *nats.Conn) {
			log.Info().Str("url", loggedURL(nc)).Msg("connected to NATS")
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) {
			log.Info().Str("url", loggedURL(nc)).Msg("reconnected to NATS")
		}),
		nats.DisconnectErrHandler(func(nc *nats.Conn, err error) {
			// A connection that the link closed itself reports no error.
			if err != nil {
				log.Warn().Err(sanitizeURLError(err)).Str("url", loggedURL(nc)).
					Msg("disconnected from NATS; posted messages wait in the outbox")
			}
		}),
	}
}

// sanitizeURLError replaces any [*url.Error] with a fixed error so neither raw URLs nor inner
// parse errors (which may echo password fragments) can surface in error text.
func sanitizeURLError(err error) error {
	if _, ok := errors.AsType[*url.Error](err); ok {
		return errInvalidNATSURL
	}

	return err
}

// redactNATSURL returns a configured NATS URL, or a comma-separated list of them, safe to log.
// It splits the list the way nats.go does and redacts each server with redactNATSServerURL.
func redactNATSURL(raw string) string {
	var servers []string

	for s := range strings.SplitSeq(raw, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}

		servers = append(servers, redactNATSServerURL(s))
	}

	return strings.Join(servers, ",")
}

// redactNATSServerURL returns a single NATS server URL safe to log. It keeps only the scheme and
// host, so userinfo (user, password, or token) never reaches the output.
func redactNATSServerURL(s string) string {
	if s == "" {
		return ""
	}

	// Without this, url.Parse reads "user:pass@host" as scheme "user" with an opaque remainder.
	if !strings.Contains(s, "://") {
		s = "nats://" + s
	}

	u, err := url.Parse(s)
	if err != nil || u.Opaque != "" || u.Host == "" || u.Fragment != "" {
		return invalidNATSURL
	}

	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}
