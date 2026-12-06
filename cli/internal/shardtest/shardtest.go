// Package shardtest runs a shard on the new runtime's host inside a test's own process: the
// shard the CLI's commands for such a shard are tested against. It serves on 127.0.0.1:0, keeps
// a file journal in a temporary directory, and mounts the debug service.
package shardtest

import (
	"context"
	"net/http"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/template/next-basic/shards/game/game"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// TickRate is the tick rate of a test shard: fast, so that a test covers hundreds of ticks in a
// second or two. A replay of its journal by a shard binary needs CARDINAL_TICK_RATE set to it.
const TickRate = 200

// Timeout bounds every wait of a test on a shard. It is long because the machine is shared.
const Timeout = 2 * time.Minute

// pollEvery is how often a wait looks at the shard again.
const pollEvery = 5 * time.Millisecond

// Options says which shard to run. The zero value runs the next-basic template's game.
type Options struct {
	// JournalDir is the shard's journal directory. Empty means a temporary one.
	JournalDir string
	// Modules, Lock and Codecs are the game: its manifest, the text of its cardinal.lock and its
	// generated codecs. With no modules they are the next-basic template's.
	Modules []cardinal.ModuleDef
	Lock    string
	Codecs  []wire.Generated
	// Resettable adds the host's debug module to the template's game, which lets the debug
	// service reset the run. The template's lock is grown by the module's signal, the way
	// `world gen` grows a game's lock when a module is added to its manifest.
	Resettable bool
	// SnapshotEvery is how many ticks pass between two snapshots, and KeepSnapshots how many
	// snapshots the journal keeps: a replay starts after the oldest. Zero is the host's default
	// for each, and a negative KeepSnapshots keeps them all.
	SnapshotEvery uint64
	KeepSnapshots int
	// Links are the host's links.
	Links []host.Link
}

// Shard is a shard being served for a test.
type Shard struct {
	tb testing.TB
	// Host is the running host.
	Host *host.Host
	// URL is the base URL of the shard's services.
	URL string
	// JournalDir is the shard's journal directory.
	JournalDir string

	debug  cardinalv2connect.DebugServiceClient
	cancel context.CancelFunc
	done   chan error
	once   sync.Once
	err    error
}

// Boot boots a shard's host and does not serve it: the journal directory is taken, the schema
// checked against the lock, and the shard recovered. The caller serves the host or closes it.
// It returns the journal directory beside the host.
func Boot(tb testing.TB, opts Options) (*host.Host, string) {
	tb.Helper()

	if len(opts.Modules) == 0 {
		opts.Modules, opts.Lock, opts.Codecs = game.Modules(), game.WireLock(), game.WireCodecs()

		if opts.Resettable {
			opts.Modules = append(opts.Modules, host.DebugModule())
			opts.Lock = GrowLock(tb, opts.Lock, opts.Modules)
		}
	}

	if opts.JournalDir == "" {
		opts.JournalDir = tb.TempDir()
	}

	h, err := host.New(host.Options{
		Project:       "test",
		ShardID:       "game",
		TickRate:      TickRate,
		Listen:        "127.0.0.1:0",
		JournalDir:    opts.JournalDir,
		SnapshotEvery: opts.SnapshotEvery,
		KeepSnapshots: opts.KeepSnapshots,
		Lock:          opts.Lock,
		Codecs:        opts.Codecs,
		Authenticator: transport.DevAuthenticator{},
		Debug:         true,
		Links:         opts.Links,
		Log:           zerolog.New(zerolog.NewTestWriter(tb)).Level(zerolog.WarnLevel),
	}, opts.Modules...)
	require.NoError(tb, err)

	return h, opts.JournalDir
}

// Start boots a shard and serves it until the test stops it or ends.
func Start(tb testing.TB, opts Options) *Shard {
	tb.Helper()

	h, dir := Boot(tb, opts)

	ctx, cancel := context.WithCancel(context.Background())

	s := &Shard{
		tb: tb, Host: h, URL: "http://" + h.Addr().String(), JournalDir: dir,
		cancel: cancel, done: make(chan error, 1),
	}

	httpClient, closeClient := transport.NewH2CClient()
	s.debug = cardinalv2connect.NewDebugServiceClient(httpClient, s.URL)

	go func() { s.done <- h.Serve(ctx) }()

	tb.Cleanup(func() {
		_ = s.stop()

		closeClient()
	})

	return s
}

// GrowLock returns the lock of a game whose manifest has gained modules since lock was written:
// lock, with the types the modules add numbered after its own.
func GrowLock(tb testing.TB, lock string, mods []cardinal.ModuleDef) string {
	tb.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mods...)
	require.NoError(tb, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(tb, err)

	parsed, err := wire.ParseLock(lock)
	require.NoError(tb, err)

	grown, findings := parsed.Update(schema)
	require.False(tb, wire.Breaking(findings), "the modules break the lock: %v", findings)

	return string(grown.Format())
}

// Stop shuts the shard down cleanly, which syncs its journal and takes a last snapshot. The
// journal directory is free for another host, or for a replay, when it returns.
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

	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	// A type no shard registers: the answer carries the tick and nothing of the state.
	res, err := s.debug.GetState(ctx, connect.NewRequest(&cardinalv2.GetStateRequest{
		Types: []string{"shardtest.none"}, OmitJson: true, OmitEntities: true,
	}))
	require.NoError(s.tb, err)

	return res.Msg.GetTickHeight(), res.Msg.GetIsPaused()
}

// WaitForTick waits until the shard has committed the tick, and returns the tick it is at.
func (s *Shard) WaitForTick(tick uint64) uint64 {
	s.tb.Helper()

	// Polled on the test's own goroutine, which is the one that may fail the test.
	for deadline := time.Now().Add(Timeout); ; {
		at, paused := s.Tick()
		if at >= tick {
			return at
		}

		require.False(s.tb, paused, "the shard is paused at tick %d and will not reach tick %d", at, tick)
		require.True(s.tb, time.Now().Before(deadline), "the shard is at tick %d and did not reach tick %d", at, tick)

		time.Sleep(pollEvery)
	}
}

// HTTPClient returns an HTTP client that speaks the shard's unencrypted HTTP/2, closed when the
// test ends.
func HTTPClient(tb testing.TB) *http.Client {
	tb.Helper()

	client, closeClient := transport.NewH2CClient()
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

// TemplateDir returns the directory of the next-basic template in the repository: a project
// directory, with a world.toml and the shard under shards/game.
func TemplateDir(tb testing.TB) string {
	tb.Helper()

	return filepath.Join(RepoRoot(tb), "pkg", "template", "next-basic")
}
