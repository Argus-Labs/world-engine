package server_test

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3/worldv3connect"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/sync/synctest"
)

// -------------------------------------------------------------------------------------------------
// The child: this test binary, run as a shard
// -------------------------------------------------------------------------------------------------

const (
	// childEnv, when set, makes the test binary a shard: it runs childMain and none of its tests.
	childEnv = "WORLD_HOST_TEST_CHILD"
	// stallEnv names the file whose existence hangs the child's snapshot writer.
	stallEnv = "WORLD_HOST_TEST_STALL"
	// stalledSuffix is added to the stall file's name for the file the child writes when its
	// snapshot writer has hung.
	stalledSuffix = ".stalled"

	childPlayers = 4
	// childExitOrphaned is the child's exit status when its parent has gone.
	childExitOrphaned = 3
)

// TestMain runs the tests, or, in the process the kill-and-restart test starts, the shard.
func TestMain(m *testing.M) {
	if os.Getenv(childEnv) != "" {
		childMain()
	}

	os.Exit(m.Run())
}

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

func childGame() world.Factory {
	return game(childPlayers, withSignals)
}

// childMain is the main function of a game, as a game writes it: its lock and codecs, what it
// decides in code, and server.Main with the resulting options. It does not return.
func childMain() {
	factory := childGame()

	lock, codecs, err := wireForFactoryErr(factory)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(server.ExitUsage)
	}

	opts := server.FromEnv()
	opts.Lock, opts.Codecs = lock, codecs
	opts.Listen = "127.0.0.1:0"

	if stallFile := os.Getenv(stallEnv); stallFile != "" {
		var once sync.Once

		opts.BeforeSnapshotWrite = func(world.TickNum, []byte) error {
			if !fileExists(stallFile) {
				return nil
			}

			once.Do(func() { _ = os.WriteFile(stallFile+stalledSuffix, nil, 0o600) })

			select {}
		}
	}

	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)

		os.Exit(childExitOrphaned)
	}()

	server.Main(opts, factory)
}

// -------------------------------------------------------------------------------------------------
// The parent's side of a child
// -------------------------------------------------------------------------------------------------

type child struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.Closer
	out   *childLog

	exited chan struct{}
	err    error
}

type started struct {
	url           string
	managementURL string
	tick          world.TickNum
	history       uint64
	streamEpoch   uint64
	fresh         bool
}

type childLog struct {
	mu      sync.Mutex
	partial []byte
	lines   []string
	start   started
	serving chan started
}

type logLine struct {
	Message           string `json:"message"`
	Address           string `json:"address"`
	ManagementAddress string `json:"management_address"`
	Tick              uint64 `json:"tick"`
	History           uint64 `json:"history"`
	StreamEpoch       uint64 `json:"stream_epoch"`
	Fresh             bool   `json:"fresh"`
}

func (c *childLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.partial = append(c.partial, p...)

	for {
		end := bytes.IndexByte(c.partial, '\n')
		if end < 0 {
			return len(p), nil
		}

		c.line(string(c.partial[:end]))
		c.partial = c.partial[end+1:]
	}
}

func (c *childLog) line(text string) {
	c.lines = append(c.lines, text)

	var line logLine
	if json.Unmarshal([]byte(text), &line) != nil {
		return
	}

	switch line.Message {
	case "the shard was recovered from snapshots":
		c.start.tick = world.TickNum(line.Tick)
		c.start.history, c.start.streamEpoch, c.start.fresh = line.History, line.StreamEpoch, line.Fresh
	case "the shard is serving":
		c.start.url = "http://" + line.Address
		c.start.managementURL = "http://" + line.ManagementAddress

		select {
		case c.serving <- c.start:
		default:
		}
	}
}

func (c *childLog) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return strings.Join(c.lines, "\n")
}

func startChild(t *testing.T, dir, stallFile string) (*child, started) {
	t.Helper()

	exe, err := os.Executable()
	require.NoError(t, err)

	c := &child{t: t, out: &childLog{serving: make(chan started, 1)}, exited: make(chan struct{})}

	c.cmd = exec.CommandContext(t.Context(), exe)
	c.cmd.Env = []string{
		childEnv + "=1",
		stallEnv + "=" + stallFile,
		"WORLD_PROJECT=test",
		"WORLD_SHARD_ID=one",
		fmt.Sprintf("WORLD_TICK_RATE=%d", testTickRate),
		"WORLD_SNAPSHOT_DIR=" + dir,
		"WORLD_SNAPSHOT_RATE=50",
		"WORLD_AUTH_MODE=DEV",
		"WORLD_COMMAND_RATE=-1",
		"WORLD_DEBUG=true",
		"WORLD_MANAGEMENT_LISTEN=127.0.0.1:0",
		"OTEL_EXPORTER_OTLP_ENDPOINT=",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=",
		"SENTRY_DSN=",
		"POSTHOG_API_KEY=",
		"LOG_FORMAT=json",
		"LOG_LEVEL=info",
	}
	c.cmd.Stdout, c.cmd.Stderr = c.out, c.out

	stdin, err := c.cmd.StdinPipe()
	require.NoError(t, err)

	c.stdin = stdin

	require.NoError(t, c.cmd.Start())

	go func() {
		c.err = c.cmd.Wait()

		close(c.exited)
	}()

	t.Cleanup(func() {
		_ = c.cmd.Process.Kill()
		<-c.exited
		_ = c.stdin.Close()

		if t.Failed() {
			t.Logf("the child's output:\n%s", c.out.text())
		}
	})

	select {
	case start := <-c.out.serving:
		return c, start
	case <-c.exited:
		require.FailNow(t, "the child exited before it served", "%v\n%s", c.err, c.out.text())
	case <-time.After(2 * time.Minute):
		require.FailNow(t, "the child did not serve", "%s", c.out.text())
	}

	return nil, started{}
}

