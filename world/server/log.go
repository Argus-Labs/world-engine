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
	enabled := probe.Enabled()
	probe.Discard().Send()

	if !enabled {
		return nil
	}

	return slogHandler{log: log}
}

// Enabled implements [slog.Handler].
func (h slogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return max(h.log.GetLevel(), zerolog.GlobalLevel()) <= zerologLevel(level)
}

// Handle implements [slog.Handler].
func (h slogHandler) Handle(_ context.Context, record slog.Record) error {
	h.log.WithLevel(zerologLevel(record.Level)).
		EmbedObject(slogRecordAttrs{record: record, prefix: h.prefix}).
		Msg(record.Message)

	return nil
}

type slogRecordAttrs struct {
	record slog.Record
	prefix string
}

func (a slogRecordAttrs) MarshalZerologObject(event *zerolog.Event) {
	a.record.Attrs(func(attr slog.Attr) bool {
		addAttr(event, a.prefix, attr)

		return true
	})
}

// WithAttrs implements [slog.Handler].
func (h slogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}

	ctx := h.log.With()
	for _, attr := range attrs {
		ctx = addContextAttr(ctx, h.prefix, attr)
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

func groupPrefix(prefix, key string) string {
	if key == "" {
		return prefix
	}

	return prefix + key + "."
}

func addAttr(event *zerolog.Event, prefix string, attr slog.Attr) {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return
	}

	key := prefix + attr.Key

	switch attr.Value.Kind() {
	case slog.KindString:
		event.Str(key, attr.Value.String())
	case slog.KindInt64:
		event.Int64(key, attr.Value.Int64())
	case slog.KindUint64:
		event.Uint64(key, attr.Value.Uint64())
	case slog.KindFloat64:
		event.Float64(key, attr.Value.Float64())
	case slog.KindBool:
		event.Bool(key, attr.Value.Bool())
	case slog.KindDuration:
		event.Dur(key, attr.Value.Duration())
	case slog.KindTime:
		event.Time(key, attr.Value.Time())
	case slog.KindGroup:
		sub := groupPrefix(prefix, attr.Key)
		for _, member := range attr.Value.Group() {
			addAttr(event, sub, member)
		}
	case slog.KindAny, slog.KindLogValuer:
		event.Interface(key, attr.Value.Any())
	default:
		event.Interface(key, attr.Value.Any())
	}
}

func addContextAttr(ctx zerolog.Context, prefix string, attr slog.Attr) zerolog.Context {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return ctx
	}

	key := prefix + attr.Key

	switch attr.Value.Kind() {
	case slog.KindString:
		return ctx.Str(key, attr.Value.String())
	case slog.KindInt64:
		return ctx.Int64(key, attr.Value.Int64())
	case slog.KindUint64:
		return ctx.Uint64(key, attr.Value.Uint64())
	case slog.KindFloat64:
		return ctx.Float64(key, attr.Value.Float64())
	case slog.KindBool:
		return ctx.Bool(key, attr.Value.Bool())
	case slog.KindDuration:
		return ctx.Dur(key, attr.Value.Duration())
	case slog.KindTime:
		return ctx.Time(key, attr.Value.Time())
	case slog.KindGroup:
		sub := groupPrefix(prefix, attr.Key)
		for _, member := range attr.Value.Group() {
			ctx = addContextAttr(ctx, sub, member)
		}

		return ctx
	case slog.KindAny, slog.KindLogValuer:
		return ctx.Interface(key, attr.Value.Any())
	default:
		return ctx.Interface(key, attr.Value.Any())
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
