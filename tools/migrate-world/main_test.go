package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMigrateOnlyWorldImports(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	const (
		suffix = "s\"\n)\nconst doc = \"" + oldPath + "\"\n"
		src    = "package game\nimport (\n w \"" + oldPath + "\"\n `" + oldPath + "/session`\n \"" + oldPath + suffix
		want   = "package game\nimport (\n w \"" + newPath + "\"\n \"" + newPath + "/session\"\n \"" + oldPath + suffix
	)

	main := filepath.Join(dir, "game.go")
	vendor := filepath.Join(dir, "vendor", "lib.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(vendor), 0o750))

	for _, file := range []string{main, vendor} {
		require.NoError(t, os.WriteFile(file, []byte(src), 0o600))
	}

	for range 2 {
		require.NoError(t, migrate(dir))
	}

	for path, expected := range map[string]string{main: want, vendor: src} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, expected, string(got))
	}
}
