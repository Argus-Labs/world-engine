package server_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/snapshot"
)

type hardeningCmd struct {
	Value int32
}

type hardeningGame struct {
	cmd         world.Command[hardeningCmd]
	state       world.SyncVar[int32]
	inited      atomic.Int32
	panicOnTick world.TickNum
	failRestore error
	panicLoad   bool
}

func (g *hardeningGame) Init(ctx *world.Context) {
	_ = ctx

	g.inited.Add(1)
	g.state.Set(42)
}

func (g *hardeningGame) Update(ctx *world.Context) {
	if g.panicOnTick > 0 && ctx.Tick == g.panicOnTick {
		panic("forced mid-tick panic")
	}

	for c := range g.cmd.All(ctx) {
		g.state.Set(c.Body.Value)
	}
}

func (g *hardeningGame) Snapshot(w io.Writer) error {
	_, err := w.Write([]byte("payload"))
	return err
}

func (g *hardeningGame) Restore(r io.Reader) error {
	_, _ = io.ReadAll(r)

	if g.panicLoad {
		panic("forced restore panic")
	}

	return g.failRestore
}

func newHardeningFactory(configure func(*hardeningGame)) world.Factory {
	return world.MakeFactory(func(reg *world.Registry) *hardeningGame {
		g := &hardeningGame{
			cmd:   world.NewCommand[hardeningCmd](reg, "hardening.Set"),
			state: world.NewSyncVar[int32](reg, "hardening.State"),
		}
		if configure != nil {
			configure(g)
		}

		return g
	})
}

