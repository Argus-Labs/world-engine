package hosttest_test

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/wire"
)

// -------------------------------------------------------------------------------------------------
// A shard whose host runs in the test's own process
// -------------------------------------------------------------------------------------------------

// local is a host that serves a shard in the test's own process, where a test can hold its
// snapshot writer and read its host. It is built in code, with server.New and Server.Serve, from
// the options a child's environment gives it.
type local struct {
	fixture *fixture
	host    *server.Server
	conn    *nats.Conn
	cancel  context.CancelFunc
	done    chan error

	once sync.Once
	err  error
}

// hostOptions returns the options of a host of the shard in this process: what world.env gives
// a child through its environment, and what the game adds in code.
func (w *testWorld) hostOptions(s *shard, catalog *wire.Catalog) server.Options {
	opts := server.Options{
		Project:  projectName,
		ShardID:  s.name(),
		TickRate: w.tickRate(),
		Listen:   "127.0.0.1:0",
		// The link offers its operations, so the shard has a management listener.
		ManagementListen: "127.0.0.1:0",
		SnapshotDir:      s.dir,
		SnapshotRate:     s.snapshotEvery,
		KeepSnapshots:    2,
		Catalog:          catalog,
		Authenticator:    session.DevAuthenticator{},
		Log:              zerolog.New(zerolog.NewTestWriter(w.t)).Level(zerolog.WarnLevel),
	}

	limitOutbox(&opts)

	return opts
}

// serveLocal starts a host on the shard's snapshot directory in this process, and does not wait
// for it to tick.
func (w *testWorld) serveLocal(s *shard, rate *Rate) {
	w.t.Helper()

	factory := s.game.factory()

	catalog, err := wireOf(factory)
	require.NoError(w.t, err)

	conn, err := connect(w.broker.url(), string(s.game.address()))
	require.NoError(w.t, err)

	opts := w.hostOptions(s, catalog)

	f, err := newFixture(fixtureOptions{
		game: s.game, catalog: catalog, conn: conn, meter: linkMeter(&opts), tickRate: opts.TickRate,
		duplicates: w.opts.duplicates, log: opts.Log, emit: s.onReport,
	})
	require.NoError(w.t, err)

	if rate != nil {
		f.setRate(*rate)
	}

	opts.Links = f.links()

	if s.beforeSnapshotWrite != nil {
		opts.BeforeSnapshotWrite = s.beforeSnapshotWrite
	}

	h, err := server.New(opts, factory)
	require.NoError(w.t, err)

	ctx, cancel := context.WithCancel(context.Background())
	here := &local{fixture: f, host: h, conn: conn, cancel: cancel, done: make(chan error, 1)}

	go func() { here.done <- h.Serve(ctx) }()

	w.t.Cleanup(func() { _ = here.stop() })

	s.mu.Lock()
	s.local, s.url, s.management = here, "http://"+h.Addr().String(), "http://"+h.ManagementAddr().String()
	s.mu.Unlock()
}

// stop ends the host cleanly and returns what Serve returned. It may be called more than once.
func (l *local) stop() error {
	l.once.Do(func() {
		l.cancel()

		select {
		case l.err = <-l.done:
		case <-time.After(waitLimit()):
			l.err = errors.New("the host did not stop")
		}

		l.conn.Close()
	})

	return l.err
}

// -------------------------------------------------------------------------------------------------
// Snapshot writer gate that can withhold snapshot persistence
// -------------------------------------------------------------------------------------------------

// syncGate holds back snapshot writes before they reach disk. While it is held, the tick loop
// keeps committing and submitting snapshots into the writer's single pending slot, while no
// snapshot after the gate closes is written or fsynced: the durable watermark cannot advance.
type syncGate struct {
	mu       sync.Mutex
	cond     *sync.Cond
	held     bool
	withheld int
}

func newSyncGate() *syncGate {
	g := &syncGate{}
	g.cond = sync.NewCond(&g.mu)

	return g
}

// beforeSnapshotWrite is the gate as server.Options.BeforeSnapshotWrite.
func (g *syncGate) beforeSnapshotWrite(_ world.TickNum, _ []byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.held {
		g.withheld++

		for g.held {
			g.cond.Wait()
		}
	}

	return nil
}

func (g *syncGate) hold() {
	g.mu.Lock()
	g.held = true
	g.mu.Unlock()
}

func (g *syncGate) open() {
	g.mu.Lock()
	g.held, g.withheld = false, 0
	g.cond.Broadcast()
	g.mu.Unlock()
}

// waiting reports whether a snapshot write is waiting at the gate before reaching disk.
func (g *syncGate) waiting() bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.withheld > 0
}
