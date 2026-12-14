//go:build integration && !windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/shardtest"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// Exercise setup including go mod tidy, which needs dependencies for all build
// tags and platforms beyond the offline module graph used by the unit tests.
func TestSetupClientBindings(t *testing.T) {
	root, err := filepath.Abs(shardtest.RepoRoot(t))
	require.NoError(t, err)

	for _, tc := range []struct {
		template string
		args     []string
		files    []string
	}{
		{"basic", nil, nil},
		{"bare", []string{"--client", "typescript"}, []string{"typescript/generated/game.gen.ts"}},
		{"demo", []string{"--client", "csharp,typescript"}, []string{
			"typescript/generated/chat.gen.ts", "typescript/generated/game.gen.ts",
			"csharp/generated/Chat.g.cs", "csharp/generated/Game.g.cs",
		}},
	} {
		t.Run(tc.template, func(t *testing.T) {
			p := &devProject{dir: t.TempDir(), env: devLoopEnv()}
			p.env = p.envWith("GOPROXY="+os.Getenv("GOPROXY"), "GOSUMDB="+os.Getenv("GOSUMDB"))

			args := []string{"setup", "my-game", "-t", tc.template, "--template-dir", root, "--json"}
			out, status := p.world(t, append(args, tc.args...)...)
			require.Zero(t, status, out)

			var report struct{ Clients worldtoml.Clients }
			decodeOnly(t, out, &report)

			p.dir = filepath.Join(p.dir, "my-game")
			cfg, err := worldtoml.LoadDir(p.dir)
			require.NoError(t, err)
			require.Equal(t, report.Clients, cfg.Clients)

			if tc.files == nil {
				require.NoDirExists(t, filepath.Join(p.dir, "client"))
				require.NotContains(t, out, "clients")
			}

			for _, file := range tc.files {
				require.Contains(t, readFile(t, filepath.Join(p.dir, "client", file)), "organization/my-game")
			}

			out, status = p.world(t, "gen", "--check")
			require.Zero(t, status, out)
		})
	}
}
