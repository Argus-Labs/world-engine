package host_test

import (
	"bytes"
	"context"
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

	"github.com/argus-labs/world-engine/internal/testgame/combat"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/host"
	"github.com/argus-labs/world-engine/pkg/world/journal"
	"github.com/argus-labs/world-engine/pkg/world/replica/replicatest"
	"github.com/argus-labs/world-engine/pkg/world/transport"
	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
)

// -------------------------------------------------------------------------------------------------
// The child: this test binary, run as a shard
// -------------------------------------------------------------------------------------------------

const (
	// childEnv, when set, makes the test binary a shard: it runs childMain and none of its tests.
	childEnv = "WORLD_HOST_TEST_CHILD"
	// stallEnv names the file whose existence hangs the child's journal storage.
	stallEnv = "WORLD_HOST_TEST_STALL"
	// stalledSuffix is added to the stall file's name for the file the child writes when its
	// storage has hung.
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

func childGame() []world.ModuleDef {
	return game(childPlayers, transport.Module())
}

// childMain is the main function of a game, as a game writes it: its lock and codecs, what it
// decides in code, and host.Main, which reads the rest from the environment. It does not return.
func childMain() {
	mods := childGame()

	lock, err := gameLock(mods)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(host.ExitUsage)
	}

	host.Wire(lock, combat.WireCodecs()...)
	host.Configure(func(opts *host.Options) {
		// Whatever the environment says, a test's server takes a port the system picks.
		opts.Listen = "127.0.0.1:0"
		opts.WrapStorage = func(inner journal.Storage) journal.Storage {
			return &stallingStorage{Storage: inner, file: os.Getenv(stallEnv)}
		}
	})

	// The parent holds the other end of stdin for as long as it lives. A child whose parent has
	// gone, a test run that timed out say, has nobody to serve.
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)

		os.Exit(childExitOrphaned)
	}()

	host.Main(mods...)
}

// stallingStorage is a journal storage that hangs once a file exists, as a disk that stopped
// answering would: what the journal's writer hands it from then on never reaches the log. It says
// that it has hung by writing a second file.
type stallingStorage struct {
	journal.Storage

	file  string
	hangs sync.Once
}

// hang blocks for good if the stall file exists.
func (s *stallingStorage) hang() {
	if _, err := os.Stat(s.file); err != nil {
		return
	}

	s.hangs.Do(func() { _ = os.WriteFile(s.file+stalledSuffix, nil, 0o600) })

	select {}
}

func (s *stallingStorage) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	s.hang()

	return s.Storage.AppendSegment(ctx, id, data)
}

func (s *stallingStorage) SyncSegment(ctx context.Context, id uint64) error {
	s.hang()

	return s.Storage.SyncSegment(ctx, id)
}

func (s *stallingStorage) WriteSnapshot(ctx context.Context, tick uint64, data []byte) error {
	s.hang()

	return s.Storage.WriteSnapshot(ctx, tick, data)
}

// -------------------------------------------------------------------------------------------------
// The parent's side of a child
// -------------------------------------------------------------------------------------------------

// child is a shard served by a second process.
type child struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.Closer
	out   *childLog

	exited chan struct{}
	err    error
}

// started is what a child's log says of its start.
type started struct {
	url string
	// managementURL is the address of the management listener, which serves the debug service.
	managementURL string
	tick          world.TickNum
	history       uint64
	streamEpoch   uint64
	fresh         bool
}

// childLog takes a child's output: it keeps the lines, and reads the start out of them.
type childLog struct {
	mu      sync.Mutex
	partial []byte
	lines   []string
	start   started
	serving chan started
}

// logLine is the part of a log line the test reads.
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
	case "the shard was recovered from its journal":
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

