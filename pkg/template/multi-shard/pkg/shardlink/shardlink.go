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
// to), and a journal replays only under the configuration it was written under:
//
//	world replay game --journal DIR            for a journal `world start` wrote: the shard is
//	                                           built under world.toml's project
//	world replay ./shards/game --journal DIR   for a journal `go run ./shards/game` wrote: the
//	                                           shard is built under the environment, as by hand
//
// The other of the two is refused with "journal: written by another build".
package shardlink

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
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
// shard when the environment does not, and adds the inter-shard link to the host's links.
// shard is the shard's name in world.toml.
func Configure(shard string) func(*host.Options) {
	return func(opts *host.Options) {
		if opts.Project == "" {
			opts.Project = DefaultProject
		}

		if opts.ShardID == "" {
			opts.ShardID = shard
		}

		opts.Links = append(opts.Links, New(Options{
			Address:  cardinal.ShardAddress(opts.Project, opts.ShardID),
			URL:      os.Getenv("NATS_URL"),
			Lock:     opts.Lock,
			Codecs:   opts.Codecs,
			TickRate: opts.TickRate,
			Log:      zerolog.New(os.Stderr).With().Timestamp().Logger(),
		}))
	}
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
	// Log receives the link's log. The zero value discards it.
	Log zerolog.Logger
}

// Link is a host.Link that connects to NATS and builds the isc link when the host calls
// Recovered, which is the first moment the shard it serves exists.
type Link struct {
	opts  Options
	conn  *nats.Conn
	inner *isc.Link
}

var _ host.Link = (*Link)(nil)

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
