//nolint:reassign // customizing zerolog globals is safe and intentional for this CLI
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

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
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
	slogLogger *slog.Logger
)

//nolint:gochecknoinits // Common package init, redirects zerolog output into the in-memory log buffer
func init() {
	zerolog.TimeFieldFormat = DefaultTimeFormat

	log.Logger = zerolog.New(zerolog.ConsoleWriter{
		Out:        logBuffer,
		NoColor:    NoColor,
		TimeFormat: DefaultTimeFormat,
	})

	slogLogger = slog.New(zerologHandler{})
}

// zerologHandler is an [slog.Handler] that routes records through the package-level
// zerolog logger so output format matches the rest of the CLI.
type zerologHandler struct {
	attrs []slog.Attr
}

func (h zerologHandler) Enabled(_ context.Context, _ slog.Level) bool {
	return verboseMode.Load()
}

func (h zerologHandler) Handle(_ context.Context, r slog.Record) error {
	var evt *zerolog.Event

	switch {
	case r.Level >= slog.LevelError:
		evt = log.Error()
	case r.Level >= slog.LevelWarn:
		evt = log.Warn()
	case r.Level >= slog.LevelInfo:
		evt = log.Info()
	default:
		evt = log.Debug()
	}

	evt = evt.Timestamp()
	for _, a := range h.attrs {
		evt = appendSlogAttr(evt, a)
	}

	r.Attrs(func(a slog.Attr) bool {
		evt = appendSlogAttr(evt, a)
		return true
	})
	evt.Msg(r.Message)

	return nil
}

// appendSlogAttr encodes an [slog.Attr] onto a zerolog event without letting
// errors marshal as `{}` through encoding/json.
func appendSlogAttr(evt *zerolog.Event, a slog.Attr) *zerolog.Event {
	if a.Equal(slog.Attr{}) {
		return evt
	}

	v := a.Value.Resolve()
	if err, ok := v.Any().(error); ok {
		return evt.AnErr(a.Key, err)
	}

	switch v.Kind() {
	case slog.KindString:
		return evt.Str(a.Key, v.String())
	case slog.KindInt64:
		return evt.Int64(a.Key, v.Int64())
	case slog.KindUint64:
		return evt.Uint64(a.Key, v.Uint64())
	case slog.KindFloat64:
		return evt.Float64(a.Key, v.Float64())
	case slog.KindBool:
		return evt.Bool(a.Key, v.Bool())
	case slog.KindDuration:
		return evt.Dur(a.Key, v.Duration())
	case slog.KindTime:
		return evt.Time(a.Key, v.Time())
	case slog.KindAny, slog.KindGroup, slog.KindLogValuer:
		return evt.Interface(a.Key, v.Any())
	default:
		return evt.Interface(a.Key, v.Any())
	}
}

func (h zerologHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	merged := make([]slog.Attr, len(h.attrs), len(h.attrs)+len(attrs))
	copy(merged, h.attrs)

	return zerologHandler{attrs: append(merged, attrs...)}
}

func (h zerologHandler) WithGroup(_ string) slog.Handler { return h }

// Slog returns a *[slog.Logger] that routes through zerolog and is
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
