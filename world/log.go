package world

import (
	"context"
	"log/slog"
	"reflect"
	"time"
)

// logSink is where every Log handle of a world writes.
type logSink struct {
	handler slog.Handler
	// replaying mutes the sink: a replayed tick already logged what it had to say.
	replaying bool
	tick      TickNum
}

// Log is a system's logger. Logging is a side effect, not state: nothing a system logs can change
// what the world computes, and a world that is replaying logs nothing.
//
// A record goes to the [slog.Handler] in Options.Log with the system's name and the tick number
// as its first attributes, and no time: a system has no wall clock, and the host's handler can add
// one. When the world has no handler, is replaying, or the handler does not want the level, a call
// does nothing and allocates nothing as long as its attributes are built with slog's typed
// constructors ([slog.Int], [slog.String] and so on; [slog.Any] boxes its value whatever happens).
type Log struct {
	sink   *logSink
	system string
}

// Enabled reports whether a record at level would be written. Check it before building attributes
// that are costly to compute.
func (l Log) Enabled(level slog.Level) bool {
	sink := l.sink
	return sink != nil && sink.handler != nil && !sink.replaying && sink.handler.Enabled(context.Background(), level)
}

// Debug logs at [slog.LevelDebug].
func (l Log) Debug(msg string, attrs ...slog.Attr) {
	if l.Enabled(slog.LevelDebug) {
		l.emit(slog.LevelDebug, msg, attrs)
	}
}

// Info logs at [slog.LevelInfo].
func (l Log) Info(msg string, attrs ...slog.Attr) {
	if l.Enabled(slog.LevelInfo) {
		l.emit(slog.LevelInfo, msg, attrs)
	}
}

// Warn logs at [slog.LevelWarn].
func (l Log) Warn(msg string, attrs ...slog.Attr) {
	if l.Enabled(slog.LevelWarn) {
		l.emit(slog.LevelWarn, msg, attrs)
	}
}

// Error logs at [slog.LevelError].
func (l Log) Error(msg string, attrs ...slog.Attr) {
	if l.Enabled(slog.LevelError) {
		l.emit(slog.LevelError, msg, attrs)
	}
}

func (l Log) emit(level slog.Level, msg string, attrs []slog.Attr) {
	record := slog.NewRecord(time.Time{}, level, msg, 0)
	record.AddAttrs(slog.String("system", l.system), slog.Uint64("tick", uint64(l.sink.tick)))
	record.AddAttrs(attrs...)

	// A handler's failure to write is the host's to notice; it cannot be allowed to reach state.
	_ = l.sink.handler.Handle(context.Background(), record)
}

//nolint:unparam // Implements fieldBinder.
func (Log) bindField(b *systemBinder, field reflect.Value) error {
	field.Set(reflect.ValueOf(Log{sink: b.world.log, system: b.name}))

	return nil
}

// SetReplaying mutes or unmutes every Log handle of the world. A journal sets it while it feeds
// the world ticks that already ran, so their log records are not written twice.
func (s *World) SetReplaying(replaying bool) {
	s.ready()
	s.log.replaying = replaying
}

// Replaying reports whether the world is muted by SetReplaying.
func (s *World) Replaying() bool {
	s.ready()
	return s.log.replaying
}
