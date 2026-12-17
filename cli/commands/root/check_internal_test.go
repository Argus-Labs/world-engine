package root

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Not parallel: captures [os.Stderr] and [os.Stdout] while driving CheckCmd.Run.
// Verifies unknown keys in world.toml warn at most once across check steps
// (even though both gen and build load world.toml).
func TestCheckCmd_WarnsUnknownKeysOnce(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("module example.com/checkwarn\n\ngo 1.24\n"),
		0o600,
	))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "world.toml"), []byte(`
organization = "argus"
project = "checkwarn"
extra_unknown = "ignored"

[[shards]]
id = "game"
path = "server"
`), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "server"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "server", "main.go"),
		[]byte("package main\n\nfunc main() {}\n"),
		0o600,
	))

	origStderr := os.Stderr
	errR, errW, err := os.Pipe()
	require.NoError(t, err)

	origStdout := os.Stdout
	outR, outW, err := os.Pipe()
	require.NoError(t, err)

	var (
		stderrBytes []byte
		readErr     error
		wg          sync.WaitGroup
	)

	wg.Go(func() {
		stderrBytes, readErr = io.ReadAll(errR)
		_ = errR.Close()
	})
	wg.Go(func() {
		_, _ = io.ReadAll(outR)
		_ = outR.Close()
	})

	os.Stderr = errW //nolint:reassign // capturing stderr in test
	os.Stdout = outW //nolint:reassign // capturing stdout in test

	cmd := &CheckCmd{Dir: dir}
	_ = cmd.Run(t.Context())
	// Also exercise checkBuild directly to prove a second load emits nothing more.
	_, buildErr := cmd.checkBuild(t.Context())

	_ = errW.Close()
	_ = outW.Close()
	os.Stderr = origStderr //nolint:reassign // restore stderr
	os.Stdout = origStdout //nolint:reassign // restore stdout

	wg.Wait()
	require.NoError(t, readErr)
	require.NoError(t, buildErr)
	assert.Equal(t, 1, strings.Count(string(stderrBytes), "warning: world.toml ignored unknown keys: extra_unknown"),
		"stderr was: %q", string(stderrBytes))
}
