package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
)

type cliScore struct{ Points int32 }

type cliAdd struct{ Delta int32 }

type cliGame struct {
	Scores world.SyncMap[world.ID, cliScore]
	Add    world.Command[cliAdd]
}

func newCLIGame(reg *world.Registry) *cliGame {
	return &cliGame{
		Scores: world.NewSyncMap[world.ID, cliScore](reg, "game.Score"),
		Add:    world.NewCommand[cliAdd](reg, "game.Add"),
	}
}

func (g *cliGame) Update(ctx *world.Context) {
	for cmd := range g.Add.All(ctx) {
		g.Scores.Set(ctx.NextID(), cliScore{Points: cmd.Body.Delta})
	}
}

func TestCLIGenAndDebugAgainstLiveServer(t *testing.T) {
	t.Parallel()

	srv, err := server.New(
		world.MakeFactory(newCLIGame),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
		server.WithTickRate(50),
		server.WithDevMode(true),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- srv.Serve(ctx) }()

	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	require.Eventually(t, func() bool {
		resp, reqErr := http.Get("http://" + srv.Addr() + "/readyz")
		if reqErr != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond)

	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "schema.json")
	tsPath := filepath.Join(dir, "game.gen.ts")
	csPath := filepath.Join(dir, "Game.g.cs")

	var out, errOut bytes.Buffer

	// world gen from live /schema endpoint.
	require.NoError(t, run(t.Context(), []string{
		"gen",
		"--from", "http://" + srv.AdminAddr() + "/schema",
		"--schema", schemaPath,
		"--ts", tsPath,
		"--cs", csPath,
	}, &out, &errOut))

	// --check passes cleanly immediately afterward.
	out.Reset()
	require.NoError(t, run(t.Context(), []string{
		"gen",
		"--from", schemaPath,
		"--schema", schemaPath,
		"--ts", tsPath,
		"--cs", csPath,
		"--check",
	}, &out, &errOut))
	assert.Contains(t, out.String(), "ok (rev 1")

	// world debug command + state + info + metrics.
	out.Reset()
	require.NoError(t, run(t.Context(), []string{
		"debug", "--admin-addr", srv.AdminAddr(), "command", "game.Add", `{"Delta":7}`,
	}, &out, &errOut))
	assert.Contains(t, out.String(), `"ok": true`)

	out.Reset()
	require.NoError(t, run(t.Context(), []string{
		"debug", "--admin-addr", srv.AdminAddr(), "state",
	}, &out, &errOut))
	assert.Contains(t, out.String(), `"Points": 7`)

	out.Reset()
	require.NoError(t, run(t.Context(), []string{
		"debug", "--admin-addr", srv.AdminAddr(), "info",
	}, &out, &errOut))
	assert.Contains(t, out.String(), srv.SchemaHash())

	out.Reset()
	require.NoError(t, run(t.Context(), []string{
		"debug", "--admin-addr", srv.AdminAddr(), "metrics",
	}, &out, &errOut))
	assert.Contains(t, out.String(), "world_ticks_total")
}

func TestScanGoFilesChangeDetection(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	goFile := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(goFile, []byte("package main\n"), 0o600))

	s1 := scanGoFiles(dir)
	assert.Len(t, s1, 1)
	assert.True(t, snapshotsEqual(s1, scanGoFiles(dir)))

	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(goFile, future, future))
	assert.False(t, snapshotsEqual(s1, scanGoFiles(dir)))
}