func (c *child) wait() error {
	c.t.Helper()

	select {
	case <-c.exited:
		return c.err
	case <-time.After(2 * time.Minute):
		require.FailNow(c.t, "the child did not exit", "%s", c.out.text())

		return nil
	}
}

// -------------------------------------------------------------------------------------------------
// The test
// -------------------------------------------------------------------------------------------------

func volley(t *testing.T, crowd []*player, streams []*stream, rounds int) {
	t.Helper()

	for range rounds {
		for i, p := range crowd {
			p.hit(streams[i])
		}
	}

	for i, p := range crowd {
		require.Eventually(t, func() bool { return p.unanswered() == 0 }, time.Minute, time.Millisecond,
			"player %d has commands with no reply", i)
	}
}

func playUntil(t *testing.T, crowd []*player, streams []*stream, until world.TickNum) {
	t.Helper()

	for {
		volley(t, crowd, streams, 2)

		behind := false

		for _, l := range streams {
			behind = behind || l.tick() < until
		}

		if !behind {
			return
		}
	}
}

// TestKillAndRestart kills a serving shard's process while its async snapshot writer is stalled,
// starts another on the same snapshot directory, and checks client rollback to the last durable
// snapshot, reconnect-token continuity, and clean SIGTERM shutdown.
func TestKillAndRestart(t *testing.T) {
	const (
		stretch = 200
		lost    = 80
	)

	factory := childGame()
	dir := t.TempDir()
	stallFile := filepath.Join(t.TempDir(), "stall")

	scratch := boot(t, options(t, t.TempDir(), factory), factory)
	catalog := scratch.host.Catalog()

	require.NoError(t, scratch.host.Close())

	first, one := startChild(t, dir, stallFile)
	require.True(t, one.fresh, "the first start is of a new snapshot directory")
	require.NotZero(t, one.history)

	crowd := make([]*player, childPlayers)
	streams := make([]*stream, childPlayers)

	for i := range crowd {
		crowd[i] = newPlayer(t, i, one.url, catalog)
		t.Cleanup(crowd[i].closeIdle)

		l, err := crowd[i].open(nil)
		require.NoError(t, err)

		streams[i] = l
	}

	playUntil(t, crowd, streams, stretch)

	// Stall the snapshot writer: the shard keeps ticking while nothing after the last completed
	// snapshot reaches disk.
	require.NoError(t, os.WriteFile(stallFile, nil, 0o600))
	require.Eventually(t, func() bool {
		_, err := os.Stat(stallFile + stalledSuffix)

		return err == nil
	}, time.Minute, time.Millisecond, "the child's snapshot writer did not stall")

	httpClient, closeIdle := session.NewH2CClient()
	defer closeIdle()

	debug := worldv3connect.NewDebugServiceClient(httpClient, one.managementURL)
	height := func() world.TickNum {
		resp, err := debug.GetState(t.Context(), connect.NewRequest(&worldv3.GetStateRequest{}))
		require.NoError(t, err)

		return world.TickNum(resp.Msg.GetTickHeight())
	}

	hung := height()

	const unlogged = 3

	for range unlogged {
		for i, p := range crowd {
			p.hit(streams[i])
		}
	}

	// The tick loop does not wait for the snapshot writer: the shard runs on.
	var ran world.TickNum

	require.Eventually(t, func() bool {
		ran = height()

		return ran >= hung+lost
	}, time.Minute, 5*time.Millisecond, "the shard stopped ticking when its snapshot writer stalled")

	seen := make([]world.TickNum, childPlayers)

	for i, l := range streams {
		p := crowd[i]

		require.Eventually(
			t,
			func() bool { return l.tick() >= hung+lost && p.unanswered() == 0 },
			time.Minute,
			time.Millisecond,
			"player %d: at tick %d with %d commands unanswered",
			i,
			l.tick(),
			p.unanswered(),
		)
		require.True(t, l.open(), "player %d lost its session", i)

		seen[i] = l.tick()
	}

	// SIGKILL: no shutdown snapshot can be written.
	require.NoError(t, first.cmd.Process.Kill())

	var exit *exec.ExitError

	require.ErrorAs(t, first.wait(), &exit)

	status, ok := exit.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.True(t, status.Signaled(), "the first process was killed: %v", exit)

	for i, l := range streams {
		require.Error(t, l.ended(), "player %d's stream outlived its server", i)
	}

	// Start the second process on the same snapshot directory.
	require.NoError(t, os.Remove(stallFile))
	require.NoError(t, os.Remove(stallFile+stalledSuffix))

	second, two := startChild(t, dir, stallFile)

	assert.False(t, two.fresh)
	assert.Equal(t, one.history, two.history, "a restart is the same history")
	assert.Greater(t, two.streamEpoch, one.streamEpoch, "a restart is a new stream epoch")

	require.LessOrEqual(t, two.tick, hung, "the shard came back with a tick its snapshots could not have")
	require.LessOrEqual(t, two.tick+lost, ran, "the shard came back with ticks run after the stall")

	lostHits := make([]int64, childPlayers)
	lostAcks := 0

	for i, p := range crowd {
		require.Greater(t, seen[i], two.tick, "player %d holds no state of a tick the restart took back", i)

		p.mu.Lock()

		acks := 0

		for _, tick := range p.told {
			if tick <= two.tick {
				continue
			}

			acks++
		}

		unanswered := len(p.pending)
		p.mu.Unlock()

		require.GreaterOrEqual(t, acks, unlogged)
		require.Zero(t, unanswered)

		lostHits[i] = int64(acks)
		lostAcks += acks
	}

	// Reconnect every player with its existing mirror.
	for i, p := range crowd {
		p.url = two.url

		l, err := p.open(streams[i].mirror)
		require.NoError(t, err)

		streams[i] = l
	}

	resent := 0

	for i, p := range crowd {
		l := streams[i]

		require.Eventually(t, l.live, time.Minute, time.Millisecond, "player %d has no frames from the restart", i)

		p.mu.Lock()
		epochs := append([]uint64(nil), p.epochs...)
		p.mu.Unlock()

		require.Equal(t, []uint64{one.streamEpoch, two.streamEpoch}, epochs, "player %d", i)

		l.mu.Lock()
		kept := l.mirror.SequenceSpaceKept()
		l.mu.Unlock()

		require.True(t, kept, "player %d was not told the reconnect token it held", i)

		resent += p.unanswered()

		p.resend(l)
	}

	require.Zero(t, resent)

	playUntil(t, crowd, streams, two.tick+stretch)

	commands := 0

	for i, p := range crowd {
		require.NoError(t, p.settle())

		p.mu.Lock()
		codes := maps.Clone(p.codes)
		p.mu.Unlock()

		require.Len(t, codes, 1, "player %d was answered %v", i, codes)

		sent := int(p.sent())
		require.Equal(t, sent, codes[worldv3.ReplyCode_REPLY_CODE_OK], "player %d", i)

		commands += sent
	}

	// Clean SIGTERM: final snapshot is written and sessions get the last tick.
	require.NoError(t, second.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, second.wait(), "a shard told to stop exits with status 0\n%s", second.out.text())

	for _, l := range streams {
		_ = l.ended()
	}

	last := streams[0].tick()

	for i, l := range streams {
		require.Equal(t, last, l.tick(), "player %d did not get the last tick", i)

		l.mu.Lock()
		gaps := l.mirror.Gaps()
		l.mu.Unlock()
		require.Zero(t, gaps, "player %d missed a frame after the restart", i)
	}

	// Third host recovers the clean shutdown snapshot and matches every mirror byte for byte.
	ref := &reference{catalog: catalog, players: childPlayers}

	opts := options(t, dir, factory)
	opts.Links = []server.Link{ref}
	opts.Debug = true

	third := serve(t, opts, factory)

	for i, p := range crowd {
		hits := int64(p.sent())
		require.Equal(t, int64(heroHP)-(hits-lostHits[i]), health(t, third, i),
			"player %d sent %d hits, and %d were acknowledged from rolled-back ticks", i, hits, lostHits[i])
	}

	require.NoError(t, third.stop())

	require.Equal(t, last, ref.recoveredAt, "the snapshot ends at the tick the sessions ended at")
	require.Equal(t, one.history, third.host.History())

	for i, l := range streams {
		diff := synctest.Diff(catalog, ref.recovered[i], l.held())
		require.Empty(t, diff, "player %d at tick %d", i, last)
	}

	t.Logf("recovered at %d, %d commands, %d replies from lost ticks", two.tick, commands, lostAcks)
}
