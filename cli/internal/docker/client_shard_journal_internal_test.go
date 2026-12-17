package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// stoppedShard returns the inspection of the stopped container `world start` created for the
// instance game-2 of project demo, with a management token.
func stoppedShard() container.InspectResponse {
	cfg := &service.Config{WorldToml: worldtoml.Config{Project: "demo"}, ManagementToken: "t0k3n"}
	svc := service.WorldFromShard(cfg, worldtoml.Shard{ID: "game", InstanceID: "game-2"}, 1)

	return container.InspectResponse{
		Image:      "sha256:0123456789abcdef",
		State:      &container.State{Status: container.StateExited},
		Config:     &container.Config{Image: svc.Image, Env: append([]string{"PATH=/bin"}, svc.Env...)},
		HostConfig: &container.HostConfig{Binds: svc.Binds},
	}
}

// TestShardJournalIsWhatLastRanOnIt: the journal of a stopped instance is replayed on the image
// its container was created from, under the container's environment, without the management
// listener's: a replay serves nothing, and is given no token.
func TestShardJournalIsWhatLastRanOnIt(t *testing.T) {
	t.Parallel()

	inspect := stoppedShard()

	got, err := shardJournalFromInspect("demo", "game-2", inspect)
	require.NoError(t, err)

	assert.Equal(t, "demo", got.Project)
	assert.Equal(t, "game-2", got.Instance)
	assert.Equal(t, "demo-game-2-shard", got.Container)
	assert.Equal(t, "demo-game-2-shard-journal", got.Volume)
	assert.Equal(t, "sha256:0123456789abcdef", got.Image)
	assert.Equal(t, inspect.Config.Image, got.ImageName)

	assert.Contains(t, got.Env, "PATH=/bin")
	assert.Contains(t, got.Env, "WORLD_PROJECT=demo")
	assert.Contains(t, got.Env, "WORLD_SHARD_ID=game-2")
	assert.Contains(t, got.Env, "WORLD_JOURNAL_DIR=/journal")

	for _, kv := range got.Env {
		assert.False(t, strings.HasPrefix(kv, "WORLD_MANAGEMENT_"), kv)
	}

	// The container's own environment is left as it was.
	assert.Contains(t, inspect.Config.Env, "WORLD_MANAGEMENT_TOKEN=t0k3n")
}

func TestShardJournalOfAShardThatCannotBeReplayed(t *testing.T) {
	t.Parallel()

	for _, state := range []container.State{{Running: true}, {Paused: true, Running: true}, {Restarting: true}} {
		running := stoppedShard()
		running.State = &state

		_, err := shardJournalFromInspect("demo", "game-2", running)
		require.ErrorIs(t, err, ErrShardRunning, "%+v", state)
	}

	// A container from before the journal volume.
	old := stoppedShard()
	old.HostConfig.Binds = nil

	_, err := shardJournalFromInspect("demo", "game-2", old)
	require.ErrorIs(t, err, ErrNoShardJournal)
}

// fakeDaemon runs a shard-mode container: it prints what the test says on the attached stream,
// multiplexed as Docker does, and exits with the status the test says. It remembers what it was
// asked.
type fakeDaemon struct {
	stdout, stderr string
	status         int64
	startErr       error
	// hang keeps the container running until the caller gives up.
	hang bool

	mu         sync.Mutex
	created    client.ContainerCreateOptions
	calls      []string
	removed    client.ContainerRemoveOptions
	removeOK   bool // the context of the removal was live
	removeOnce sync.Once
	removedCh  chan struct{}

	conn net.Conn
	exit chan int64
}

func (f *fakeDaemon) call(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, name)
}

func (f *fakeDaemon) ContainerCreate(
	_ context.Context, options client.ContainerCreateOptions,
) (client.ContainerCreateResult, error) {
	f.call("create")
	f.created = options
	f.exit = make(chan int64, 1)

	return client.ContainerCreateResult{ID: "replay-1"}, nil
}

func (f *fakeDaemon) ContainerAttach(
	_ context.Context, id string, options client.ContainerAttachOptions,
) (client.ContainerAttachResult, error) {
	f.call("attach " + id)

	if !options.Stream || !options.Stdout || !options.Stderr {
		return client.ContainerAttachResult{}, errors.New("attach without the streams")
	}

	daemon, cli := net.Pipe()
	f.conn = daemon

	return client.ContainerAttachResult{
		HijackedResponse: client.NewHijackedResponse(cli, "application/vnd.docker.multiplexed-stream"),
	}, nil
}

