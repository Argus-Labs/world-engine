package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world/msgpack"
)

func TestGenRejectsPositionalArgsBeforeFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer

	err := runGen(t.Context(), []string{"./...", "--check"}, &stdout, &stderr)
	require.ErrorIs(t, err, errUsage)
	require.Contains(t, stderr.String(), "unexpected positional arguments")
}

func TestGenRecordReleasePinsSchemaHash(t *testing.T) {
	dir := t.TempDir()
	srcSchema := filepath.Join(dir, "in.json")
	dstSchema := filepath.Join(dir, "schema.json")

	raw := []byte(`{
  "protocolVersion": 4,
  "schemaHash": "abcdef0123456789abcdef0123456789",
  "schemaRevision": 1,
  "acceptedHashes": [],
  "types": []
}
`)
	require.NoError(t, os.WriteFile(srcSchema, raw, 0o600))

	var stdout, stderr bytes.Buffer

	err := runGen(t.Context(), []string{
		"--from", srcSchema,
		"--schema", dstSchema,
		"--record-release",
	}, &stdout, &stderr)
	require.NoError(t, err, stderr.String())

	written, err := os.ReadFile(dstSchema)
	require.NoError(t, err)
	parsed, err := msgpack.ParseSchema(written)
	require.NoError(t, err)
	require.Equal(t, []string{parsed.SchemaHash}, parsed.ReleasedHashes)
}
