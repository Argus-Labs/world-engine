package dependency

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func cmdFactory(name string) CmdFactory {
	return func(ctx context.Context) *exec.Cmd { return exec.CommandContext(ctx, name) }
}

func TestCheck(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()

		dep := Dependency{Name: "true-cmd", CmdFactory: cmdFactory("true")}
		require.NoError(t, dep.Check(t.Context()))
		// Same Dependency must be reusable across multiple checks.
		require.NoError(t, dep.Check(t.Context()))
	})

	t.Run("failure", func(t *testing.T) {
		t.Parallel()

		dep := Dependency{Name: "false-cmd", CmdFactory: cmdFactory("false")}
		err := dep.Check(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), `dependency check for "false-cmd" failed`)
		require.Error(t, dep.Check(t.Context()))
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		dep := Dependency{Name: "true-cmd", CmdFactory: cmdFactory("true")}
		require.ErrorIs(t, dep.Check(ctx), context.Canceled)
	})

	t.Run("returns DeadlineExceeded on internal check timeout", func(t *testing.T) {
		t.Parallel()

		dep := Dependency{
			Name: "slow-cmd",
			CmdFactory: func(ctx context.Context) *exec.Cmd {
				return exec.CommandContext(ctx, "sleep", "10")
			},
		}

		err := dep.checkWithTimeout(t.Context(), 50*time.Millisecond)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Contains(t, err.Error(), `dependency check for "slow-cmd" timed out`)
	})
}

func TestCheckMultiple(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		deps    []Dependency
		wantErr bool
	}{
		{
			name: "all success",
			deps: []Dependency{
				{Name: "ok1", CmdFactory: cmdFactory("true")},
				{Name: "ok2", CmdFactory: cmdFactory("true")},
			},
		},
		{
			name: "mixed results",
			deps: []Dependency{
				{Name: "ok", CmdFactory: cmdFactory("true")},
				{Name: "fail", CmdFactory: cmdFactory("false")},
			},
			wantErr: true,
		},
		{
			name:    "empty",
			deps:    nil,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := Check(t.Context(), tt.deps...)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCheckAll(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		deps          []Dependency
		wantErr       bool
		wantInstalled []bool
	}{
		{
			name: "all installed",
			deps: []Dependency{
				{Name: "ok1", CmdFactory: cmdFactory("true")},
				{Name: "ok2", CmdFactory: cmdFactory("true")},
			},
			wantInstalled: []bool{true, true},
		},
		{
			name: "some missing",
			deps: []Dependency{
				{Name: "installed", CmdFactory: cmdFactory("true")},
				{Name: "missing", CmdFactory: cmdFactory("false")},
			},
			wantErr:       true,
			wantInstalled: []bool{true, false},
		},
		{
			name:          "empty",
			deps:          nil,
			wantInstalled: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			statuses, err := CheckAll(t.Context(), tt.deps...)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.Len(t, statuses, len(tt.wantInstalled))

			for i, want := range tt.wantInstalled {
				assert.Equal(t, want, statuses[i].Installed, "status[%d].Installed", i)
			}
		})
	}
}

func TestCheckAll_StopsOnContextCancellation(t *testing.T) {
	t.Parallel()

	t.Run("pre-canceled", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		called := 0
		deps := []Dependency{
			{
				Name: "first",
				CmdFactory: func(c context.Context) *exec.Cmd {
					called++
					return exec.CommandContext(c, "true")
				},
			},
			{
				Name: "second",
				CmdFactory: func(c context.Context) *exec.Cmd {
					called++
					return exec.CommandContext(c, "true")
				},
			},
		}

		statuses, err := CheckAll(ctx, deps...)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, statuses)
		assert.Zero(t, called)
	})

	t.Run("canceled mid-check stops remaining checks and surfaces cancellation", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		thirdCalled := false
		deps := []Dependency{
			{Name: "missing", CmdFactory: cmdFactory("false")},
			{
				Name: "interrupted",
				CmdFactory: func(c context.Context) *exec.Cmd {
					cancel()
					return exec.CommandContext(c, "sleep", "10")
				},
			},
			{
				Name: "never-run",
				CmdFactory: func(c context.Context) *exec.Cmd {
					thirdCalled = true
					return exec.CommandContext(c, "true")
				},
			},
		}

		statuses, err := CheckAll(ctx, deps...)
		require.ErrorIs(t, err, context.Canceled)
		require.Len(t, statuses, 1)
		assert.Equal(t, "missing", statuses[0].Name)
		assert.False(t, statuses[0].Installed)
		assert.False(t, thirdCalled)
	})
}

func TestCheck_CanceledMidRunSurfacesCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	thirdCalled := false
	deps := []Dependency{
		{Name: "missing", CmdFactory: cmdFactory("false")},
		{
			Name: "interrupted",
			CmdFactory: func(c context.Context) *exec.Cmd {
				cancel()
				return exec.CommandContext(c, "sleep", "10")
			},
		},
		{
			Name: "never-run",
			CmdFactory: func(c context.Context) *exec.Cmd {
				thirdCalled = true
				return exec.CommandContext(c, "true")
			},
		},
	}

	err := Check(ctx, deps...)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, thirdCalled)
}

func TestGoDependencySetsGOTOOLCHAINLocal(t *testing.T) {
	t.Setenv("GOTOOLCHAIN", "auto")

	cmd := Go.CmdFactory(t.Context())
	last := ""

	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "GOTOOLCHAIN=") {
			last = kv
		}
	}

	assert.Equal(t, "GOTOOLCHAIN=local", last)
}

func TestCheckAll_TimedOutStatusReportsTimeoutHint(t *testing.T) {
	t.Parallel()

	dep := Dependency{
		Name:    "Go",
		Help:    "Go is required... install Go",
		Timeout: 50 * time.Millisecond,
		CmdFactory: func(ctx context.Context) *exec.Cmd {
			return exec.CommandContext(ctx, "sleep", "10")
		},
	}

	statuses, err := CheckAll(t.Context(), dep)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, statuses, 1)
	assert.False(t, statuses[0].Installed)
	assert.True(t, statuses[0].TimedOut())
	assert.Contains(t, statuses[0].Hint(), "timed out")
	assert.NotContains(t, statuses[0].Hint(), "install Go")
}

func TestCheck_RespectsParentContextCancellationBeforeInternalTimeout(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	dep := Dependency{
		Name:    "slow-cmd",
		Timeout: 10 * time.Second,
		CmdFactory: func(c context.Context) *exec.Cmd {
			return exec.CommandContext(c, "sleep", "10")
		},
	}

	start := time.Now()
	err := dep.Check(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second, "must derive from parent ctx, not wait internal timeout")
}
