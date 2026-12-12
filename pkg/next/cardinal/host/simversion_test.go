package host_test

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
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
)

// fixtureTimeout bounds the builds and every run of the fixture's binaries.
const fixtureTimeout = 5 * time.Minute

// buildFixture builds the game in testdata/simversion, with the build tags given, into dir.
func buildFixture(ctx context.Context, t *testing.T, dir, tags string) string {
	t.Helper()

	gobin, err := exec.LookPath("go")
	require.NoError(t, err, "the test builds binaries with the go command")

	out := filepath.Join(dir, "game"+strings.ReplaceAll(tags, ",", "_"))

	// No VCS stamp: the checkout the test runs in need not be one git can read.
	cmd := exec.CommandContext(ctx, gobin,
		"build", "-buildvcs=false", "-tags", tags, "-o", out, "./testdata/simversion")

	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")

	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "go build -tags %q: %s", tags, output)

	return out
}

// syncBuffer is an output both of a process's streams write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// fixtureRun is one run of a fixture binary.
type fixtureRun struct {
	t      *testing.T
	cmd    *exec.Cmd
	out    *syncBuffer
	exited chan struct{}
	err    error
}

// runGame starts a fixture binary on the journal in dir with the arguments given. extra is added
// to its environment.
func runGame(ctx context.Context, t *testing.T, binary, dir string, extra []string, args ...string) *fixtureRun {
	t.Helper()

	g := &fixtureRun{t: t, out: &syncBuffer{}, exited: make(chan struct{})}

	g.cmd = exec.CommandContext(ctx, binary, args...)

	g.cmd.Env = append([]string{
		"CARDINAL_PROJECT=test",
		"CARDINAL_SHARD_ID=simversion",
		"CARDINAL_TICK_RATE=100",
		"CARDINAL_JOURNAL_DIR=" + dir,
		"CARDINAL_AUTH_MODE=DEV",
		"OTEL_EXPORTER_OTLP_ENDPOINT=",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=",
		"SENTRY_DSN=",
		"POSTHOG_API_KEY=",
		"LOG_FORMAT=json",
		"LOG_LEVEL=info",
		// A fixture is small. The garbage collector keeps it under 256 MiB, and a runaway one dies
		// at 1 GiB, a cap the fixture puts on its own data segment (RLIMIT_DATA) when it starts.
		"GOMEMLIMIT=256MiB",
		"FIXTURE_MEMORY_LIMIT=1073741824",
	}, extra...)
	g.cmd.Stdout, g.cmd.Stderr = g.out, g.out

	// The fixture exits when its stdin closes, which it does when this test's process ends.
	_, err := g.cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, g.cmd.Start())

	go func() {
		g.err = g.cmd.Wait()

		close(g.exited)
	}()

	t.Cleanup(func() {
		_ = g.cmd.Process.Kill()
		<-g.exited

		if t.Failed() {
			t.Logf("%s %v printed:\n%s", filepath.Base(binary), args, g.out.String())
		}
	})

	return g
}

// wait waits for the game to exit and returns its exit status, or -1 for a game a signal ended.
func (g *fixtureRun) wait() int {
	g.t.Helper()

	select {
	case <-g.exited:
	case <-time.After(fixtureTimeout):
		require.FailNow(g.t, "the game did not exit", "%s", g.out.String())
	}

	if exit, ok := errors.AsType[*exec.ExitError](g.err); ok {
		return exit.ExitCode()
	}

	require.NoError(g.t, g.err)

	return 0
}

// serving waits until the game serves, and returns what it logged of its recovery.
func (g *fixtureRun) serving() recoveryLine {
	g.t.Helper()

	var line recoveryLine

	require.Eventually(g.t, func() bool {
		for text := range strings.SplitSeq(g.out.String(), "\n") {
			var l recoveryLine
			if json.Unmarshal([]byte(text), &l) != nil {
				continue
			}

			switch l.Message {
			case "the shard was recovered from its journal":
				line = l
			case "the shard is serving":
				return true
			}
		}

		return false
	}, fixtureTimeout, 10*time.Millisecond, "the game did not serve")

	return line
}

// stop stops the game cleanly, as SIGINT does, and waits for it.
func (g *fixtureRun) stop() {
	g.t.Helper()

	require.NoError(g.t, g.cmd.Process.Signal(syscall.SIGINT))
	require.Equal(g.t, host.ExitOK, g.wait(), "a clean stop")
}

// replayCounts reads a replay's summary: the result, the ticks and how many were verified,
// reconstructed and unverified.
var replayCounts = regexp.MustCompile(
	`replay (\w+) journal=\S+ from=\d+ to=\d+ ticks=(\d+) verified=(\d+) reconstructed=(\d+) unverified=(\d+) `)

// recoveryLine is the part of the host's recovery log line the test reads.
type recoveryLine struct {
	Message            string `json:"message"`
	Snapshot           uint64 `json:"snapshot"`
	Replayed           int    `json:"replayed"`
	SimVersion         string `json:"sim_version"`
	SnapshotSimVersion string `json:"snapshot_sim_version"`
}

