package worldtoml_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

func TestProjectDir(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	root := filepath.Join(repo, "game")
	sub := filepath.Join(root, "server", "match")
	require.NoError(t, os.MkdirAll(sub, 0o700))

	touch := func(dir, name string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}

	assertDir := func(want string) {
		t.Helper()

		got, err := worldtoml.ProjectDir(sub)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	touch(repo, "world.toml")
	assertDir(repo)

	for _, marker := range []string{"go.mod", "go.work", ".git"} {
		touch(root, marker)
		assertDir(sub)
		require.NoError(t, os.Remove(filepath.Join(root, marker)))
	}

	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o700))
	touch(root, "world.toml")
	assertDir(root)
	touch(sub, "world.toml")
	assertDir(sub)

	_, err := worldtoml.ProjectDir(filepath.Join(sub, "missing"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
