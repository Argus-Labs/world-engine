// Package shardtest runs a shard on the World v3 host inside a test's own process: the shard
// the CLI's commands for such a shard are tested against. It serves its sessions on 127.0.0.1:0,
// keeps its snapshots in a temporary directory, and serves the debug service on a management
// listener of its own, also on 127.0.0.1:0: never on the default 127.0.0.1:5001, which another
// shard of the machine may hold, and never on the session address.
package shardtest

import (
	"context"
	"net/http"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3/worldv3connect"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/wire"

	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/shardtest/testgame"
)

// TickRate is the tick rate of a test shard: fast, so that a test covers hundreds of ticks in a
// second or two.
const TickRate = 200

// Timeout bounds every wait of a test on a shard. It is long because the machine is shared.
const Timeout = 2 * time.Minute

// pollEvery is how often a wait looks at the shard again.
const pollEvery = 5 * time.Millisecond

// Options says which shard to run. The zero value runs the built-in testgame.
type Options struct {
	// SnapshotDir is the shard's snapshot directory. Empty means a temporary one.
	SnapshotDir string
	// Factory, Lock and Codecs are the game: its factory, the text of its world.lock and its
	// generated codecs. With a nil factory they are testgame's.
	Factory world.Factory
	Lock    string
	Codecs  []wire.Generated
	// SnapshotRate is how many ticks pass between two periodic snapshots, and KeepSnapshots how
	// many snapshots the directory keeps. Zero uses the host's default for each.
	SnapshotRate  uint64
	KeepSnapshots int
	// Links are the host's links.
	Links []server.Link
	// ManagementToken is the bearer token the shard's management listener requires; empty
	// requires none.
	ManagementToken string
}

// Shard is a shard being served for a test.
type Shard struct {
	tb testing.TB
	// Host is the running host.
	Host *server.Server
	// URL is the base URL of the shard's session service: the address players reach.
	URL string
	// ManagementURL is the base URL of the shard's management listener, which serves the debug
	// service, and Token the token it requires.
	ManagementURL string
	Token         string
	// SnapshotDir is the shard's snapshot directory.
	SnapshotDir string

	debug  worldv3connect.DebugServiceClient
	cancel context.CancelFunc
	done   chan error
	once   sync.Once
	err    error
}

// Boot boots a shard's host and does not serve it: the snapshot directory is taken, the schema
// checked against the lock, and the shard recovered. The caller serves the host or closes it.
// It returns the snapshot directory beside the host.
func Boot(tb testing.TB, opts Options) (*server.Server, string) {
	tb.Helper()

	if opts.Factory == nil {
		opts.Factory = world.MakeFactory(testgame.New)
		opts.Lock = testgame.WireLock()
		opts.Codecs = testgame.WireCodecs()
	}

	if opts.SnapshotDir == "" {
		opts.SnapshotDir = tb.TempDir()
	}

	h, err := server.New(server.Options{
		Project:       "test",
		ShardID:       "game",
		TickRate:      TickRate,
		Listen:        "127.0.0.1:0",
		SnapshotDir:   opts.SnapshotDir,
		SnapshotRate:  opts.SnapshotRate,
		KeepSnapshots: opts.KeepSnapshots,
		Lock:          opts.Lock,
		Codecs:        opts.Codecs,
		Authenticator: session.DevAuthenticator{},
		Debug:         true,
		// A port of its own: the default is one per machine, and tests run many shards at once.
		ManagementListen: "127.0.0.1:0",
		ManagementToken:  opts.ManagementToken,
		Links:            opts.Links,
		Log:              zerolog.New(zerolog.NewTestWriter(tb)).Level(zerolog.WarnLevel),
	}, opts.Factory)
	require.NoError(tb, err)

	return h, opts.SnapshotDir
}

// Start boots a shard and serves it until the test stops it or ends.
func Start(tb testing.TB, opts Options) *Shard {
	tb.Helper()

	h, dir := Boot(tb, opts)

	ctx, cancel := context.WithCancel(context.Background())

	s := &Shard{
		tb: tb, Host: h, URL: "http://" + h.Addr().String(), SnapshotDir: dir,
		ManagementURL: "http://" + h.ManagementAddr().String(), Token: opts.ManagementToken,
		cancel: cancel, done: make(chan error, 1),
	}

	s.debug = s.Management().Debug()

	go func() { s.done <- h.Serve(ctx) }()

	tb.Cleanup(func() { _ = s.stop() })

	return s
}

// Management returns how to reach the shard's management listener, with its token.
func (s *Shard) Management() shardclient.Management {
	return shardclient.Management{URL: s.ManagementURL, Token: s.Token}
}

// Client returns the CLI's client of the shard: its sessions at URL, its debug service at its
// management listener.
func (s *Shard) Client() *shardclient.Client {
	return shardclient.New(s.URL, s.Management())
}

// Stop shuts the shard down cleanly, which writes a final snapshot and releases the snapshot
// directory for another host when it returns.
func (s *Shard) Stop() {
	s.tb.Helper()

	require.NoError(s.tb, s.stop())
}

func (s *Shard) stop() error {
	s.once.Do(func() {
		s.cancel()

		select {
		case s.err = <-s.done:
		case <-time.After(Timeout):
			s.err = context.DeadlineExceeded
		}
	})

	return s.err
}

// Tick returns the last tick the shard committed, and whether its tick loop is paused.
func (s *Shard) Tick() (uint64, bool) {
	s.tb.Helper()

	ctx, cancel := context.WithTimeout(s.tb.Context(), Timeout)
	defer cancel()

	tick, paused, err := shardclient.DebugStatus(ctx, s.debug)
	require.NoError(s.tb, err)

	return tick, paused
}

// WaitForTick waits until the shard has committed the tick, and returns the tick it is at.
func (s *Shard) WaitForTick(tick uint64) uint64 {
	s.tb.Helper()

	// Polled on the test's own goroutine, which is the one that may fail the test.
	ctx, cancel := context.WithTimeout(s.tb.Context(), Timeout)
	defer cancel()

	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()

	for {
		at, paused := s.Tick()
		if at >= tick {
			return at
		}

		require.False(s.tb, paused, "the shard is paused at tick %d and will not reach tick %d", at, tick)

		select {
		case <-ctx.Done():
			require.FailNowf(
				s.tb,
				"shard did not reach tick",
				"the shard is at tick %d and did not reach tick %d: %v",
				at, tick, ctx.Err(),
			)
		case <-ticker.C:
		}
	}
}

// HTTPClient returns an HTTP client that speaks the shard's unencrypted HTTP/2, closed when the
// test ends.
func HTTPClient(tb testing.TB) *http.Client {
	tb.Helper()

	client, closeClient := session.NewH2CClient()
	tb.Cleanup(closeClient)

	return client
}

// RepoRoot returns the root of the repository this test was built from.
func RepoRoot(tb testing.TB) string {
	tb.Helper()

	_, file, _, ok := runtime.Caller(0)
	require.True(tb, ok, "no caller information")

	// This file is cli/internal/shardtest/shardtest.go.
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

// TemplateDir returns the directory of the basic template in the repository: a project
// directory, with a world.toml and the shard under server/.
func TemplateDir(tb testing.TB) string {
	tb.Helper()

	return filepath.Join(RepoRoot(tb), "templates", "basic")
}
