package root

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/tui/component/phasebox"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// bodyLines returns the box's content lines, borders stripped.
func bodyLines(box string) []string {
	var out []string

	for line := range strings.SplitSeq(ansi.Strip(box), "\n") {
		if strings.HasPrefix(line, "│") {
			out = append(out, strings.TrimSuffix(strings.TrimPrefix(line, "│ "), " │"))
		}
	}

	return out
}

// A box wider than the terminal gets soft-wrapped by it, breaking the borders;
// long lines must wrap inside the box instead, without losing any characters.
func TestEndpointsBox_WrapsToTerminalWidth(t *testing.T) {
	t.Parallel()

	const width = 40

	eps := []endpoint{
		{"API", "http://localhost:8080/some-organization/a-long-project-name/<instance>"},
		{"NATS", "nats://127.0.0.1:4222"},
		{strings.Repeat("s", 63), "127.0.0.1:8081"},
	}

	var content strings.Builder

	for line := range strings.SplitSeq(ansi.Strip(endpointsBox(eps, width)), "\n") {
		assert.LessOrEqual(t, ansi.StringWidth(line), width, "line overflows the terminal: %q", line)

		if strings.HasPrefix(line, "│") {
			content.WriteString(strings.Trim(line, "│ "))
		}
	}

	var want strings.Builder
	for _, e := range eps {
		want.WriteString(e.label + ":" + e.addr)
	}

	squash := func(s string) string { return strings.ReplaceAll(s, " ", "") }
	assert.Equal(t, squash(want.String()), squash(content.String()))
}

// Without a known terminal width every line stays whole on one row.
func TestEndpointsBox_NoWidthKeepsLinesWhole(t *testing.T) {
	t.Parallel()

	addr := "http://localhost:8080/some-organization/a-long-project-name/<instance>"
	assert.Contains(t, ansi.Strip(endpointsBox([]endpoint{{"API", addr}}, 0)), "API: "+addr)
}

// Instance IDs are arbitrarily long, so the address column is sized to the
// longest label rather than fixed; otherwise the shard rows step rightwards.
func TestEndpointsBox_AlignsAddressColumn(t *testing.T) {
	t.Parallel()

	eps := []endpoint{{"API", "a1"}, {"gameplay-2", "a2"}, {"meta", "a3"}}

	lines := bodyLines(endpointsBox(eps, 0))
	require.Len(t, lines, len(eps))

	for i, line := range lines {
		assert.Equal(t, strings.Index(lines[0], "a1"), strings.Index(line, eps[i].addr),
			"address column moved on %q", line)
	}
}

// fakePlatform is a platformRuntime stand-in: the platform is running or not when the start
// begins, StartPlatform succeeds or fails, and every call is recorded in order.
type fakePlatform struct {
	mu       sync.Mutex
	running  bool
	startErr error
	calls    []string
}

func (f *fakePlatform) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, call)
}

func (f *fakePlatform) IsRunning(context.Context) (bool, error) {
	f.record("IsRunning")

	return f.running, nil
}

func (f *fakePlatform) StartPlatform(context.Context, func(string)) error {
	f.record("StartPlatform")

	return f.startErr
}

func (f *fakePlatform) Stop(context.Context, func(docker.Progress)) error {
	f.record("Stop")

	return nil
}

func (f *fakePlatform) callOrder() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.calls...)
}

// bringUpWith runs bringUp on the fakes for the "demo" project, with deploy as the rest of the
// start, and returns its error.
func bringUpWith(t *testing.T, platform *fakePlatform, builder *fakeShardBuilder, deploy func() error) error {
	t.Helper()

	ctx := t.Context()

	dash := phasebox.Start(ctx, phasebox.Plain)
	defer dash.Complete()

	cfg := &service.Config{WorldToml: worldtoml.Config{Project: "demo"}}

	return bringUp(ctx, dash, platform, builder, cfg, testShardServices(), deploy)
}

// deployed fails the test if bringUp reaches the rest of the start.
func deployed(t *testing.T) func() error {
	t.Helper()

	return func() error {
		t.Error("the start went on to deploy after a failed build")

		return nil
	}
}

// A build that fails after the platform came up must not leave NATS and Postgres running: the
// start stopped what it started.
func TestBringUp_AFailedBuildStopsThePlatformItStarted(t *testing.T) {
	t.Parallel()

	buildErr := errors.New("go build: exit status 1")
	platform := &fakePlatform{}

	err := bringUpWith(t, platform, &fakeShardBuilder{buildErr: buildErr}, deployed(t))
	require.ErrorIs(t, err, buildErr)
	assert.Contains(t, err.Error(), "initial shard build")

	assert.Equal(t, []string{"IsRunning", "StartPlatform", "Stop"}, platform.callOrder())
}

