package modfile_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/pkg/modfile"
)

func TestFindModuleRoot(t *testing.T) {
	t.Parallel()

	t.Run("finds go.mod in current directory", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/project"), 0o600))

		root, ok := modfile.FindModuleRoot(dir)
		require.True(t, ok, "expected to find go.mod root")
		assert.Equal(t, dir, root)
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

		foundRoot, ok := modfile.FindModuleRoot(nestedDir)
		require.True(t, ok, "expected to find go.mod root from nested directory")
		assert.Equal(t, projectDir, foundRoot)
	})

	t.Run("returns false when no go.mod exists", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()

		gotRoot, ok := modfile.FindModuleRoot(dir)
		assert.False(t, ok)
		assert.Empty(t, gotRoot)
	})
}