// #11: Non-dev servers must fail closed when auth is missing or incomplete.
func TestProductionAuthFailsClosed(t *testing.T) {
	_, err := server.New(
		newHardeningFactory(nil),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "authentication required")

	err = server.RunArgs(newHardeningFactory(nil), []string{
		"--addr=127.0.0.1:0",
		"--admin-addr=127.0.0.1:0",
		"--auth-url=https://auth.example.test",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "--game-id")
}

// #4: /debug/command must return 403 Forbidden outside dev mode.
func TestDebugCommandForbiddenOutsideDevMode(t *testing.T) {
	srv, err := server.New(
		newHardeningFactory(nil),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
		server.WithAuth(session.DevAuthenticator{}), // explicit auth, DevMode == false
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	resp, err := http.Post(
		"http://"+srv.AdminAddr()+"/debug/command",
		"application/json",
		strings.NewReader(`{"name":"hardening.Set","sender":"victim","body":{"Value":99}}`),
	)
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

type raceCheckHostLink struct {
	// Intentionally unguarded map/slice: any off-tick-goroutine Durable call trips -race.
	pending     []world.TickNum
	durableTick world.TickNum
	closed      bool
}

func (l *raceCheckHostLink) Recovered(world.TickNum) error { return nil }
func (l *raceCheckHostLink) Admit(dst []world.InputItem) []world.InputItem {
	_ = len(l.pending)
	return dst
}
func (l *raceCheckHostLink) Committed(res *world.TickResult) {
	l.pending = append(l.pending, res.Tick)
}
func (l *raceCheckHostLink) Durable(through world.TickNum) {
	l.durableTick = through

	kept := l.pending[:0]
	for _, tk := range l.pending {
		if tk > through {
			kept = append(kept, tk)
		}
	}

	l.pending = kept
}
func (l *raceCheckHostLink) Close(context.Context) error {
	l.closed = true
	return nil
}

// #6 & #8: Idle pre-auth socket cannot starve shutdown snapshot/Durable/Close, and Durable runs
// strictly on the tick-loop goroutine (race-free against Admit/Committed/Close).
func TestShutdownPreAuthAndDurableThreading(t *testing.T) {
	snapDir := t.TempDir()
	link := &raceCheckHostLink{}

	srv, err := server.New(
		newHardeningFactory(nil),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
		server.WithDevMode(true),
		server.WithTickRate(50),
		server.WithSnapshotDir(snapDir),
		server.WithSnapshotInterval(40*time.Millisecond),
		server.WithHostLink(func(*hardeningGame) server.HostLink { return link }),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	// Open an idle pre-auth WS connection that never sends ClientHello.
	conn, resp, err := websocket.DefaultDialer.Dial("ws://"+srv.Addr()+"/ws", nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	require.NoError(t, err)

	defer func() { _ = conn.Close() }()

	time.Sleep(150 * time.Millisecond)

	start := time.Now()

	cancel()
	require.NoError(t, <-done)
	require.Less(t, time.Since(start), 3*time.Second, "idle pre-auth socket stalled shutdown")
	require.True(t, link.closed)
	require.Greater(t, link.durableTick, world.TickNum(0), "final snapshot Durable must fire before Close")

	_, statErr := os.Stat(filepath.Join(snapDir, snapshot.LatestFilename))
	require.NoError(t, statErr, "final latest.snap must exist on disk")
}

// #9: Failed or panicking user Restore must quarantine the snapshot and boot a truly fresh world
// where Init runs cleanly.
func TestFailedOrPanickingRestoreBootsFreshWorld(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failErr   error
		panicLoad bool
	}{
		{"restore error", errors.New("corrupt user state"), false},
		{"restore panic", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapDir := t.TempDir()

			// Boot cleanly once and write a valid snapshot at tick >= 1.
			srv1, err := server.New(
				newHardeningFactory(nil),
				server.WithAddr("127.0.0.1:0"),
				server.WithAdminAddr("127.0.0.1:0"),
				server.WithDevMode(true),
				server.WithBuildStamp("stamp-v1"),
				server.WithSnapshotDir(snapDir),
			)
			require.NoError(t, err)
			ctx1, cancel1 := context.WithCancel(t.Context())

			done1 := make(chan error, 1)
			go func() { done1 <- srv1.Serve(ctx1) }()

			time.Sleep(100 * time.Millisecond)
			cancel1()
			require.NoError(t, <-done1)

			// Second boot fails/panics during user Restore.
			var seenGame *hardeningGame

			srv2, err := server.New(
				newHardeningFactory(func(g *hardeningGame) {
					g.failRestore = tc.failErr
					g.panicLoad = tc.panicLoad
					seenGame = g
				}),
				server.WithAddr("127.0.0.1:0"),
				server.WithAdminAddr("127.0.0.1:0"),
				server.WithDevMode(true),
				server.WithBuildStamp("stamp-v1"),
				server.WithSnapshotDir(snapDir),
			)
			require.NoError(t, err)

			defer func() { _ = srv2.Close() }()

			// World must be fresh (tick 0, initPending true) and latest.snap quarantined.
			require.Equal(t, world.TickNum(0), srv2.World().TickNum())
			require.True(t, srv2.World().InitPending())

			_, statErr := os.Stat(filepath.Join(snapDir, snapshot.LatestFilename))
			require.ErrorIs(t, statErr, os.ErrNotExist)

			_, err = srv2.World().Tick()
			require.NoError(t, err)
			require.Equal(t, int32(1), seenGame.inited.Load(), "Init must run on fresh world")
			require.Equal(t, int32(42), seenGame.state.Get())
		})
	}
}

// #10: Quarantine on mid-tick panic must never be defeated by an in-flight async snapshot write.
func TestMidTickPanicQuarantineBeatsInFlightWrite(t *testing.T) {
	for range 10 {
		snapDir := t.TempDir()
		srv, err := server.New(
			newHardeningFactory(func(g *hardeningGame) {
				g.panicOnTick = 3
			}),
			server.WithAddr("127.0.0.1:0"),
			server.WithAdminAddr("127.0.0.1:0"),
			server.WithDevMode(true),
			server.WithTickRate(100),
			server.WithSnapshotDir(snapDir),
			server.WithSnapshotInterval(5*time.Millisecond),
		)
		require.NoError(t, err)

		err = srv.Serve(t.Context())
		require.ErrorIs(t, err, server.ErrHalted)

		// Give any stray goroutine time to misbehave; latest.snap must stay absent.
		time.Sleep(15 * time.Millisecond)

		_, statErr := os.Stat(filepath.Join(snapDir, snapshot.LatestFilename))
		require.ErrorIs(t, statErr, os.ErrNotExist)
	}
}

// Default BuildStamp must be non-empty so snapshots are stamped even when WithBuildStamp is omitted.
func TestDefaultBuildStampIsNonEmpty(t *testing.T) {
	srv, err := server.New(
		newHardeningFactory(nil),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
		server.WithDevMode(true),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	resp, err := http.Get("http://" + srv.AdminAddr() + "/debug/info")
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.False(t, bytes.Contains(raw, []byte(`"buildStamp":""`)), "expected non-empty default buildStamp: %s", raw)
}