// startChild starts a shard on dir in a second process and waits until it serves. Nothing of the
// test's own environment reaches it: no collector, no port, no log format but the ones given here.
func startChild(t *testing.T, dir, stallFile string) (*child, started) {
	t.Helper()

	exe, err := os.Executable()
	require.NoError(t, err)

	c := &child{t: t, out: &childLog{serving: make(chan started, 1)}, exited: make(chan struct{})}

	c.cmd = exec.CommandContext(context.Background(), exe)
	c.cmd.Env = []string{
		childEnv + "=1",
		stallEnv + "=" + stallFile,
		"WORLD_PROJECT=test",
		"WORLD_SHARD_ID=one",
		fmt.Sprintf("WORLD_TICK_RATE=%d", testTickRate),
		"WORLD_JOURNAL_DIR=" + dir,
		"WORLD_SNAPSHOT_RATE=100",
		"WORLD_AUTH_MODE=DEV",
		// Volleys can exceed the default rate on a fast runner. Every hit must reach
		// the game so we can compare the recovered state with the acknowledged hits.
		"WORLD_COMMAND_RATE=-1",
		// The test asks the first process how far it has ticked while its disk hangs, on the
		// management listener, at a port the system picks: no test binds the default.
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

// wait waits for the child to exit and returns what it exited with.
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

// volley sends hits and waits for every reply.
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

// playUntil sends volleys until every player has seen the tick.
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

// TestKillAndRestart kills a serving shard's process while its journal is behind, starts another
// on the same journal directory, and checks what a restart promises its clients, and what it
// does not.
//
// While the journal's disk hangs the shard goes on ticking, and its sessions go on getting the
// frames and replies from ticks the process will lose. The new baseline rolls the clients
// back, and already answered commands must not run again.
//
// It is not parallel: it shares its processors with a second process.
func TestKillAndRestart(t *testing.T) {
	const (
		// stretch is how many ticks each process serves before the test goes on: a few snapshot
		// intervals of the child's.
		stretch = 250
		// lost is how many ticks the first process runs, at least, with its journal hung.
		lost = 60
	)

	mods := childGame()
	dir := t.TempDir()
	stallFile := filepath.Join(t.TempDir(), "stall")

	// The catalog is the game's, whatever process serves it.
	scratch := boot(t, options(t, t.TempDir(), mods), mods)
	catalog := scratch.host.Catalog()

	require.NoError(t, scratch.host.Close())

	// The first process, on an empty directory.
	first, one := startChild(t, dir, stallFile)
	require.True(t, one.fresh, "the first start is of a new journal")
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

	// Its disk hangs: the shard goes on ticking, and nothing it runs from here on is in its log.
	require.NoError(t, os.WriteFile(stallFile, nil, 0o600))
	require.Eventually(t, func() bool {
		_, err := os.Stat(stallFile + stalledSuffix)

		return err == nil
	}, time.Minute, time.Millisecond, "the child's storage did not hang")

	httpClient, closeIdle := transport.NewH2CClient()
	defer closeIdle()

	debug := worldv2connect.NewDebugServiceClient(httpClient, one.managementURL)
	height := func() world.TickNum {
		resp, err := debug.GetState(t.Context(), connect.NewRequest(&worldv2.GetStateRequest{}))
		require.NoError(t, err)

		return world.TickNum(resp.Msg.GetTickHeight())
	}

	// The journal's writer hung in a write no later than this tick.
	hung := height()

	// These hits cannot reach the log.
	const unlogged = 3

	for range unlogged {
		for i, p := range crowd {
			p.hit(streams[i])
		}
	}

	// The tick loop does not wait for the disk: the shard runs on.
	var ran world.TickNum

	require.Eventually(t, func() bool {
		ran = height()

		return ran >= hung+lost
	}, time.Minute, 5*time.Millisecond, "the shard stopped ticking when its disk hung")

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

	// The process is killed. It gets to write nothing and to say nothing.
	require.NoError(t, first.cmd.Process.Kill())

	var exit *exec.ExitError

	require.ErrorAs(t, first.wait(), &exit)

	status, ok := exit.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.True(t, status.Signaled(), "the first process was killed: %v", exit)

	for i, l := range streams {
		require.Error(t, l.ended(), "player %d's stream outlived its server", i)
	}

	// The second process, on the same directory with a disk that answers.
	require.NoError(t, os.Remove(stallFile))
	require.NoError(t, os.Remove(stallFile+stalledSuffix))

	second, two := startChild(t, dir, stallFile)

	// It is the same history under a new stream epoch. The ticks the first process ran after its
	// journal hung are gone, and every session had seen some of them.
	assert.False(t, two.fresh)
	assert.Equal(t, one.history, two.history, "a restart is the same history")
	assert.Greater(t, two.streamEpoch, one.streamEpoch, "a restart is a new stream epoch")

	require.LessOrEqual(t, two.tick, hung, "the shard came back with a tick its journal could not have")
	require.LessOrEqual(t, two.tick+lost, ran, "the shard came back with ticks it ran after its journal hung")

	// Count every reply from after the recovered tick, including writes racing the stall.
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

	// The players come back, each with the mirror it had: the stream epoch and the reconnect token
	// it was last told, and state of a tick the shard no longer has.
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

		// The hello told them that the stream is another one, and the mirror started over from the
		// baseline. It also told them that their sequence space is the one they were in: the shard
		// remembers their numbers.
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
		require.Equal(t, sent, codes[worldv2.ReplyCode_REPLY_CODE_OK], "player %d", i)

		commands += sent
	}

	// The second process is told to stop, and stops cleanly: the sessions get its last tick.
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

	// The reference: the journal itself, opened by a third host in this process. The state it
	// recovers is the state the second process stopped with, and each mirror holds exactly what
	// its player may see of it.
	ref := &reference{catalog: catalog, players: childPlayers}

	opts := options(t, dir, mods)
	opts.Links = []host.Link{ref}
	opts.Debug = true

	third := serve(t, opts, mods)

	// Every hit ran once except those in ticks the restart rolled back.
	for i, p := range crowd {
		hits := int64(p.sent())
		require.Equal(t, int64(heroHP)-(hits-lostHits[i]), health(t, third, i),
			"player %d sent %d hits, and %d of them were acknowledged from ticks that are gone", i, hits, lostHits[i])
	}

	require.NoError(t, third.stop())

	require.Equal(t, last, ref.recoveredAt, "the journal ends at the tick the sessions ended at")
	require.Equal(t, one.history, third.host.History())

	for i, l := range streams {
		diff := replicatest.Diff(catalog, ref.recovered[i], l.held())
		require.Empty(t, diff, "player %d at tick %d", i, last)
	}

	// And the journal that went through the kill replays from end to end.
	replayed := runMain(options(t, dir, mods), mods, "replay", "--journal", dir)
	require.Equal(t, host.ExitOK, replayed.code, "%s%s", replayed.stdout, replayed.stderr)

	t.Logf("recovered at %d, %d commands, %d replies from lost ticks, %s",
		two.tick, commands, lostAcks, strings.TrimSpace(replayed.stdout))
}