// A platform another `world start` brought up is not this start's to stop.
func TestBringUp_AFailedBuildLeavesARunningPlatformAlone(t *testing.T) {
	t.Parallel()

	buildErr := errors.New("go build: exit status 1")
	platform := &fakePlatform{running: true}

	err := bringUpWith(t, platform, &fakeShardBuilder{buildErr: buildErr}, deployed(t))
	require.ErrorIs(t, err, buildErr)

	assert.Equal(t, []string{"IsRunning", "StartPlatform"}, platform.callOrder())
}

// A platform that came up in part (NATS, but not Postgres) is stopped too.
func TestBringUp_APlatformThatFailsPartwayIsStopped(t *testing.T) {
	t.Parallel()

	startErr := errors.New("timeout waiting for demo-db to become ready")
	platform := &fakePlatform{startErr: startErr}

	err := bringUpWith(t, platform, &fakeShardBuilder{}, deployed(t))
	require.ErrorIs(t, err, startErr)

	assert.Equal(t, []string{"IsRunning", "StartPlatform", "Stop"}, platform.callOrder())
}

// A failure after a good build, in the deploy, stops the platform as well.
func TestBringUp_AFailedDeployStopsThePlatformItStarted(t *testing.T) {
	t.Parallel()

	deployErr := errors.New("edge cannot listen on 127.0.0.1:8080")
	platform := &fakePlatform{}

	err := bringUpWith(t, platform, &fakeShardBuilder{}, func() error { return deployErr })
	require.ErrorIs(t, err, deployErr)

	assert.Equal(t, []string{"IsRunning", "StartPlatform", "Stop"}, platform.callOrder())
}

// A deploy that fails on a platform that was already running leaves it running too.
func TestBringUp_AFailedDeployLeavesARunningPlatformAlone(t *testing.T) {
	t.Parallel()

	deployErr := errors.New("edge cannot listen on 127.0.0.1:8080")
	platform := &fakePlatform{running: true}

	err := bringUpWith(t, platform, &fakeShardBuilder{}, func() error { return deployErr })
	require.ErrorIs(t, err, deployErr)

	assert.Equal(t, []string{"IsRunning", "StartPlatform"}, platform.callOrder())
}

// A pull that fails comes before the platform: nothing was started, and nothing is stopped.
func TestBringUp_AFailedPullStopsNothing(t *testing.T) {
	t.Parallel()

	pullErr := errors.New("network unreachable")
	platform := &fakePlatform{}
	builder := &fakeShardBuilder{imagesToPull: []string{"golang:1.27.4-bookworm"}, pullErr: pullErr}

	err := bringUpWith(t, platform, builder, deployed(t))
	require.ErrorIs(t, err, pullErr)

	assert.Equal(t, []string{"IsRunning"}, platform.callOrder())
	assert.NotContains(t, builder.callOrder(), "BuildWorldImages")
}

// A start that succeeds keeps what it started: the world is `world start`'s until it exits.
func TestBringUp_ASuccessfulStartStopsNothing(t *testing.T) {
	t.Parallel()

	platform := &fakePlatform{}
	calls := 0

	require.NoError(t, bringUpWith(t, platform, &fakeShardBuilder{}, func() error {
		calls++

		return nil
	}))

	assert.Equal(t, 1, calls, "deploy runs once")
	assert.Equal(t, []string{"IsRunning", "StartPlatform"}, platform.callOrder())
}

func TestRunLogSelectionWithEdge_CancelsPickerOnEdgeFailure(t *testing.T) {
	t.Parallel()

	edgeErr := make(chan error, 1)
	pickerStarted := make(chan struct{})
	boom := errors.New("listener closed unexpectedly")

	go func() {
		<-pickerStarted

		edgeErr <- boom
	}()

	err := runLogSelectionWithEdge(t.Context(), edgeErr, func(pickCtx context.Context) error {
		close(pickerStarted)
		<-pickCtx.Done()

		return pickCtx.Err()
	})
	require.ErrorIs(t, err, boom)
	assert.Contains(t, err.Error(), "edge proxy stopped")
	assert.NotErrorIs(t, err, context.Canceled)
}

func TestRunLogSelectionWithEdge_PreservesAlreadyReadyEdgeFailure(t *testing.T) {
	t.Parallel()

	boom := errors.New("edge exited immediately")

	for range 100 {
		edgeErr := make(chan error, 1)
		edgeErr <- boom

		err := runLogSelectionWithEdge(t.Context(), edgeErr, func(context.Context) error {
			return nil
		})
		require.ErrorIs(t, err, boom)
		assert.Contains(t, err.Error(), "edge proxy stopped")
	}
}
