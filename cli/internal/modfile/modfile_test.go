package modfile_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/modfile"
)

// goEnv returns the environment for the go command with GOWORK set to gowork, so the test's own GOWORK
// does not leak in. An empty gowork makes the go command look for go.work upward.
func goEnv(gowork string) []string {
	return append(os.Environ(), "GOWORK="+gowork)
}

func TestFindModule(t *testing.T) {
	t.Parallel()

	t.Run("finds go.mod in current directory", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/project"), 0o600))

		mod, ok := modfile.FindModule(dir, goEnv(""))
		require.True(t, ok, "expected to find go.mod root")
		assert.Equal(t, modfile.Module{Root: dir}, mod)
	})

	t.Run("finds go.mod in parent directory", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		projectDir := filepath.Join(root, "project")
		nestedDir := filepath.Join(projectDir, "subdir", "nested")
		require.NoError(t, os.MkdirAll(nestedDir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(projectDir, "go.mod"),
			[]byte("module example.com/project"),
			0o600,
		))

		mod, ok := modfile.FindModule(nestedDir, goEnv(""))
		require.True(t, ok, "expected to find go.mod root from nested directory")
		assert.Equal(t, projectDir, mod.Root)
	})

	t.Run("returns false when no go.mod exists", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()

		mod, ok := modfile.FindModule(dir, goEnv(""))
		assert.False(t, ok)
		assert.Empty(t, mod)
	})

	t.Run("finds go.work upward unless GOWORK is off", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		projectDir := filepath.Join(root, "project")
		require.NoError(t, os.MkdirAll(projectDir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(projectDir, "go.mod"),
			[]byte("module example.com/project\n\ngo 1.24\n"),
			0o600,
		))
		work := filepath.Join(root, "go.work")
		require.NoError(t, os.WriteFile(work, []byte("go 1.24\n\nuse ./project\n"), 0o600))

		mod, ok := modfile.FindModule(projectDir, goEnv(""))
		require.True(t, ok)
		assert.Equal(t, modfile.Module{Root: projectDir, WorkFile: work}, mod)

		mod, ok = modfile.FindModule(projectDir, goEnv("off"))
		require.True(t, ok)
		assert.Equal(t, modfile.Module{Root: projectDir}, mod)
	})
}
