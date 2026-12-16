package logger

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureStderr captures [os.Stderr] output produced by fn and returns it as a string.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()

	orig := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)

	os.Stderr = w //nolint:reassign // need to capture stderr

	fn()

	_ = w.Close()
	os.Stderr = orig //nolint:reassign // restore stderr
	buf, _ := io.ReadAll(r)
	_ = r.Close()

	return string(buf)
}

func TestPrintLogs_NoOutputWhenNotVerboseOrEmpty(t *testing.T) {
	prev := Verbose()
	defer SetVerboseMode(prev)

	// Verbose off: no output
	SetVerboseMode(false)
	logBuffer.Reset()

	out := captureStderr(t, func() { PrintLogs() })
	assert.Empty(t, out)

	// Verbose on but buffer empty: no output
	SetVerboseMode(true)
	logBuffer.Reset()

	out = captureStderr(t, func() { PrintLogs() })
	assert.Empty(t, out)
}

func TestPrintLogs_PrintsBufferedLogsWhenVerbose(t *testing.T) {
	prev := Verbose()
	defer SetVerboseMode(prev)

	SetVerboseMode(true)

	logBuffer.Reset()
	Slog().ErrorContext(t.Context(), "hello logs")

	out := captureStderr(t, func() {
		PrintLogs()
	})

	assert.Contains(t, out, "----- Log -----")
	assert.Contains(t, out, "hello logs")
}

func TestVerboseHandler_Enabled_RespectsVerboseMode(t *testing.T) {
	prev := Verbose()
	defer SetVerboseMode(prev)

	h := newVerboseHandler(io.Discard)

	SetVerboseMode(true)
	assert.True(t, h.Enabled(t.Context(), slog.LevelDebug))
	assert.True(t, h.Enabled(t.Context(), slog.LevelInfo))
	assert.True(t, h.Enabled(t.Context(), slog.LevelWarn))
	assert.True(t, h.Enabled(t.Context(), slog.LevelError))

	SetVerboseMode(false)
	assert.False(t, h.Enabled(t.Context(), slog.LevelDebug))
	assert.False(t, h.Enabled(t.Context(), slog.LevelInfo))
	assert.False(t, h.Enabled(t.Context(), slog.LevelWarn))
	assert.False(t, h.Enabled(t.Context(), slog.LevelError))
}

func TestVerboseHandler_Handle_RoutesLevels(t *testing.T) {
	tests := []struct {
		name  string
		level slog.Level
		msg   string
	}{
		{"debug", slog.LevelDebug, "debug-via-handler"},
		{"info", slog.LevelInfo, "info-via-handler"},
		{"warn", slog.LevelWarn, "warn-via-handler"},
		{"error", slog.LevelError, "error-via-handler"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer

			h := newVerboseHandler(&buf)
			rec := slog.NewRecord(time.Now(), tt.level, tt.msg, 0)
			err := h.Handle(t.Context(), rec)
			require.NoError(t, err)
			assert.Contains(t, buf.String(), tt.msg)
		})
	}
}

func TestVerboseHandler_Handle_IncludesRecordAttrs(t *testing.T) {
	var buf bytes.Buffer

	h := newVerboseHandler(&buf)

	rec := slog.NewRecord(time.Now(), slog.LevelInfo, "with-attrs", 0)
	rec.AddAttrs(slog.String("fruit", "apple"), slog.Int("count", 3))
	err := h.Handle(t.Context(), rec)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "with-attrs")
	assert.Contains(t, out, "fruit=apple")
	assert.Contains(t, out, "count=3")
}

func TestVerboseHandler_WithAttrs_AndWithGroup(t *testing.T) {
	var buf bytes.Buffer

	base := newVerboseHandler(&buf)
	child := base.WithAttrs([]slog.Attr{slog.String("env", "test")}).WithGroup("docker")

	rec := slog.NewRecord(time.Now(), slog.LevelInfo, "merged-test", 0)
	rec.AddAttrs(slog.String("image", "world"))
	require.NoError(t, child.Handle(t.Context(), rec))

	out := buf.String()
	assert.Contains(t, out, "env=test")
	assert.Contains(t, out, "docker.image=world")

	// Original handler must not be mutated by child calls.
	buf.Reset()

	baseRec := slog.NewRecord(time.Now(), slog.LevelInfo, "base-only", 0)
	require.NoError(t, base.Handle(t.Context(), baseRec))
	assert.NotContains(t, buf.String(), "env=test")
	assert.NotContains(t, buf.String(), "docker.")
}

func TestSlog_ReturnsNonNilLogger(t *testing.T) {
	l := Slog()
	require.NotNil(t, l)
}

func TestSlog_Integration_WritesToBuffer(t *testing.T) {
	prev := Verbose()
	defer SetVerboseMode(prev)

	SetVerboseMode(true)

	logBuffer.Reset()

	l := Slog()
	l.InfoContext(t.Context(), "slog-integration", "key", "val")

	out := logBuffer.String()
	assert.Contains(t, out, "slog-integration")
	assert.Contains(t, out, "key=val")
}

func TestSlog_Integration_SilentWhenNotVerbose(t *testing.T) {
	prev := Verbose()
	defer SetVerboseMode(prev)

	SetVerboseMode(false)

	logBuffer.Reset()

	l := Slog()
	l.InfoContext(t.Context(), "should-not-appear")

	assert.Empty(t, logBuffer.String())
}

type sampleLogValuer string

func (v sampleLogValuer) LogValue() slog.Value {
	return slog.StringValue("resolved:" + string(v))
}

func TestVerboseHandler_Handle_FormatsErrorsAndLogValuers(t *testing.T) {
	prev := Verbose()
	defer SetVerboseMode(prev)

	SetVerboseMode(true)
	logBuffer.Reset()

	Slog().With("ctx_err", errors.New("attached cause")).
		ErrorContext(
			t.Context(),
			"operation failed",
			"error", fmt.Errorf("outer: %w", errors.New("boom")),
			"val", sampleLogValuer("ok"),
		)

	out := logBuffer.String()
	assert.Contains(t, out, "operation failed")
	assert.Contains(t, out, "attached cause")
	assert.Contains(t, out, "outer: boom")
	assert.Contains(t, out, "resolved:ok")
	assert.NotContains(t, out, "error={}")
	assert.NotContains(t, out, "ctx_err={}")
}
