package logger

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
)

const (
	DefaultTimeFormat = "15:04:05.000"
	NoColor           = true
)

// syncBuffer is a thread-safe wrapper around [bytes.Buffer].
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (sb *syncBuffer) Write(p []byte) (int, error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()

	return sb.buf.Write(p)
}

func (sb *syncBuffer) String() string {
	sb.mu.Lock()
	defer sb.mu.Unlock()

	return sb.buf.String()
}

func (sb *syncBuffer) Reset() {
	sb.mu.Lock()
	defer sb.mu.Unlock()

	sb.buf.Reset()
}

var _ io.Writer = (*syncBuffer)(nil)

var (
	//nolint:gochecknoglobals // Global buffer for collecting logs in memory
	logBuffer = &syncBuffer{}

	//nolint:gochecknoglobals // Global flag for controlling verbose logging output
	verboseMode atomic.Bool

	//nolint:gochecknoglobals // Structured logger for packages that accept *slog.Logger
	slogLogger = slog.New(newVerboseHandler(logBuffer))
)

// verboseHandler wraps a standard text [slog.Handler] gated on verboseMode.
type verboseHandler struct {
	inner slog.Handler
}

func newVerboseHandler(w io.Writer) verboseHandler {
	return verboseHandler{
		inner: slog.NewTextHandler(w, &slog.HandlerOptions{
			Level: slog.LevelDebug,
			ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
				if a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
					return slog.String(slog.TimeKey, a.Value.Time().Format(DefaultTimeFormat))
				}

				return a
			},
		}),
	}
}

func (h verboseHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return verboseMode.Load() && h.inner.Enabled(ctx, level)
}

func (h verboseHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.inner.Handle(ctx, r)
}

func (h verboseHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return verboseHandler{inner: h.inner.WithAttrs(attrs)}
}

func (h verboseHandler) WithGroup(name string) slog.Handler {
	return verboseHandler{inner: h.inner.WithGroup(name)}
}

// Slog returns a *[slog.Logger] that writes to the in-memory log buffer and is
// gated on Verbose().
func Slog() *slog.Logger {
	return slogLogger
}

// Verbose reports whether verbose/debug logging is enabled.
func Verbose() bool {
	return verboseMode.Load()
}

func SetVerboseMode(verbose bool) {
	verboseMode.Store(verbose)
}

// PrintLogs prints all collected logs when verbose mode is enabled.
func PrintLogs() {
	if verboseMode.Load() {
		logs := logBuffer.String()
		if len(logs) > 0 {
			fmt.Fprintln(os.Stderr)
			fmt.Fprintln(os.Stderr, "----- Log -----")
			fmt.Fprintln(os.Stderr, logs)
		}
	}
}
