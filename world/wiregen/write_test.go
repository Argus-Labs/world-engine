package wiregen_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world/wiregen"
)

func TestWritePreparesAllOutputsBeforeReplacingAny(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lock := filepath.Join(dir, "world.lock")
	client := filepath.Join(dir, "client")

	require.NoError(t, os.WriteFile(lock, []byte("old lock"), 0o600))
	require.NoError(t, os.WriteFile(client, []byte("not a directory"), 0o600))

	out := &wiregen.Result{Files: []wiregen.File{
		{Path: lock, Content: []byte("new lock"), Stale: true},
		{Path: filepath.Join(client, "generated", "game.gen.ts"), Content: []byte("bindings"), Stale: true},
	}}
	require.ErrorIs(t, out.Write(), wiregen.ErrSource)

	data, err := os.ReadFile(lock)
	require.NoError(t, err)
	require.Equal(t, "old lock", string(data))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2, "failed generation left temporary files")

	require.NoError(t, os.Remove(client))
	require.NoError(t, out.Write())
	require.Empty(t, out.Stale())

	for _, input := range out.Files {
		got, err := os.ReadFile(input.Path)
		require.NoError(t, err)
		assert.Equal(t, input.Content, got)
	}

	info, err := os.Stat(lock)
	require.NoError(t, err)

	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	// The same completed result should not replace any files on a retry.
	require.NoError(t, out.Write())

	after, err := os.Stat(lock)
	require.NoError(t, err)
	assert.True(t, os.SameFile(info, after))
}

func TestWriteReplacesCompleteFilesAndKeepsSymlinks(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symlinks require special privileges on Windows")
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "client.gen.ts")
	link := filepath.Join(dir, "game.gen.ts")

	require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))
	require.NoError(t, os.Symlink("client.gen.ts", link))
	alias := wiregen.Files{
		{Path: link, Content: []byte("collision"), Stale: true},
		{Path: target, Content: []byte("old")},
	}
	require.ErrorIs(t, alias.Write(), wiregen.ErrSource)

	previous, err := os.Open(target)
	require.NoError(t, err)

	defer previous.Close()

	out := &wiregen.Result{Files: []wiregen.File{{Path: link, Content: []byte("new"), Stale: true}}}
	require.NoError(t, out.Write())

	path, err := os.Readlink(link)
	require.NoError(t, err)
	assert.Equal(t, "client.gen.ts", path)

	got, err := os.ReadFile(link)
	require.NoError(t, err)
	assert.Equal(t, "new", string(got))

	// A concurrent reader that already opened the file must have the old
	// version consistently, even after the replacement has become visible.
	original := make([]byte, 3)
	_, err = previous.ReadAt(original, 0)
	require.NoError(t, err)
	assert.Equal(t, "old", string(original))
}