// TestABuildRefusesHistoryAnotherBuildLogged is the review's F1 case with real binaries: two
// builds of one game that differ in nothing but a system's body, built from testdata/simversion.
// Build A takes a command, its tick becomes durable, and it is killed. Build B has A's schema,
// schedule and configuration and computes the same states, but answers the command otherwise: it
// must not recover A's history as its own. It refuses to start, and says how to go on; its replay
// of that history checks none of it, and fails unless told to allow that. The way on works: A
// recovers its history and stops cleanly, and B starts from A's last snapshot. The last resort the
// refusal names works too: B pinned to A's version with CARDINAL_SIM_VERSION recovers A's history
// (review F1).
func TestABuildRefusesHistoryAnotherBuildLogged(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 2*fixtureTimeout)
	defer cancel()

	bin := t.TempDir()
	a, b := buildFixture(ctx, t, bin, ""), buildFixture(ctx, t, bin, "simversion_b")
	dir := t.TempDir()

	// A takes the command and is killed once its tick is durable.
	crashed := runGame(ctx, t, a, dir, []string{"FIXTURE_COLLECT=kill"})
	require.Equal(t, -1, crashed.wait(), "killed by its own SIGKILL")

	collected := regexp.MustCompile(`collected tick=(\d+) code=rejected message="closed"\n`).
		FindStringSubmatch(crashed.out.String())
	require.NotNil(t, collected, "A answered the command")
	require.Contains(t, crashed.out.String(), "durable through=")

	// B refuses the history A left, names the versions and says what to do.
	refused := runGame(ctx, t, b, dir, nil)
	require.Equal(t, host.ExitUsage, refused.wait())

	said := refused.out.String()
	assert.Contains(t, said, "simulation version")
	assert.Contains(t, said, "tick 1")
	assert.Contains(t, said, "start that build on the directory and stop it with SIGINT or SIGTERM")
	assert.NotContains(t, said, "the shard is serving")

	// As a last resort it names the pin: A's version whole, which A's version mode prints too.
	pin := regexp.MustCompile(`CARDINAL_SIM_VERSION=([0-9a-f]{64})`).FindStringSubmatch(said)
	require.NotNil(t, pin, "the refusal names the pin: %s", said)
	assert.Contains(t, said, "whose simulation is unchanged")

	printed := runGame(ctx, t, a, dir, nil, "version")
	require.Equal(t, host.ExitOK, printed.wait())
	require.Contains(t, printed.out.String(), "sim_version="+pin[1]+"\n")

	// Pinned to A's version, B starts on a copy of the journal, recovers A's history as its own and
	// stops cleanly. The test's B computes the same states as A, which is what makes the pin sound;
	// the rest of this test goes on from the original, which nothing has recovered.
	copied := t.TempDir()
	require.NoError(t, os.CopyFS(copied, os.DirFS(dir)))

	pinned := runGame(ctx, t, b, copied, []string{"CARDINAL_SIM_VERSION=" + pin[1]})
	recovery := pinned.serving()
	assert.Positive(t, recovery.Replayed, "B replayed A's history")
	assert.Equal(t, pin[1], recovery.SimVersion, "B runs as A's version")
	pinned.stop()

	version := runGame(ctx, t, b, copied, []string{"CARDINAL_SIM_VERSION=" + pin[1]}, "version")
	require.Equal(t, host.ExitOK, version.wait())
	assert.Contains(t, version.out.String(), "sim_version="+pin[1]+"\n")

	// B's replay of A's history runs it and checks none of it, and says so.
	unchecked := runGame(ctx, t, b, dir, nil, "replay", "--journal", dir)
	require.Equal(t, host.ExitUnverified, unchecked.wait(), unchecked.out.String())

	counts := replayCounts.FindStringSubmatch(unchecked.out.String())
	require.NotNil(t, counts, "the summary: %s", unchecked.out.String())
	assert.Equal(t, "unverified", counts[1])
	assert.Equal(t, "0", counts[3], "verified")
	assert.NotEqual(t, "0", counts[5], "unverified")

	allowed := runGame(ctx, t, b, dir, nil, "replay", "--journal", dir, "--allow-unverified")
	require.Equal(t, host.ExitOK, allowed.wait(), allowed.out.String())

	// A's replay of the same ticks checks them.
	checked := runGame(ctx, t, a, dir, nil, "replay", "--journal", dir, "--to", collected[1])
	require.Equal(t, host.ExitOK, checked.wait(), checked.out.String())

	counts = replayCounts.FindStringSubmatch(checked.out.String())
	require.NotNil(t, counts, "the summary: %s", checked.out.String())
	assert.Equal(t, "ok", counts[1])
	assert.Equal(t, counts[2], counts[3], "every tick verified")

	// A recovers what it wrote, and stops cleanly: its stop writes a snapshot.
	recovered := runGame(ctx, t, a, dir, nil)
	recovery = recovered.serving()
	assert.Positive(t, recovery.Replayed)
	recovered.stop()

	versionA := recovery.SimVersion
	require.Len(t, versionA, 64)

	// B starts from A's snapshot, with nothing to replay.
	upgraded := runGame(ctx, t, b, dir, nil)
	recovery = upgraded.serving()

	assert.Zero(t, recovery.Replayed)
	assert.Positive(t, recovery.Snapshot)
	assert.Equal(t, versionA, recovery.SnapshotSimVersion, "the snapshot is A's")
	assert.NotEqual(t, versionA, recovery.SimVersion, "B is a version of its own")
	upgraded.stop()

	// The same binary is the same version every time it starts.
	again := runGame(ctx, t, b, dir, nil)
	assert.Equal(t, recovery.SimVersion, again.serving().SimVersion)
	again.stop()

	version = runGame(ctx, t, b, dir, nil, "version")
	require.Equal(t, host.ExitOK, version.wait())
	assert.Contains(t, version.out.String(), fmt.Sprintf("sim_version=%s\n", recovery.SimVersion))

	_, err := hex.DecodeString(recovery.SimVersion)
	require.NoError(t, err)
}
