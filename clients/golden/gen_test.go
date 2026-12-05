package golden_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/commands/gen"
)

// sample is one shard whose generated client code is checked in.
type sample struct {
	name      string
	packages  []string
	namespace string
	// file is the checked-in C# file, relative to this directory.
	file string
}

const samplesDir = "../csharp/samples/WorldEngine.Cardinal.Samples"

func samples() []sample {
	return []sample{
		{name: "shatter", packages: []string{"./shatter/combat"}, file: samplesDir + "/ShatterMark/Combat.g.cs"},
		{name: "shapes", packages: []string{"./shapes", "./shapes/depot"}, file: samplesDir + "/Shapes/Shapes.g.cs"},
		{
			name:      "rampage",
			packages:  []string{"../../pkg/next/examples/rampage/combat"},
			namespace: "Rampage.Combat",
			file:      samplesDir + "/Rampage/Combat.g.cs",
		},
	}
}

func (s sample) command(csharp string, check bool) *gen.Cmd {
	return &gen.Cmd{Packages: s.packages, Check: check, CSharp: csharp, CSharpNS: s.namespace}
}

// TestGenCheckCoversTheClientCode: `world gen --check --csharp` passes on every sample shard as
// it is checked in: the lock, the Go codecs, the .proto file and the C# file.
func TestGenCheckCoversTheClientCode(t *testing.T) {
	t.Parallel()

	for _, s := range samples() {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()

			// The directory and the file name the same output.
			require.NoError(t, s.command(filepath.Dir(s.file), true).Run())
			require.NoError(t, s.command(s.file, true).Run())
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

	// Missing.
	require.ErrorIs(t, s.command(dir, true).Run(), gen.ErrDrift)
	require.NoDirExists(t, dir)

	// Written by the command itself, deterministically: the same bytes as the checked-in file.
	require.NoError(t, s.command(dir, false).Run())

	written, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, string(checkedIn), string(written))
	require.NoError(t, s.command(dir, true).Run())

	// Edited by hand: one byte of a comment.
	at := bytes.Index(written, []byte("<summary>"))
	require.Positive(t, at)

	edited := bytes.Clone(written)
	edited[at+1] = 'S'

	require.NoError(t, os.WriteFile(file, edited, 0o600))
	require.ErrorIs(t, s.command(dir, true).Run(), gen.ErrDrift)

	stillEdited, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, string(edited), string(stillEdited), "--check must write nothing")
}