func (f *fakeDaemon) ContainerStart(
	_ context.Context, id string, _ client.ContainerStartOptions,
) (client.ContainerStartResult, error) {
	f.call("start " + id)

	if f.startErr != nil {
		return client.ContainerStartResult{}, f.startErr
	}

	go func() {
		_, _ = f.conn.Write(frame(1, f.stdout))
		_, _ = f.conn.Write(frame(2, f.stderr))

		if f.hang {
			return
		}

		_ = f.conn.Close()
		f.exit <- f.status
	}()

	return client.ContainerStartResult{}, nil
}

func (f *fakeDaemon) ContainerWait(
	ctx context.Context, id string, options client.ContainerWaitOptions,
) client.ContainerWaitResult {
	f.call("wait " + id + " " + string(options.Condition))

	result := make(chan container.WaitResponse, 1)
	errs := make(chan error, 1)

	go func() {
		select {
		case status := <-f.exit:
			result <- container.WaitResponse{StatusCode: status}
		case <-ctx.Done():
			errs <- ctx.Err()
		}
	}()

	return client.ContainerWaitResult{Result: result, Error: errs}
}

func (f *fakeDaemon) ContainerRemove(
	ctx context.Context, id string, options client.ContainerRemoveOptions,
) (client.ContainerRemoveResult, error) {
	f.call("remove " + id)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.removed, f.removeOK = options, ctx.Err() == nil
	if f.removedCh != nil {
		f.removeOnce.Do(func() { close(f.removedCh) })
	}

	return client.ContainerRemoveResult{}, nil
}

// frame is one frame of Docker's multiplexed stream: stream 1 is standard output, 2 standard
// error.
func frame(stream byte, payload string) []byte {
	framed := make([]byte, 8+len(payload))
	framed[0] = stream
	binary.BigEndian.PutUint32(framed[4:8], uint32(len(payload)))
	copy(framed[8:], payload)

	return framed
}

// TestRunShardModeRunsTheImageOnTheJournal: the mode runs in a container of the shard's image,
// under the shard's environment, on the journal's volume, with no network and no published
// port; its output is the caller's, demultiplexed; and the container is removed.
func TestRunShardModeRunsTheImageOnTheJournal(t *testing.T) {
	t.Parallel()

	j, err := shardJournalFromInspect("demo", "game-2", stoppedShard())
	require.NoError(t, err)

	daemon := &fakeDaemon{stdout: "tick=1 digest=00000000000000aa\nreplay ok\n", stderr: "a warning\n"}

	var stdout, stderr bytes.Buffer
	require.NoError(t, runShardMode(t.Context(), daemon, j, &stdout, &stderr, "replay", "--journal", "/journal"))

	assert.Equal(t, daemon.stdout, stdout.String())
	assert.Equal(t, daemon.stderr, stderr.String())

	cfg, host := daemon.created.Config, daemon.created.HostConfig
	assert.Equal(t, j.Image, cfg.Image, "the image by its ID, which a rebuild does not move")
	assert.Equal(t, []string{"replay", "--journal", "/journal"}, cfg.Cmd)
	assert.Equal(t, j.Env, cfg.Env)
	assert.Equal(t, service.RoleReplay, cfg.Labels[service.RoleLabel])
	assert.Equal(t, "demo", cfg.Labels[service.ProjectLabel])
	assert.Empty(t, cfg.ExposedPorts)
	assert.Equal(t, container.NetworkMode("none"), host.NetworkMode)
	assert.Equal(t, []string{"demo-game-2-shard-journal:/journal"}, host.Binds)
	assert.Empty(t, host.PortBindings)
	assert.Empty(t, daemon.created.Name, "a name would block the next replay if this one were left behind")

	assert.Equal(t, []string{
		"create", "attach replay-1", "wait replay-1 next-exit", "start replay-1", "remove replay-1",
	}, daemon.calls, "attached and waited on before it starts")
	assert.True(t, daemon.removed.Force)
}

