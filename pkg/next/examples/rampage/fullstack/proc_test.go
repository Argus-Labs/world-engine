package fullstack_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
)

// -------------------------------------------------------------------------------------------------
// The binary
// -------------------------------------------------------------------------------------------------

// shardPackage is the main package the tests build and run.
const shardPackage = "github.com/argus-labs/world-engine/pkg/next/examples/rampage/shard"

// build is one way to build the shard binary.
type build struct {
	name string
	// env is added to the environment of `go build`.
	env []string
	// race builds with the race detector.
	race bool
	// runner, when set, is the program that runs the binary: an emulator, for a binary of another
	// architecture.
	runner string
	// self is set for this test binary, which serves the shard when shardEnv says so: see
	// shardMain. It is not built.
	self bool
}

// native is the build the tests serve: for this machine, and with the race detector when the
// tests themselves have it.
func native() build { return build{name: "native", race: raceEnabled} }

// binaries holds the binaries built so far, in a directory that TestMain removes.
var binaries struct {
	mu    sync.Mutex
	dir   string
	paths map[string]string
}

// TestMain gives the tests a directory for the binaries they build and removes it when they are
// done. It is not in the worktree, and not a fixed name in the temporary directory.
func TestMain(m *testing.M) {
	// A process of clients, which the benchmark starts, is this binary too.
	if url := os.Getenv(clientsURLEnv); url != "" {
		clientsMain(url)
	}

	// And so is the shard that TestKillAndRestart kills.
	if os.Getenv(shardEnv) != "" {
		shardMain()
	}

	dir, err := os.MkdirTemp("", "rampage-fullstack-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	binaries.dir, binaries.paths = dir, make(map[string]string)

	code := m.Run()

	_ = os.RemoveAll(dir)

	os.Exit(code)
}

// binary builds the shard once per build and returns the path of the binary.
func binary(tb testing.TB, b build) string {
	tb.Helper()

	binaries.mu.Lock()
	defer binaries.mu.Unlock()

	if b.self {
		path, err := os.Executable()
		require.NoError(tb, err)

		return path
	}

	if path, ok := binaries.paths[b.name]; ok {
		return path
	}

	path := filepath.Join(binaries.dir, "shard-"+b.name)

	args := []string{"build", "-o", path}
	if b.race {
		args = append(args, "-race")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, "go", append(args, shardPackage)...)
	cmd.Env = append(os.Environ(), b.env...)

	out, err := cmd.CombinedOutput()
	require.NoError(tb, err, "go build of the shard (%s):\n%s", b.name, out)

	binaries.paths[b.name] = path

	return path
}

// -------------------------------------------------------------------------------------------------
// What a run is configured with
// -------------------------------------------------------------------------------------------------

// genesis is the simulated time of tick 0 of every journal the tests record. It is given to the
// shard and not left to it, so that the process and the replay in this process agree on it.
const genesis = "2026-01-01T00:00:00Z"

// setup is the configuration of a run: what the serving process is given through its environment,
// and what the reference in this process is built from. A journal belongs to the setup it was
// recorded under.
type setup struct {
	tickRate int
	// seats, mobs, runTicks and chaos are the arena's, on top of Tier S.
	seats, mobs int
	runTicks    int
	chaos       bool
	// snapshotRate is the journal's snapshot interval, in ticks.
	snapshotRate int
}

// config returns the arena the setup asks for, as the shard binary derives it from its
// environment.
func (s setup) config() arena.Config {
	cfg := arena.TierS()
	cfg.Seats, cfg.Mobs, cfg.RunTicks, cfg.Chaos = s.seats, s.mobs, s.runTicks, s.chaos

	return cfg
}

// shardOptions returns what the shard of the setup is built with.
func (s setup) shardOptions(tb testing.TB) cardinal.ShardOptions {
	tb.Helper()

	at, err := time.Parse(time.RFC3339, genesis)
	require.NoError(tb, err)

	return cardinal.ShardOptions{TickRate: s.tickRate, Genesis: at}
}

// env returns the whole environment of a process that serves, or replays, a journal directory
// under the setup. Nothing of the test's own environment reaches the process: no collector, no
// log format and no port but the ones given here. The port is always one the system picks.
func (s setup) env(dir string) []string {
	return []string{
		"CARDINAL_PROJECT=rampage",
		"CARDINAL_SHARD_ID=fullstack",
		"CARDINAL_LISTEN=127.0.0.1:0",
		"CARDINAL_TICK_RATE=" + strconv.Itoa(s.tickRate),
		"CARDINAL_GENESIS=" + genesis,
		"CARDINAL_JOURNAL_DIR=" + dir,
		"CARDINAL_SNAPSHOT_RATE=" + strconv.Itoa(s.snapshotRate),
		// Every snapshot is kept, so that the run can be replayed from its first tick.
		"CARDINAL_SNAPSHOT_KEEP=-1",
		"CARDINAL_JOURNAL_SYNC=batch",
		"CARDINAL_AUTH_MODE=DEV",
		"CARDINAL_COMMAND_RATE=5000",
		"CARDINAL_COMMAND_BURST=5000",
		// The clients are sixteen mirrors in one test process, which a busy machine or the race
		// detector slows to a crawl: a session that is seconds behind is still a session here.
		// Dropping a client that lags is the host package's to test.
		"CARDINAL_LAG_LIMIT=30s",
		"CARDINAL_QUEUE_BYTES=33554432",
		// A shard told to stop writes each session the frames still queued for it, and this test
		// checks that every mirror gets them all. A mirror here may be up to the lag limit behind, so
		// the sessions' share of the shutdown bound, 8 s of the default 15 s, has to cover the 30 s
		// above: a minute gives them 38 s.
		"CARDINAL_SHUTDOWN_TIMEOUT=1m",
		"RAMPAGE_TIER=S",
		"RAMPAGE_SEATS=" + strconv.Itoa(s.seats),
		"RAMPAGE_MOBS=" + strconv.Itoa(s.mobs),
		"RAMPAGE_RUN_TICKS=" + strconv.Itoa(s.runTicks),
		"RAMPAGE_CHAOS=" + strconv.FormatBool(s.chaos),
		"OTEL_EXPORTER_OTLP_ENDPOINT=",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=",
		"SENTRY_DSN=",
		"POSTHOG_API_KEY=",
		"LOG_FORMAT=json",
		"LOG_LEVEL=info",
	}
}

// -------------------------------------------------------------------------------------------------
// A process
// -------------------------------------------------------------------------------------------------

// spawn starts a command and returns a channel that gets what it exited with.
//
// The process dies with this one. A test that fails kills what it started in its cleanup, but a
// test binary that is killed, or that the go command stops when its timeout passes, runs no
// cleanup. So the kernel is asked to kill the child when the thread that started it ends, and
// that thread is one this function keeps for nothing else until the child has exited: it ends
// when the test process does, and not before.
func spawn(cmd *exec.Cmd) (<-chan error, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}

	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL

	started := make(chan error, 1)
	exited := make(chan error, 1)

	go func() {
		// Never unlocked: the thread is not given back to the scheduler, which might end it.
		runtime.LockOSThread()

		if err := cmd.Start(); err != nil {
			started <- err

			return
		}

		started <- nil

		exited <- cmd.Wait()
	}()

	if err := <-started; err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Path, err)
	}

	return exited, nil
}

