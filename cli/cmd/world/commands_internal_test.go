//go:build !windows

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

func TestNonInteractiveCLI(t *testing.T) {
	t.Parallel()
	p := &devProject{dir: t.TempDir(), env: devLoopEnv()}
	out, status := p.world(t)
	require.Zero(t, status)
	assert.Contains(t, out, "world setup my-game")
	assert.Contains(t, out, "world dev --watch")

	for _, name := range []string{"inspect", "send", "state", "pause", "step", "resume", "reset"} {
		assert.Contains(t, out, "\n  "+name+" ")
	}

	assert.NotContains(t, out, "debug (db)")
	assert.NotContains(t, out, "World CLI Env")
	assert.NotContains(t, out, "mcp")

	helpOut := out

	for _, removed := range []string{"mcp", "replay", "schedule", "vet"} {
		assert.NotContains(t, helpOut, "\n  "+removed+" ")
		out, status = p.world(t, removed)
		require.Equal(t, 2, status, removed)
		assert.Empty(t, out, removed)
	}

	out, status = p.world(t, "docs")
	require.Zero(t, status)
	assert.Equal(t, "https://world.dev\n", out)
	out, status = p.world(t, "setup", "invalid-client", "--client", "unknown", "--json")
	assert.Equal(t, 2, status)
	assert.Empty(t, out)
	assert.NoDirExists(t, filepath.Join(p.dir, "invalid-client"))
	out, status = p.world(t, "setup", "--json")
	assert.Equal(t, 2, status)
	assert.Empty(t, out)
	out, status = p.world(t, "debug", "step", "--ticks", "0", "--local", "--json")
	assert.NotZero(t, status)
	assert.Empty(t, out)
}

func TestLiveHelpShowsTargetScope(t *testing.T) {
	t.Parallel()
	p := &devProject{dir: t.TempDir(), env: devLoopEnv()}

	send, status := p.world(t, "send", "--help")
	require.Zero(t, status)
	assert.Contains(t, send, "only Docker instance")
	assert.Contains(t, send, "--player")
	assert.NotContains(t, send, "--local")

	step, status := p.world(t, "step", "--help")
	require.Zero(t, status)
	assert.Contains(t, step, "[<count>]")
	assert.Contains(t, step, "every Docker instance")
	assert.NotContains(t, step, "--ticks")
}

func TestLocalCommandErrors(t *testing.T) {
	t.Parallel()

	// Close the temporary listener before calling the CLI.
	server := httptest.NewServer(http.NotFoundHandler())
	address := server.Listener.Addr().String()
	server.Close()

	p := &devProject{dir: t.TempDir(), env: append(devLoopEnv(), "WORLD_MANAGEMENT_LISTEN="+address)}
	out, status := p.world(t, "step", "--json")
	require.Equal(t, 1, status)

	var report []struct {
		OK      bool
		Message string
	}
	decodeOnly(t, out, &report)
	require.Len(t, report, 1)
	assert.False(t, report[0].OK)
	assert.Contains(t, report[0].Message, "world dev")
	assert.Contains(t, report[0].Message, "--instance")

	// The CLI must not guess a player endpoint for a custom management URL.
	out, status = p.world(t, "send", "Collect", "--url", server.URL, "--json")
	assert.Equal(t, 2, status)
	assert.Empty(t, out)
}

func TestDoctorReportsMissingDependencies(t *testing.T) {
	t.Parallel()
	p := &devProject{dir: t.TempDir(), env: append(devLoopEnv(), "PATH=")}
	out, status := p.world(t, "doctor", "--json", "--verbose")
	require.Equal(t, 1, status)

	var checks []struct {
		Name string
		OK   bool
		Hint string
	}
	decodeOnly(t, out, &checks)
	require.Len(t, checks, 2)

	for _, check := range checks {
		assert.False(t, check.OK)
		assert.NotEmpty(t, check.Hint)
	}
}

func TestSetupLeavesExistingDirectoriesAndCleansUpOnTidyFailure(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(shardtest.RepoRoot(t))
	require.NoError(t, err)
	p := &devProject{dir: t.TempDir(), env: append(devLoopEnv(), "PATH=")}
	existing := filepath.Join(p.dir, "existing")
	require.NoError(t, os.Mkdir(existing, 0o700))

	for _, name := range []string{"existing", "BadName", "retryable"} {
		out, status := p.world(t, "setup", name, "--template-dir", root, "--json")
		require.NotZero(t, status)
		assert.Empty(t, out)
	}

	assert.DirExists(t, existing)
	assert.NoDirExists(t, filepath.Join(p.dir, "retryable"))
	assert.NoDirExists(t, filepath.Join(p.dir, "BadName"))
}

// A snapshot must issue a finite logs request even when the platform has stopped.
// Keep PATH empty to catch any dependence on the Docker or Git executables.
func TestLogsFollowOnlyOnRequest(t *testing.T) {
	t.Parallel()

	for name, follow := range map[string]bool{"follow": true, "snapshot": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/_ping" {
					w.Header().Set("Api-Version", "1.48")
					return
				}

				assert.True(t, strings.HasSuffix(r.URL.Path, "/containers/arena-game-shard/logs"), r.URL.Path)
				assert.Equal(t, "2", r.URL.Query().Get("tail"))
				value := r.URL.Query().Get("follow")
				assert.Equal(t, follow, value == "1" || value == "true")
				// A single Docker stdout frame.
				_, _ = w.Write([]byte("\x01\x00\x00\x00\x00\x00\x00\x03ok\n"))
			}))
			defer server.Close()

			p := &devProject{
				dir: t.TempDir(),
				env: append(
					devLoopEnv(),
					"PATH=",
					"DOCKER_TLS_VERIFY=",
					"DOCKER_CERT_PATH=",
					"DOCKER_API_VERSION=1.48",
					"DOCKER_HOST=tcp://"+server.Listener.Addr().String(),
				),
			}

			const config = "organization='org'\nproject='arena'\n[[shards]]\nid='game'\n"
			require.NoError(t, os.WriteFile(filepath.Join(p.dir, "world.toml"), []byte(config), 0o600))

			args := []string{"logs", "game", "--tail", "2", "--json"}
			if follow {
				args = append(args, "--follow")
			}

			out, status := p.world(t, args...)
			require.Zero(t, status, out)
			assert.JSONEq(t, `{"instance":"game","line":"ok","time":""}`, out)
		})
	}
}

// A hand-written entry point can parse its own flags. Plain world dev must
// preserve its arguments and output, even when the game prints JSON.
func TestDevPreservesCustomMain(t *testing.T) {
	t.Parallel()

	p := &devProject{dir: t.TempDir(), env: devLoopEnv()}
	for name, content := range map[string]string{
		"go.mod":     "module custom\n",
		"world.toml": "organization='studio'\nproject='custom'\n[[shards]]\nid='game'\npath='.'\n",
		"main.go": `package main

import (
	"flag"
	"fmt"
)

func main() {
	flag.Parse()
	fmt.Println("{\"event\":\"ready\",\"address\":\"my-game\"}")
	fmt.Print("playing")
}
`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(p.dir, name), []byte(content), 0o600))
	}

	out, status := p.world(t, "dev", "--ephemeral")
	require.Zero(t, status)
	require.Equal( //nolint:testifylint // mixed JSON line + plain text output is not valid JSON
		t,
		"{\"event\":\"ready\",\"address\":\"my-game\"}\nplaying",
		out,
	)
}
