package hosttest_test

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
)

// -------------------------------------------------------------------------------------------------
// A shard whose host runs in the test's own process
// -------------------------------------------------------------------------------------------------

// local is a host that serves a shard in the test's own process, where a test can hold its
// storage and read its host. It is built in code, with host.New and Host.Serve, from the options
// a child's environment gives it.
type local struct {
	fixture *fixture
	host    *host.Host
	conn    *nats.Conn
	cancel  context.CancelFunc
	done    chan error

	once sync.Once
	err  error
}

// hostOptions returns the options of a host of the shard in this process: what world.env gives
// a child through its environment, and what the game's Configure adds.
func (w *world) hostOptions(s *shard, lock string) host.Options {
	opts := host.Options{
		Project:  projectName,
		ShardID:  s.name(),
		TickRate: w.tickRate(),
		Listen:   "127.0.0.1:0",
		// The link offers its operations, so the shard has a management listener.
		ManagementListen: "127.0.0.1:0",
		JournalDir:       s.dir,
		SnapshotEvery:    s.snapshotEvery,
		KeepSnapshots:    -1,
		Lock:             lock,
		Authenticator:    transport.DevAuthenticator{},
		Log:              zerolog.New(zerolog.NewTestWriter(w.t)).Level(zerolog.WarnLevel),
	}

	limitOutbox(&opts, s.game.address())

	return opts
}

// serveLocal starts a host on the shard's journal directory in this process, and does not wait
// for it to tick.
func (w *world) serveLocal(s *shard, rate *Rate) {
	w.t.Helper()

	mods := s.game.modules()

	lock, catalog, err := wireOf(mods)
	require.NoError(w.t, err)

	conn, err := connect(w.broker.url(), string(s.game.address()))
	require.NoError(w.t, err)

	opts := w.hostOptions(s, lock)

	f, err := newFixture(fixtureOptions{
		game: s.game, catalog: catalog, conn: conn, meter: linkMeter(&opts), tickRate: opts.TickRate,
		duplicates: w.opts.duplicates, log: opts.Log, emit: s.onReport,
	})
	require.NoError(w.t, err)

	if rate != nil {
		f.setRate(*rate)
	}

	opts.Links = f.links()

	if s.wrapStorage != nil {
		opts.WrapStorage = func(inner journal.Storage) journal.Storage { return s.wrapStorage(inner) }
	}

	h, err := host.New(opts, mods...)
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
// Storage that can withhold sync
// -------------------------------------------------------------------------------------------------

// syncGate holds back a journal's syncs. While it is held, what the journal's writer appends is
// written, as the bytes a process has handed to the operating system are, and is not synced: the
// journal's durable watermark cannot pass it, whatever commits.
type syncGate struct {
	mu   sync.Mutex
	cond *sync.Cond
	held bool
	// unsynced counts the appends that returned since a sync last began, and withheld the appends
	// a sync that waits at the gate would have covered.
	unsynced int
	withheld int
}

func newSyncGate() *syncGate {
	g := &syncGate{}
	g.cond = sync.NewCond(&g.mu)

	return g
}

// wrap is the gate as a host.Options.WrapStorage.
func (g *syncGate) wrap(inner journal.Storage) journal.Storage {
	return &gatedStorage{Storage: inner, gate: g}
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

// writtenNotSynced reports whether a sync waits at the gate over something that was appended:
// the log then holds records that are written and not synced.
func (g *syncGate) writtenNotSynced() bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.withheld > 0
}

// gatedStorage is a journal storage behind a syncGate.
type gatedStorage struct {
	journal.Storage

	gate *syncGate
}

func (s *gatedStorage) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	err := s.Storage.AppendSegment(ctx, id, data)

	s.gate.mu.Lock()
	s.gate.unsynced++
	s.gate.mu.Unlock()

	return err //nolint:wrapcheck // a storage in front of a storage
}

func (s *gatedStorage) SyncSegment(ctx context.Context, id uint64) error {
	g := s.gate

	g.mu.Lock()

	covers := g.unsynced
	g.unsynced = 0

	if g.held {
		g.withheld += covers

		for g.held {
			g.cond.Wait()
		}

		// The wait is the test's, not the storage's: the journal's deadline for the call does not
		// count it.
		ctx = context.WithoutCancel(ctx)
	}

	g.mu.Unlock()

	return s.Storage.SyncSegment(ctx, id) //nolint:wrapcheck // a storage in front of a storage
}
