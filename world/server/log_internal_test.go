package server

import (
	"bytes"
	"log/slog"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type countingHook struct {
	calls int
}

func (h *countingHook) Run(_ *zerolog.Event, _ zerolog.Level, _ string) {
	h.calls++
}

func TestShardLogDiscardsNopAndZeroWithoutInvokingHooks(t *testing.T) {
	t.Parallel()

	assert.Nil(t, shardLog(zerolog.Logger{}))
	assert.Nil(t, shardLog(zerolog.Nop()))

	var (
		buf  bytes.Buffer
		hook countingHook
	)

	logger := zerolog.New(&buf).Hook(&hook)
	h := shardLog(logger)
	require.NotNil(t, h)
	assert.Empty(t, buf.Bytes(), "shardLog probe must not emit bytes")
	assert.Zero(t, hook.calls, "shardLog probe must not invoke hooks")
}

func TestSlogHandlerRespectsGlobalLevel(t *testing.T) {
	// Modifies zerolog global level: do not run in parallel.
	prev := zerolog.GlobalLevel()

	t.Cleanup(func() { zerolog.SetGlobalLevel(prev) })

	var buf bytes.Buffer

	h := slogHandler{log: zerolog.New(&buf).Level(zerolog.DebugLevel)}

	zerolog.SetGlobalLevel(zerolog.WarnLevel)
	assert.False(t, h.Enabled(t.Context(), slog.LevelDebug))
	assert.False(t, h.Enabled(t.Context(), slog.LevelInfo))
	assert.True(t, h.Enabled(t.Context(), slog.LevelWarn))
	assert.True(t, h.Enabled(t.Context(), slog.LevelError))
}

func TestSlogHandlerGroupsEmptyAttrsAndWithAttrs(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	handler := shardLog(zerolog.New(&buf)).
		WithAttrs([]slog.Attr{
			{},
			slog.String("s", "hello"),
			slog.Int64("i", -7),
			slog.Uint64("u", 42),
			slog.Bool("b", true),
			slog.Duration("d", 250*time.Millisecond),
			slog.Group("empty"),
			slog.GroupAttrs("g", slog.String("a", "1"), slog.Attr{}, slog.GroupAttrs("", slog.Int("inline", 2))),
			slog.GroupAttrs("", slog.String("top", "yes")),
		}).
		WithGroup("ns")

	logger := slog.New(handler)
	logger.LogAttrs(
		t.Context(),
		slog.LevelInfo,
		"msg",
		slog.Attr{},
		slog.GroupAttrs("", slog.String("flat", "v1")),
		slog.GroupAttrs("sub", slog.Int("n", 9)),
	)

	dec := json.NewDecoder(&buf)
	dec.UseNumber()

	var got map[string]any
	require.NoError(t, dec.Decode(&got))

	assert.Equal(t, "msg", got["message"])
	assert.Equal(t, "hello", got["s"])
	assert.Equal(t, json.Number("-7"), got["i"])
	assert.Equal(t, json.Number("42"), got["u"])
	assert.Equal(t, true, got["b"])
	assert.Equal(t, json.Number("250"), got["d"])
	assert.Equal(t, "1", got["g.a"])
	assert.Equal(t, json.Number("2"), got["g.inline"])
	assert.Equal(t, "yes", got["top"])
	assert.Equal(t, "v1", got["ns.flat"])
	assert.Equal(t, json.Number("9"), got["ns.sub.n"])

	assert.NotContains(t, got, "")
	assert.NotContains(t, got, ".top")
	assert.NotContains(t, got, "ns.")
	assert.NotContains(t, got, "ns..flat")
	assert.NotContains(t, got, "empty")
}