// deadline returns a context that ends a little before the test's own deadline, so that a test
// that is about to time out kills its processes and fails with their output, instead of being
// stopped from outside with nothing said.
func deadline(tb testing.TB) (context.Context, context.CancelFunc) {
	tb.Helper()

	if t, ok := tb.(*testing.T); ok {
		if at, has := t.Deadline(); has {
			return context.WithDeadline(context.Background(), at.Add(-20*time.Second))
		}
	}

	return context.WithCancel(context.Background())
}

// command returns the command that runs a binary of a build with an environment.
func command(ctx context.Context, b build, path string, env []string, args ...string) *exec.Cmd {
	if b.runner != "" {
		args = append([]string{path}, args...)
		path = b.runner
	}

	if b.self {
		env = append(slices.Clip(env), shardEnv+"=1")
	}

	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env

	return cmd
}

// simVersion returns the simulation version of a build of the shard binary under the setup, which
// its version mode prints.
func simVersion(tb testing.TB, b build, s setup) [32]byte {
	tb.Helper()

	got := runShard(tb, b, s.env(tb.TempDir()), "version")
	require.Equal(tb, host.ExitOK, got.code, "stderr: %s", got.stderr)

	m := regexp.MustCompile(`(?m)^sim_version=([0-9a-f]{64})$`).FindStringSubmatch(got.stdout)
	require.NotNil(tb, m, "stdout: %s", got.stdout)

	var version [32]byte

	_, err := hex.Decode(version[:], []byte(m[1]))
	require.NoError(tb, err)

	return version
}

