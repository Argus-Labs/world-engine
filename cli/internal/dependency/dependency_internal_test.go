package dependency

import (
	"context"
	"os/exec"
	"testing"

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
