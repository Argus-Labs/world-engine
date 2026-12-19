package server_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/snapshot"
)

type scoreRow struct{ Points int32 }

type addCmd struct{ Delta int32 }

type hostPing struct{ Tag string }

type panicCmd struct{}

type srvGame struct {
	Scores   world.SyncMap[world.ID, scoreRow]
	Add      world.Command[addCmd]
	Panic    world.Command[panicCmd]
	HostPing world.Input[hostPing]
	hostLog  []string
	pending  []string
}

func newSrvGame(reg *world.Registry) *srvGame {
	return &srvGame{
		Scores:   world.NewSyncMap[world.ID, scoreRow](reg, "game.Score"),
		Add:      world.NewCommand[addCmd](reg, "game.Add"),
		Panic:    world.NewCommand[panicCmd](reg, "game.Panic"),
		HostPing: world.NewInput[hostPing](reg, "host.Ping"),
	}
}

func (g *srvGame) Update(ctx *world.Context) {
	for in := range g.HostPing.All(ctx) {
		g.hostLog = append(g.hostLog, in.Tag)
		g.pending = append(g.pending, "ack:"+in.Tag)
	}

	for cmd := range g.Add.All(ctx) {
		id := ctx.NextID()
		g.Scores.Set(id, scoreRow{Points: cmd.Body.Delta})
	}

	for range g.Panic.All(ctx) {
		panic("boom mid-tick")
	}
}

func (g *srvGame) Snapshot(w io.Writer) error {
	var b []byte

	b = msgpack.AppendArrayHeader(b, len(g.hostLog))
	for _, s := range g.hostLog {
		b = msgpack.AppendString(b, s)
	}

	_, err := w.Write(b)

	return err
}

func (g *srvGame) Restore(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	rd := msgpack.NewReader(raw)

	n, err := rd.ReadArrayLen()
	if err != nil {
		return err
	}

	g.hostLog = make([]string, 0, n)
	for range n {
		s, err := rd.ReadString()
		if err != nil {
			return err
		}

		g.hostLog = append(g.hostLog, s)
	}

	return nil
}

type fakeHostLink struct {
	g         *srvGame
	mu        sync.Mutex
	events    []string
	sentPing  bool
	committed []string
	durable   world.TickNum
}

func (l *fakeHostLink) Recovered(restoredTick world.TickNum) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.events = append(l.events, "recovered")
	_ = restoredTick

	return nil
}

func (l *fakeHostLink) Admit(dst []world.InputItem) []world.InputItem {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.sentPing {
		l.sentPing = true

		dst = append(dst, world.InputItem{Sender: world.HostIdentity, Body: hostPing{Tag: "boot-ok"}, Host: true})
	}

	return dst
}

func (l *fakeHostLink) Committed(*world.TickResult) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.g.pending) > 0 {
		l.committed = append(l.committed, l.g.pending...)
		l.g.pending = l.g.pending[:0]
	}
}

func (l *fakeHostLink) Durable(through world.TickNum) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.durable = through
	l.events = append(l.events, "durable")
}

func (l *fakeHostLink) Close(context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.events = append(l.events, "close")

	return nil
}

func TestServerProbesAdminDebugHostLinkAndShutdownOrder(t *testing.T) {
	t.Parallel()

	snapDir := t.TempDir()

	var link *fakeHostLink

	srv, err := server.New(
		world.MakeFactory(newSrvGame),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
		server.WithTickRate(50),
		server.WithDevMode(true),
		server.WithSnapshotDir(snapDir),
		server.WithBuildStamp("test-build-1"),
		server.WithHostLink(func(g *srvGame) server.HostLink {
			link = &fakeHostLink{g: g}
			return link
		}),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- srv.Serve(ctx) }()

	pubBase := "http://" + srv.Addr()
	admBase := "http://" + srv.AdminAddr()

	// Wait until /readyz returns 200 on public listener.
	require.Eventually(t, func() bool {
		resp, reqErr := http.Get(pubBase + "/readyz")
		if reqErr != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond)

	// /livez returns 200 on public listener; /debug/* does NOT exist on public listener.
	resp, err := http.Get(pubBase + "/livez")
	require.NoError(t, err)

	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	resp, err = http.Get(pubBase + "/debug/info")
	require.NoError(t, err)

	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// /schema on admin listener returns valid schema.json.
	resp, err = http.Get(admBase + "/schema")
	require.NoError(t, err)
	schemaRaw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	require.NoError(t, err)
	parsedSchema, err := msgpack.ParseSchema(schemaRaw)
	require.NoError(t, err)
	assert.Equal(t, srv.SchemaHash(), parsedSchema.SchemaHash)

	// POST /debug/command injects Add command and returns OK reply.
	cmdBody := bytes.NewBufferString(`{"name":"game.Add","sender":"tester","body":{"Delta":42}}`)
	resp, err = http.Post(admBase+"/debug/command", "application/json", cmdBody)
	require.NoError(t, err)

	var cmdResp map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&cmdResp))
	_ = resp.Body.Close()

	assert.Equal(t, true, cmdResp["ok"])

	// GET /debug/state shows the updated SyncMap.
	resp, err = http.Get(admBase + "/debug/state")
	require.NoError(t, err)

	var stateResp map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&stateResp))
	_ = resp.Body.Close()
	syncMaps := stateResp["syncMaps"].(map[string]any)
	assert.Len(t, syncMaps["game.Score"], 1)

	// WebSocket client connects cleanly on /ws.
	cli, err := session.Dial(t.Context(), "ws://"+srv.Addr()+"/ws", session.ClientOptions{
		SchemaHash: srv.SchemaHash(), SchemaRevision: 1, DevPlayer: "alice",
	})
	require.NoError(t, err)

	defer func() { _ = cli.Close() }()

	// Clean shutdown: Durable fires BEFORE Close!
	cancel()
	require.NoError(t, <-done)

	link.mu.Lock()
	assert.Equal(t, []string{"ack:boot-ok"}, link.committed)
	assert.Positive(t, link.durable)
	assert.Equal(t, []string{"recovered", "durable", "close"}, link.events)
	link.mu.Unlock()

	// Latest snapshot file exists on disk.
	_, statErr := os.Stat(filepath.Join(snapDir, snapshot.LatestFilename))
	require.NoError(t, statErr)
}