// ran is what a process that was run to its end printed and exited with.
type ran struct {
	stdout, stderr string
	code           int
}

// runShard runs the shard binary in one of its modes that end by themselves, and waits for it.
func runShard(tb testing.TB, b build, env []string, args ...string) ran {
	tb.Helper()

	ctx, cancel := deadline(tb)
	defer cancel()

	var stdout, stderr bytes.Buffer

	cmd := command(ctx, b, binary(tb, b), env, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	exited, err := spawn(cmd)
	require.NoError(tb, err)

	out := ran{}

	if err := <-exited; err != nil {
		var exit *exec.ExitError

		require.ErrorAs(tb, err, &exit, "stderr: %s", stderr.String())

		out.code = exit.ExitCode()
	}

	out.stdout, out.stderr = stdout.String(), stderr.String()

	return out
}

// -------------------------------------------------------------------------------------------------
// A serving shard
// -------------------------------------------------------------------------------------------------

// server is a shard served by a second process.
type server struct {
	t      testing.TB
	cmd    *exec.Cmd
	out    *serverLog
	cancel context.CancelFunc

	exited chan struct{}
	err    error
}

// started is what a server's log says of its start.
type started struct {
	url      string
	tick     cardinal.TickNum
	snapshot cardinal.TickNum
	// replayed is how many ticks the recovery ran again, and verified, reconstructed and
	// unverified say how each was checked.
	replayed                            int
	verified, reconstructed, unverified int
	simVersion                          string
	history                             uint64
	streamEpoch                         uint64
	fresh                               bool
	rerun                               bool
	tornBytes                           int
}

// serverLog takes a server's output: it keeps the lines, and reads the start out of them.
type serverLog struct {
	mu      sync.Mutex
	partial []byte
	lines   []string
	start   started
	serving chan started
	aborts  int
}

// logLine is the part of a log line the tests read.
type logLine struct {
	Message       string `json:"message"`
	Address       string `json:"address"`
	Tick          uint64 `json:"tick"`
	Snapshot      uint64 `json:"snapshot"`
	Replayed      int    `json:"replayed"`
	Verified      int    `json:"verified"`
	Reconstructed int    `json:"reconstructed"`
	Unverified    int    `json:"unverified"`
	SimVersion    string `json:"sim_version"`
	History       uint64 `json:"history"`
	StreamEpoch   uint64 `json:"stream_epoch"`
	Fresh         bool   `json:"fresh"`
	Rerun         bool   `json:"rerun"`
	TornBytes     int    `json:"torn_bytes"`
}

func (l *serverLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.partial = append(l.partial, p...)

	for {
		end := bytes.IndexByte(l.partial, '\n')
		if end < 0 {
			return len(p), nil
		}

		l.line(string(l.partial[:end]))
		l.partial = l.partial[end+1:]
	}
}

func (l *serverLog) line(text string) {
	// A tick that aborts logs the stack of the system that panicked: thousands of them would be
	// most of what a failed test prints.
	const keep = 400

	if len(l.lines) < keep {
		l.lines = append(l.lines, text)
	}

	var line logLine
	if json.Unmarshal([]byte(text), &line) != nil {
		return
	}

	switch line.Message {
	case "the shard was recovered from its journal":
		l.start = started{
			tick: cardinal.TickNum(line.Tick), snapshot: cardinal.TickNum(line.Snapshot),
			replayed: line.Replayed, verified: line.Verified, reconstructed: line.Reconstructed,
			unverified: line.Unverified, simVersion: line.SimVersion, history: line.History,
			streamEpoch: line.StreamEpoch, fresh: line.Fresh, rerun: line.Rerun, tornBytes: line.TornBytes,
		}
	case "the shard is serving":
		l.start.url = "http://" + line.Address

		select {
		case l.serving <- l.start:
		default:
		}
	case "a tick aborted: a system panicked":
		l.aborts++
	}
}

func (l *serverLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return strings.Join(l.lines, "\n")
}

func (l *serverLog) aborted() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.aborts
}