func TestRunShardModeReportsAModeThatFailed(t *testing.T) {
	t.Parallel()

	j, err := shardJournalFromInspect("demo", "game-2", stoppedShard())
	require.NoError(t, err)

	// The mode exits with a status.
	exited := &fakeDaemon{stderr: "replay: the journal is in use\n", status: 2}

	var stderr bytes.Buffer

	err = runShardMode(t.Context(), exited, j, &bytes.Buffer{}, &stderr, "replay")
	require.ErrorContains(t, err, "exited with status 2")
	assert.Equal(t, exited.stderr, stderr.String())
	assert.True(t, exited.removed.Force)

	// The container does not start.
	refused := &fakeDaemon{startErr: errors.New("no such image")}

	err = runShardMode(t.Context(), refused, j, &bytes.Buffer{}, &bytes.Buffer{}, "replay")
	require.ErrorContains(t, err, "no such image")
	assert.Contains(t, refused.calls, "remove replay-1")
}

// TestRunShardModeRemovesTheContainerWhenTheCallerGivesUp: a cancelled run, an interrupted
// replay, still removes its container.
func TestRunShardModeRemovesTheContainerWhenTheCallerGivesUp(t *testing.T) {
	t.Parallel()

	j, err := shardJournalFromInspect("demo", "game-2", stoppedShard())
	require.NoError(t, err)

	daemon := &fakeDaemon{stdout: "tick=1 digest=00000000000000aa\n", stderr: "partial diagnostic\n", hang: true}
	ctx, cancel := context.WithCancel(t.Context())
	stdout := &startedWriter{started: make(chan struct{})}

	var stderr bytes.Buffer

	go func() {
		// Cancelled once the mode has started printing.
		<-stdout.started
		cancel()
	}()

	err = runShardMode(ctx, daemon, j, stdout, &stderr, "replay")
	require.ErrorIs(t, err, context.Canceled)
	// Reading stderr immediately after return must not race with the stdcopy goroutine.
	_ = stderr.String()

	daemon.mu.Lock()
	defer daemon.mu.Unlock()

	assert.True(t, daemon.removed.Force)
	assert.True(t, daemon.removeOK, "removed under a context of its own")
}

// startedWriter closes started at its first write.
type startedWriter struct {
	once    sync.Once
	started chan struct{}
}

func (w *startedWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })

	return len(p), nil
}

// blockingWriter parks inside Write until unblock is closed, mimicking stdout piped to a stalled
// pager (such as `world replay --docker | less`).
type blockingWriter struct {
	once    sync.Once
	inWrite chan struct{}
	unblock chan struct{}
}

func (w *blockingWriter) Write(_ []byte) (int, error) {
	w.once.Do(func() { close(w.inWrite) })
	<-w.unblock

	return 0, errors.New("stdout closed")
}

// TestRunShardModeCancelWithBlockedStdoutRemovesContainerAndReturns verifies that Ctrl-C removes
// the replay container immediately before draining output and returns promptly even when
// stdcopy.StdCopy is blocked inside stdout.Write.
func TestRunShardModeCancelWithBlockedStdoutRemovesContainerAndReturns(t *testing.T) {
	t.Parallel()

	j, err := shardJournalFromInspect("demo", "game-2", stoppedShard())
	require.NoError(t, err)

	daemon := &fakeDaemon{
		stdout:    "tick=1 digest=00000000000000aa\n",
		stderr:    "x\n",
		hang:      true,
		removedCh: make(chan struct{}),
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stdout := &blockingWriter{
		inWrite: make(chan struct{}),
		unblock: make(chan struct{}),
	}

	t.Cleanup(func() { close(stdout.unblock) })

	done := make(chan error, 1)

	go func() {
		done <- runShardMode(ctx, daemon, j, stdout, &bytes.Buffer{}, "replay")
	}()

	// Wait until stdcopy is parked in stdout.Write, then interrupt.
	<-stdout.inWrite
	cancel()

	// Container removal must happen immediately — well before the copy-drain timeout expires.
	select {
	case <-daemon.removedCh:
	case <-time.After(shardModeCopyDrainTimeout / 2):
		t.Fatal("container was not removed before copy-drain timeout")
	}

	// runShardMode itself must return promptly instead of hanging forever on the blocked writer.
	select {
	case runErr := <-done:
		require.ErrorIs(t, runErr, context.Canceled)
	case <-time.After(shardModeCopyDrainTimeout + 2*time.Second):
		t.Fatal("runShardMode hung after cancel with blocked stdout writer")
	}

	daemon.mu.Lock()
	defer daemon.mu.Unlock()

	assert.True(t, daemon.removed.Force)
	assert.True(t, daemon.removeOK, "removed under a context of its own")
	assert.Contains(t, daemon.calls, "remove replay-1")
}
