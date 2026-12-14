package root

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDevReadyOutput(t *testing.T) {
	t.Parallel()

	const ready = `{"event":"ready","shard":"arena","address":"[::1]:5432","management_address":"127.0.0.1:5101","tick_rate":30}` + "\n"

	for _, debug := range []bool{false, true} {
		var game, status bytes.Buffer

		w := devOutput{stdout: &game, status: &status, debug: debug}

		for _, part := range []string{"hello\n" + ready[:4], ready[4:] + "after", " ready\n"} {
			n, err := w.Write([]byte(part))
			require.NoError(t, err)
			require.Len(t, part, n)
		}

		require.Equal(t, "hello\nafter ready\n", game.String())
		require.Contains(t, status.String(), "arena  http://[::1]:5432  (30 ticks/s)")

		if debug {
			require.Contains(t, status.String(), "world debug inspect --url http://127.0.0.1:5101")
		} else {
			require.NotContains(t, status.String(), "world debug")
		}
	}
}

func TestWatchFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(file string) {
		t.Helper()

		path := filepath.Join(dir, file)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, nil, 0o600))
	}

	inputs := []string{"world.toml", "go.mod", "go.sum", "server/main.go", "server/game/world.lock", "common/types.go"}
	for _, file := range inputs {
		write(file)
	}

	before, err := watchFiles(dir)
	require.NoError(t, err)
	require.Len(t, before.game, len(inputs))

	for _, file := range []string{
		".git/main.go", "vendor/io/io.go", "node_modules/go/main.go", "client/game.go", "journal/data.go",
		"server/game/wire.gen.go", "server/game/game.proto", "server/game/types_test.go", "server/.types.go",
	} {
		write(file)
	}

	ignored, err := watchFiles(dir)
	require.NoError(t, err)
	require.True(t, before.same(ignored, false))
	require.False(t, before.same(ignored, true))
	require.Len(t, ignored.tests, 1)

	write("server/new/spawn.go")
	require.NoError(t, os.Remove(filepath.Join(dir, "server/main.go")))
	after, err := watchFiles(dir)
	require.NoError(t, err)
	require.Contains(t, after.game, filepath.Join(dir, "server/new/spawn.go"))
	require.NotContains(t, after.game, filepath.Join(dir, "server/main.go"))

	_, err = watchFiles(filepath.Join(dir, "missing"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