// serve starts the shard binary on a journal directory and waits until it serves.
func serve(tb testing.TB, s setup, dir string) (*server, started) {
	tb.Helper()

	b := native()
	path := binary(tb, b)

	return serveCommand(tb, func(ctx context.Context) *exec.Cmd { return command(ctx, b, path, s.env(dir)) })
}

// serveCommand starts a process that serves a shard, with the command start returns, and waits
// until it serves.
func serveCommand(tb testing.TB, start func(context.Context) *exec.Cmd) (*server, started) {
	tb.Helper()

	ctx, cancel := deadline(tb)

	srv := &server{
		t: tb, out: &serverLog{serving: make(chan started, 1)}, cancel: cancel, exited: make(chan struct{}),
	}

	srv.cmd = start(ctx)
	srv.cmd.Stdout, srv.cmd.Stderr = srv.out, srv.out

	exited, err := spawn(srv.cmd)
	if err != nil {
		cancel()
		require.NoError(tb, err)
	}

	go func() {
		srv.err = <-exited

		close(srv.exited)
	}()

	tb.Cleanup(func() {
		_ = srv.cmd.Process.Kill()
		<-srv.exited
		cancel()

		if tb.Failed() {
			tb.Logf("the shard's output:\n%s", srv.out.text())
		}
	})

	select {
	case start := <-srv.out.serving:
		// The port is one the system picked for this process: never the default.
		require.NotContains(tb, start.url, ":5000")

		return srv, start
	case <-srv.exited:
		require.FailNow(tb, "the shard exited before it served", "%v\n%s", srv.err, srv.out.text())
	case <-time.After(3 * time.Minute):
		require.FailNow(tb, "the shard did not serve", "%s", srv.out.text())
	}

	return nil, started{}
}

// wait waits for the process to exit and returns what it exited with.
func (s *server) wait() error {
	s.t.Helper()

	select {
	case <-s.exited:
		return s.err
	case <-time.After(3 * time.Minute):
		require.FailNow(s.t, "the shard did not exit", "%s", s.out.text())

		return nil
	}
}

// kill kills the process, which gets to write nothing and to say nothing, and waits for it.
func (s *server) kill() {
	s.t.Helper()

	require.NoError(s.t, s.cmd.Process.Kill())

	s.requireKilled()
}

// requireKilled waits for the process and checks that a signal ended it.
func (s *server) requireKilled() {
	s.t.Helper()

	var exit *exec.ExitError

	require.ErrorAs(s.t, s.wait(), &exit)

	status, ok := exit.Sys().(syscall.WaitStatus)
	require.True(s.t, ok)
	require.True(s.t, status.Signaled(), "the process was killed: %v", exit)
}

// stop tells the process to stop and waits for it. A shard told to stop exits with status 0.
func (s *server) stop() {
	s.t.Helper()

	require.NoError(s.t, s.cmd.Process.Signal(syscall.SIGTERM))

	err := s.wait()
	if errors.Is(err, context.DeadlineExceeded) {
		require.FailNow(s.t, "the test ran out of time", "%s", s.out.text())
	}

	require.NoError(s.t, err, "a shard told to stop exits with status 0\n%s", s.out.text())
}
