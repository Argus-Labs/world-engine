package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	worldToolDirective = "\ntool github.com/argus-labs/world-engine/cli/cmd/world\n"
	gameModOld         = "module ex/game\n\ngo 1.24\n\nrequire github.com/argus-labs/world-engine v0.17.0\n" +
		worldToolDirective
	gameModThis = "module ex/game\n\ngo 1.24\n\nrequire github.com/argus-labs/world-engine v0.18.0\n" +
		worldToolDirective
)

// goEnv returns the environment for the go command with GOWORK set to gowork. An empty gowork makes the
// go command look for go.work upward from the module, ignoring any GOWORK in the test's own environment.
func goEnv(gowork string) []string {
	return append(os.Environ(), "GOWORK="+gowork)
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()

	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
}

func TestProjectPinsOtherCLI(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		goMod string // "" writes no go.mod
		want  bool
	}{
		{"outside a module", "", false},
		{"project without the tool", "module ex/game\n\nrequire github.com/argus-labs/world-engine v0.17.0\n", false},
		{"project pins this release", gameModThis, false},
		{"project pins another release", gameModOld, true},
		{
			"project replaces world-engine",
			gameModThis + "\nreplace github.com/argus-labs/world-engine => ../world-engine\n",
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if tt.goMod != "" {
				writeFiles(t, dir, map[string]string{"go.mod": tt.goMod})
			}

			sub := filepath.Join(dir, "shards", "game")
			require.NoError(t, os.MkdirAll(sub, 0o755))

			assert.Equal(t, tt.want, projectPinsOtherCLI(sub, "v0.18.0", goEnv("")))
		})
	}
}

// TestProjectPinsOtherCLIWorkspace covers a project inside a go.work workspace, where the go command (and
// so `go tool world`) uses the workspace's world-engine rather than the one go.mod requires.
func TestProjectPinsOtherCLIWorkspace(t *testing.T) {
	t.Parallel()

	const engineMod = "module github.com/argus-labs/world-engine\n\ngo 1.24\n"

	tests := []struct {
		name   string
		files  map[string]string // relative to the workspace root; the project is always game/
		gowork string            // "" finds go.work upward; "off" disables it; else a path under the root
		want   bool
	}{
		{
			name: "go.work replaces world-engine",
			files: map[string]string{
				"game/go.mod":   gameModThis,
				"engine/go.mod": engineMod,
				"go.work": "go 1.24\n\nuse ./game\n\n" +
					"replace github.com/argus-labs/world-engine => ./engine\n",
			},
			want: true,
		},
		{
			name: "GOWORK=off ignores the go.work replacement",
			files: map[string]string{
				"game/go.mod":   gameModThis,
				"engine/go.mod": engineMod,
				"go.work": "go 1.24\n\nuse ./game\n\n" +
					"replace github.com/argus-labs/world-engine => ./engine\n",
			},
			gowork: "off",
			want:   false,
		},
		{
			name: "GOWORK names a go.work that replaces world-engine",
			files: map[string]string{
				"game/go.mod":   gameModThis,
				"engine/go.mod": engineMod,
				"work/dev.work": "go 1.24\n\nuse ../game\n\n" +
					"replace github.com/argus-labs/world-engine => ../engine\n",
			},
			gowork: "work/dev.work",
			want:   true,
		},
		{
			name: "go.work uses a local world-engine",
			files: map[string]string{
				"game/go.mod":   gameModThis,
				"engine/go.mod": engineMod,
				"go.work":       "go 1.24\n\nuse (\n\t./game\n\t./engine\n)\n",
			},
			want: true,
		},
		{
			name: "another workspace module replaces world-engine",
			files: map[string]string{
				"game/go.mod": gameModThis,
				"lib/go.mod": "module ex/lib\n\ngo 1.24\n\n" +
					"replace github.com/argus-labs/world-engine => ../engine\n",
				"engine/go.mod": engineMod,
				"go.work":       "go 1.24\n\nuse (\n\t./game\n\t./lib\n)\n",
			},
			want: true,
		},
		{
			name: "another workspace module requires a newer world-engine",
			files: map[string]string{
				"game/go.mod": gameModThis,
				"lib/go.mod":  "module ex/lib\n\ngo 1.24\n\nrequire github.com/argus-labs/world-engine v0.19.0\n",
				"go.work":     "go 1.24\n\nuse (\n\t./game\n\t./lib\n)\n",
			},
			want: true,
		},
		{
			name: "workspace selects this release",
			files: map[string]string{
				"game/go.mod": gameModThis,
				"lib/go.mod":  "module ex/lib\n\ngo 1.24\n\nrequire github.com/argus-labs/world-engine v0.17.0\n",
				"go.work":     "go 1.24\n\nuse (\n\t./game\n\t./lib\n)\n",
			},
			want: false,
		},
		{
			name: "workspace without the project falls back to go.mod",
			files: map[string]string{
				"game/go.mod":   gameModThis,
				"engine/go.mod": engineMod,
				"go.work":       "go 1.24\n\nuse ./engine\n",
			},
			want: false,
		},
		{
			name: "workspace keeps go.mod's own pin",
			files: map[string]string{
				"game/go.mod": gameModOld,
				"go.work":     "go 1.24\n\nuse ./game\n",
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			writeFiles(t, root, tt.files)

			gowork := tt.gowork
			if gowork != "" && gowork != "off" {
				gowork = filepath.Join(root, filepath.FromSlash(gowork))
			}

			assert.Equal(t, tt.want, projectPinsOtherCLI(filepath.Join(root, "game"), "v0.18.0", goEnv(gowork)))
		})
	}
}
