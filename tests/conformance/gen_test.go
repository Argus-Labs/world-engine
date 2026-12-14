package conformance_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sample is one shard whose generated client code is checked in.
type sample struct {
	name       string
	packages   []string
	namespace  string
	typescript string
	// file is the checked-in C# file, relative to this directory.
	file string
}

const samplesDir = "csharp/WorldEngine.World.Samples"

func samples() []sample {
	return []sample{
		{
			name:       "shatter",
			packages:   []string{"./shatter/combat"},
			typescript: "typescript/generated/shatter",
			file:       samplesDir + "/ShatterMark/Combat.g.cs",
		},
		{
			name:       "shapes",
			packages:   []string{"./shapes", "./shapes/depot"},
			typescript: "typescript/generated/shapes",
			file:       samplesDir + "/Shapes/Shapes.g.cs",
		},
		{
			name:       "synthetic",
			packages:   []string{"../fixtures/combat"},
			namespace:  "Synthetic.Combat",
			typescript: "typescript/generated/synthetic",
			file:       samplesDir + "/Synthetic/Combat.g.cs",
		},
	}
}

func (s sample) generate(ctx context.Context, csharp string, check bool) error {
	args := []string{"run", "../../cli/cmd/world", "gen", "--csharp", csharp}
	if check {
		args = append(args, "--check")
	}

	args = append(args, "--typescript", s.typescript)

	if s.namespace != "" {
		args = append(args, "--csharp-namespace", s.namespace)
	}

	out, err := exec.CommandContext(ctx, "go", append(args, s.packages...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("world gen: %w: %s", err, out)
	}

	return nil
}

// TestGenCheckCoversTheClientCode: `world gen --check --csharp` passes on every sample shard as
// it is checked in: the lock, the Go codecs, the .proto file and the C# file.
func TestGenCheckCoversTheClientCode(t *testing.T) {
	t.Parallel()

	for _, s := range samples() {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()

			// The directory and the file name the same output.
			require.NoError(t, s.generate(t.Context(), filepath.Dir(s.file), true))
			require.NoError(t, s.generate(t.Context(), s.file, true))
		})
	}
}

// TestGenCheckFailsOnClientCodeDrift: the check fails when the C# file was edited by hand and
// when it is missing, and writes nothing; without --check the command writes the file the check
// wants, into a directory it makes.
func TestGenCheckFailsOnClientCodeDrift(t *testing.T) {
	t.Parallel()

	s := samples()[0]
	checkedIn, err := os.ReadFile(s.file)
	require.NoError(t, err)

	dir := filepath.Join(t.TempDir(), "not", "there", "yet")
	file := filepath.Join(dir, filepath.Base(s.file))
	s.typescript = filepath.Join(dir, "typescript")

	// Missing.
	require.ErrorContains(t, s.generate(t.Context(), dir, true), "out of date")
	require.NoDirExists(t, dir)

	// Written by the generator, deterministically: the same bytes as the checked-in file.
	require.NoError(t, s.generate(t.Context(), dir, false))

	written, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, string(checkedIn), string(written))
	require.NoError(t, s.generate(t.Context(), dir, true))

	// Removing only the browser binding is drift too.
	ts := filepath.Join(s.typescript, "combat.gen.ts")
	require.NoError(t, os.Remove(ts))
	require.ErrorContains(t, s.generate(t.Context(), dir, true), "combat.gen.ts")
	require.NoFileExists(t, ts)
	require.NoError(t, s.generate(t.Context(), dir, false))

	// Edited by hand: one byte of a comment.
	at := bytes.Index(written, []byte("<summary>"))
	require.Positive(t, at)

	edited := bytes.Clone(written)
	edited[at+1] = 'S'

	require.NoError(t, os.WriteFile(file, edited, 0o600))
	require.ErrorContains(t, s.generate(t.Context(), dir, true), "out of date")

	stillEdited, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, string(edited), string(stillEdited), "--check must write nothing")
}
