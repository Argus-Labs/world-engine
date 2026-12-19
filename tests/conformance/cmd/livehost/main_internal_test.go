package main

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world/server"
)

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestStopIsIdempotent(t *testing.T) {
	t.Parallel()

	stopped := false

	done := make(chan error, 1)
	done <- nil

	l := &live{
		cancel: func() { stopped = true },
		done:   done,
	}

	require.NoError(t, l.stop())
	assert.True(t, stopped)
	require.NoError(t, l.stop(), "second stop must be a no-op and never block")

	// A failed restart leaves the host stopped; subsequent commands report an error and final stop succeeds.
	var out bytes.Buffer
	require.ErrorContains(t, l.serve(&out, []string{"stats"}), "not running")
	require.NoError(t, l.stop())
}

func TestRunReportsInputReadError(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer

	code := run(
		[]string{"-snapshots", t.TempDir()},
		errReader{err: errors.New("boom")},
		&out,
		&errOut,
	)

	assert.Equal(t, server.ExitFailed, code)
	assert.Contains(t, errOut.String(), "boom")
	assert.NotContains(t, out.String(), "stopped\n")
}

func TestRunStopsCleanlyOnStopCommand(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer

	code := run(
		[]string{"-snapshots", t.TempDir()},
		strings.NewReader("stop\n"),
		&out,
		&errOut,
	)

	assert.Equal(t, server.ExitOK, code)
	assert.Contains(t, out.String(), "ready port=")
	assert.Contains(t, out.String(), "stopped\n")
}

var _ io.Reader = errReader{}
