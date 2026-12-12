package host_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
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

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica/replicatest"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/examples/rampage/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// -------------------------------------------------------------------------------------------------
// The child: this test binary, run as a shard
// -------------------------------------------------------------------------------------------------

const (
	// childEnv, when set, makes the test binary a shard: it runs childMain and none of its tests.
	childEnv = "CARDINAL_HOST_TEST_CHILD"
	// stallEnv names the file whose existence hangs the child's journal storage.
	stallEnv = "CARDINAL_HOST_TEST_STALL"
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

// childGame is the game the child serves: combat, whose hits are not durable, and the vault, whose
// deposits are.
func childGame() []cardinal.ModuleDef {
	return game(childPlayers, transport.Module(), vaultModule(cardinal.Durable()))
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
	tick          cardinal.TickNum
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
		c.start.tick = cardinal.TickNum(line.Tick)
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
		"CARDINAL_PROJECT=test",
		"CARDINAL_SHARD_ID=one",
		fmt.Sprintf("CARDINAL_TICK_RATE=%d", testTickRate),
		"CARDINAL_JOURNAL_DIR=" + dir,
		"CARDINAL_SNAPSHOT_RATE=100",
		"CARDINAL_AUTH_MODE=DEV",
		// The test asks the first process how far it has ticked while its disk hangs, on the
		// management listener, at a port the system picks: no test binds the default.
		"CARDINAL_DEBUG=true",
		"CARDINAL_MANAGEMENT_LISTEN=127.0.0.1:0",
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

// volley sends rounds of commands for each player, a hit and a deposit a round, and waits until
// every command a player has sent has its reply. The deposit is durable, and is the later of the
// two: when a volley is over, the journal has every tick that ran one of its commands.
func volley(t *testing.T, crowd []*player, streams []*stream, rounds int) {
	t.Helper()

	for range rounds {
		for i, p := range crowd {
			p.hit(streams[i])
			p.deposit(streams[i])
		}
	}

	for i, p := range crowd {
		require.Eventually(t, func() bool { return p.unanswered() == 0 }, time.Minute, time.Millisecond,
			"player %d has commands with no reply", i)
	}
}

// playUntil sends volleys until every player has seen the tick.
func playUntil(t *testing.T, crowd []*player, streams []*stream, until cardinal.TickNum) {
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
// frames: the state of ticks the journal does not have, and in them the replies to the commands
// that are not durable. The replies to the durable commands wait. So when the process is killed,
// every client holds state and acknowledgements of ticks that are gone, and no client holds a
// reply to a durable command of one. The shard comes back at the last tick its journal has, lower
// than what the sessions had seen, under a new stream epoch, with the clients' sequence spaces as
// they were. The clients send again what they have no reply to: the durable commands of the lost
// ticks, which run now. The commands that were acknowledged from a lost tick are not sent again,
// and are in no tick: lost acknowledgements, which is what a game gets for a command it does not
// declare durable. No command of either kind runs twice.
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

	debug := cardinalv2connect.NewDebugServiceClient(httpClient, one.managementURL)
	height := func() cardinal.TickNum {
		resp, err := debug.GetState(t.Context(), connect.NewRequest(&cardinalv2.GetStateRequest{}))
		require.NoError(t, err)

		return cardinal.TickNum(resp.Msg.GetTickHeight())
	}

	// The journal's writer hung in a write no later than this tick.
	hung := height()

	// Commands that are sent now run in ticks the journal does not have: a hit and a deposit a
	// round.
	const unlogged = 3

	for range unlogged {
		for i, p := range crowd {
			p.hit(streams[i])
			p.deposit(streams[i])
		}
	}

	// The tick loop does not wait for the disk: the shard runs on.
	var ran cardinal.TickNum

	require.Eventually(t, func() bool {
		ran = height()

		return ran >= hung+lost
	}, time.Minute, 5*time.Millisecond, "the shard stopped ticking when its disk hung")

	// Nor do the sessions: each has the frames of those ticks, and in them the replies to its
	// hits. The replies to its deposits wait for a journal that does not answer.
	seen := make([]cardinal.TickNum, childPlayers)

	for i, l := range streams {
		p := crowd[i]

		require.Eventually(
			t,
			func() bool { return l.tick() >= hung+lost && p.unanswered() == unlogged },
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

	// What each client holds of the ticks that are gone, now that its stream has ended and nothing
	// more can reach it: state, the acknowledgements of the hits it sent while the disk hung, and
	// no reply to a deposit.
	lostAcks := 0

	for i, p := range crowd {
		require.Greater(t, seen[i], two.tick, "player %d holds no state of a tick the restart took back", i)

		p.mu.Lock()

		acks := 0

		for seq, how := range p.told {
			if how.tick <= two.tick {
				continue
			}

			_, durable := p.slips[seq]

			require.False(t, durable || how.batch,
				"player %d: durable command %d was answered from tick %d, and the shard came back at %d",
				i, seq, how.tick, two.tick)

			acks++
		}

		unanswered := len(p.pending)

		for seq := range p.pending {
			require.Contains(t, p.slips, seq, "player %d: command %d, which is not durable, has no reply", i, seq)
		}

		p.mu.Unlock()

		require.Equal(t, unlogged, acks, "player %d: acknowledgements of ticks that are gone", i)
		require.Equal(t, unlogged, unanswered, "player %d: durable commands of ticks that are gone", i)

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

		// What had no reply when the process died goes out again, under the numbers it had: the
		// deposits of the lost ticks. The hits of those ticks have their replies, and stay unsent.
		resent += p.unanswered()

		p.resend(l)
	}

	require.Equal(t, unlogged*childPlayers, resent)

	playUntil(t, crowd, streams, two.tick+stretch)

	// Every command was answered exactly once, by one process or the other: a deposit in a reply
	// batch, a hit in a frame.
	commands, deposits := 0, 0

	for i, p := range crowd {
		p.mu.Lock()

		for seq := uint64(1); seq <= p.seq; seq++ {
			require.Equal(t, 1, p.replies[seq], "player %d: command %d", i, seq)

			_, durable := p.slips[seq]
			require.Equal(t, durable, p.told[seq].batch, "player %d: command %d", i, seq)
		}

		require.Len(t, p.codes, 1, "player %d was answered %v", i, p.codes)
		require.Equal(t, int(p.seq), p.codes[cardinalv2.ReplyCode_REPLY_CODE_OK], "player %d", i)

		commands += int(p.seq)
		deposits += len(p.slips)
		p.mu.Unlock()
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
		require.Zero(t, l.mirror.Gaps(), "player %d missed a frame after the restart", i)
		l.mu.Unlock()
	}

	// The reference: the journal itself, opened by a third host in this process. The state it
	// recovers is the state the second process stopped with, and each mirror holds exactly what
	// its player may see of it.
	ref := &reference{catalog: catalog, players: childPlayers}

	opts := options(t, dir, mods)
	opts.Links = []host.Link{ref}
	opts.Debug = true

	third := serve(t, opts, mods)

	// No command ran twice, whichever process ran it. A deposit pays its slip in once, and every
	// deposit ran: the ones of the lost ticks in the second process. A hit takes one point off
	// the hero of the player that sent it, and every hit landed once but the ones acknowledged
	// from the lost ticks, which are in no tick.
	for i, p := range crowd {
		p.mu.Lock()

		slips := make([]int64, 0, len(p.slips))
		for _, slip := range p.slips {
			slips = append(slips, slip)
		}

		hits := int64(p.seq) - int64(len(p.slips))
		p.mu.Unlock()

		for n, runs := range deposited(t, third, slips...) {
			require.Equal(t, uint32(1), runs, "player %d: the deposit of slip %d ran %d times", i, slips[n], runs)
		}

		require.Equal(t, int64(heroHP)-(hits-unlogged), health(t, third, i),
			"player %d sent %d hits, and %d of them were acknowledged from ticks that are gone", i, hits, unlogged)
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

	t.Logf("journal hung by tick %d; the shard ran on to tick %d; killed with the players at ticks %v; recovered at "+
		"tick %d (%d ticks lost, all of them seen by the sessions); stream epoch %d, then %d; %d commands, %d of "+
		"them durable; none ran twice; no durable command was answered from a lost tick; %d acknowledgements of "+
		"commands that are not durable were lost with their ticks; %d durable commands were sent again after the "+
		"restart and ran then; stopped at tick %d; %s",
		hung, ran, seen, two.tick, ran-two.tick, one.streamEpoch, two.streamEpoch, commands, deposits, lostAcks,
		resent, last, strings.TrimSpace(replayed.stdout))
}
