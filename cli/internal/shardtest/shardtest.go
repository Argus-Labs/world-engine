// Package shardtest runs a shard on the new runtime's host inside a test's own process: the
// shard the CLI's commands for such a shard are tested against. It serves its sessions on
// 127.0.0.1:0, keeps a file journal in a temporary directory, and serves the debug service on a
// management listener of its own, also on 127.0.0.1:0: never on the default 127.0.0.1:5001,
// which another shard of the machine may hold, and never on the session address.
package shardtest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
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

	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/shardv2"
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
	// ManagementToken is the bearer token the shard's management listener requires; empty
	// requires none.
	ManagementToken string
	// SimVersion is the simulation version the shard logs its ticks under. Zero is the host's
	// default, this test binary's own: a shard binary that replays the journal is another build,
	// and does not check those ticks. See SimVersion.
	SimVersion [32]byte
}

// Shard is a shard being served for a test.
type Shard struct {
	tb testing.TB
	// Host is the running host.
	Host *host.Host
	// URL is the base URL of the shard's session service: the address players reach.
	URL string
	// ManagementURL is the base URL of the shard's management listener, which serves the debug
	// service, and Token the token it requires.
	ManagementURL string
	Token         string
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
		// A port of its own: the default is one per machine, and tests run many shards at once.
		ManagementListen: "127.0.0.1:0",
		ManagementToken:  opts.ManagementToken,
		SimVersion:       opts.SimVersion,
		Links:            opts.Links,
		Log:              zerolog.New(zerolog.NewTestWriter(tb)).Level(zerolog.WarnLevel),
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
		ManagementURL: "http://" + h.ManagementAddr().String(), Token: opts.ManagementToken,
		cancel: cancel, done: make(chan error, 1),
	}

	s.debug = s.Management().Debug()

	go func() { s.done <- h.Serve(ctx) }()

	tb.Cleanup(func() { _ = s.stop() })

	return s
}

// SimVersion returns the simulation version a shard binary derives for itself, as its version
// mode prints it, built and run by the go command as `world replay` runs it. A shard of the same
// game that logs under it (Options.SimVersion) writes a journal whose ticks the binary's replay
// checks: it takes them for its own. The environment must be the replay's, which the version
// covers through the module configuration.
func SimVersion(tb testing.TB, target shardbin.Target) [32]byte {
	tb.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	var stdout, stderr bytes.Buffer

	require.NoError(tb, shardbin.Run(ctx, target, &stdout, &stderr, "version"), stderr.String())

	for line := range strings.SplitSeq(stdout.String(), "\n") {
		digits, ok := strings.CutPrefix(line, "sim_version=")
		if !ok {
			continue
		}

		version, err := hex.DecodeString(digits)
		require.NoError(tb, err, line)
		require.Len(tb, version, sha256.Size, line)

		return [sha256.Size]byte(version)
	}

	require.FailNow(tb, "the version mode printed no sim_version", "%s", stdout.String())

	return [sha256.Size]byte{}
}

// Management returns how to reach the shard's management listener, with its token.
func (s *Shard) Management() shardv2.Management {
	return shardv2.Management{URL: s.ManagementURL, Token: s.Token}
}

// Client returns the CLI's client of the shard: its sessions at URL, its debug service at its
// management listener.
func (s *Shard) Client() *shardv2.Client {
	return shardv2.New(s.URL, s.Management())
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
