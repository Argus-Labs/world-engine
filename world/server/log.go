package server

import (
	"context"
	"log/slog"

	"github.com/rs/zerolog"
)

// slogHandler writes what systems log through their Log handles to the host's logger. The core
// speaks log/slog so that it imports no logging library; the host's logger is zerolog.
type slogHandler struct {
	log zerolog.Logger
	// prefix is the dotted path of the groups opened with WithGroup.
	prefix string
}

var _ slog.Handler = slogHandler{}

// shardLog returns the handler a shard logs to, or nil for a logger that discards everything, so
// that a system's log call then costs nothing.
func shardLog(log zerolog.Logger) slog.Handler {
	probe := log.Log()
	if !probe.Enabled() {
		return nil
	}

	probe.Discard()

	return slogHandler{log: log}
}

// Enabled implements [slog.Handler].
func (h slogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return h.log.GetLevel() <= zerologLevel(level)
}

// Handle implements [slog.Handler].
func (h slogHandler) Handle(_ context.Context, record slog.Record) error {
	event := h.log.WithLevel(zerologLevel(record.Level))

	record.Attrs(func(attr slog.Attr) bool {
		event = addAttr(event, h.prefix, attr)

		return true
	})

	event.Msg(record.Message)

	return nil
}

// WithAttrs implements [slog.Handler].
func (h slogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	ctx := h.log.With()

	for _, attr := range attrs {
		ctx = ctx.Interface(h.prefix+attr.Key, attr.Value.Resolve().Any())
	}

	return slogHandler{log: ctx.Logger(), prefix: h.prefix}
}

// WithGroup implements [slog.Handler].
func (h slogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}

	return slogHandler{log: h.log, prefix: h.prefix + name + "."}
}

func addAttr(event *zerolog.Event, prefix string, attr slog.Attr) *zerolog.Event {
	key, value := prefix+attr.Key, attr.Value.Resolve()

	switch value.Kind() {
	case slog.KindString:
		return event.Str(key, value.String())
	case slog.KindInt64:
		return event.Int64(key, value.Int64())
	case slog.KindUint64:
		return event.Uint64(key, value.Uint64())
	case slog.KindFloat64:
		return event.Float64(key, value.Float64())
	case slog.KindBool:
		return event.Bool(key, value.Bool())
	case slog.KindDuration:
		return event.Dur(key, value.Duration())
	case slog.KindTime:
		return event.Time(key, value.Time())
	case slog.KindGroup:
		for _, member := range value.Group() {
			event = addAttr(event, key+".", member)
		}

		return event
	case slog.KindAny, slog.KindLogValuer:
		return event.Interface(key, value.Any())
	default:
		return event.Interface(key, value.Any())
	}
}

func zerologLevel(level slog.Level) zerolog.Level {
	switch {
	case level >= slog.LevelError:
		return zerolog.ErrorLevel
	case level >= slog.LevelWarn:
		return zerolog.WarnLevel
	case level >= slog.LevelInfo:
		return zerolog.InfoLevel
	default:
		return zerolog.DebugLevel
	}
}