func TestServerMidTickPanicHaltsAndQuarantinesSnapshot(t *testing.T) {
	t.Parallel()

	snapDir := t.TempDir()

	// Seed a snapshot on disk first so we can verify Quarantine renames it aside on panic.
	wSeed, err := world.New(world.MakeFactory(newSrvGame))
	require.NoError(t, err)
	_, err = wSeed.Tick()
	require.NoError(t, err)
	seedBytes, err := snapshot.Encode(wSeed, "panic-build")
	require.NoError(t, err)
	require.NoError(t, snapshot.WriteAtomic(snapDir, seedBytes))

	_ = wSeed.Close()

	srv, err := server.New(
		world.MakeFactory(newSrvGame),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
		server.WithTickRate(50),
		server.WithDevMode(true),
		server.WithSnapshotDir(snapDir),
		server.WithBuildStamp("panic-build"),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	admBase := "http://" + srv.AdminAddr()

	require.Eventually(t, func() bool {
		resp, reqErr := http.Get("http://" + srv.Addr() + "/readyz")
		if reqErr != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond)

	// Trigger panic mid-tick via /debug/command.
	_, _ = http.Post(admBase+"/debug/command", "application/json",
		bytes.NewBufferString(`{"name":"game.Panic","sender":"tester","body":{}}`))

	serveErr := <-done
	require.ErrorIs(t, serveErr, server.ErrHalted)

	// Active snapshot was quarantined aside so restart cannot CrashLoopBackOff.
	_, statErr := os.Stat(filepath.Join(snapDir, snapshot.LatestFilename))
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestDumpSchemaAndSnapshotRestoreRestart(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	require.NoError(t, server.DumpSchema(world.MakeFactory(newSrvGame), &buf))

	parsed, err := msgpack.ParseSchema(buf.Bytes())
	require.NoError(t, err)
	assert.NotEmpty(t, parsed.SchemaHash)
	assert.Len(t, parsed.Types, 3)

	snapDir := t.TempDir()

	// Boot 1: write state + clean shutdown persists snapshot.
	srv1, err := server.New(
		world.MakeFactory(newSrvGame),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
		server.WithTickRate(50),
		server.WithDevMode(true),
		server.WithSnapshotDir(snapDir),
		server.WithBuildStamp("build-v4"),
	)
	require.NoError(t, err)

	ctx1, cancel1 := context.WithCancel(t.Context())
	done1 := make(chan error, 1)

	go func() { done1 <- srv1.Serve(ctx1) }()

	require.Eventually(t, func() bool {
		resp, reqErr := http.Get("http://" + srv1.Addr() + "/readyz")
		if reqErr != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond)

	resp, err := http.Post("http://"+srv1.AdminAddr()+"/debug/command", "application/json",
		bytes.NewBufferString(`{"name":"game.Add","sender":"tester","body":{"Delta":99}}`))
	require.NoError(t, err)

	_ = resp.Body.Close()

	// Verify /metrics returns Prometheus text format.
	mResp, err := http.Get("http://" + srv1.AdminAddr() + "/metrics")
	require.NoError(t, err)
	mBody, err := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()

	require.NoError(t, err)
	assert.Contains(t, string(mBody), "world_ticks_total")

	cancel1()
	require.NoError(t, <-done1)

	// Boot 2: matching build stamp restores the score row + tick counter.
	srv2, err := server.New(
		world.MakeFactory(newSrvGame),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
		server.WithTickRate(50),
		server.WithDevMode(true),
		server.WithSnapshotDir(snapDir),
		server.WithBuildStamp("build-v4"),
	)
	require.NoError(t, err)

	defer func() { _ = srv2.World().Close() }()

	g2 := srv2.World().Game().(*srvGame)
	assert.Equal(t, 1, g2.Scores.Len())
	assert.Positive(t, srv2.World().TickNum())
}
