package world_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

// logRecorder is a [slog.Handler] that keeps what it is given.
type logRecorder struct {
	min     slog.Level
	records []slog.Record
}

func (h *logRecorder) Enabled(_ context.Context, level slog.Level) bool { return level >= h.min }

func (h *logRecorder) Handle(_ context.Context, record slog.Record) error {
	h.records = append(h.records, record)
	return nil
}

func (h *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logRecorder) WithGroup(string) slog.Handler      { return h }

type logSystem struct {
	Log  world.Log
	Seen world.WriteSingleton[counterSingleton]
}

func (s logSystem) Run(tick world.Tick) {
	s.Seen.Mut().Value++

	s.Log.Debug("too quiet to hear")
	s.Log.Info("ticked", slog.Int("n", s.Seen.Mut().Value), slog.String("who", "me"))

	if tick.Number%2 == 0 {
		s.Log.Warn("even")
		s.Log.Error("very even")
	}
}

func logModule() world.ModuleDef {
	return world.Module("log", world.Singleton[counterSingleton](), world.System(logSystem{}))
}

// TestLogHandle: a system's log records reach the host's handler with the system's name and the
// tick number, and no time. A replaying shard, and one without a handler, logs nothing, and what a
// system logs never shows in state.
func TestLogHandle(t *testing.T) {
	t.Parallel()

	recorder := &logRecorder{min: slog.LevelInfo}

	shard, err := world.NewWithOptions(world.Options{Log: recorder}, logModule())
	require.NoError(t, err)

	quiet, err := world.New(logModule())
	require.NoError(t, err)

	tickBoth := func() {
		for _, s := range []*world.World{shard, quiet} {
			_, tickErr := s.Tick()
			require.NoError(t, tickErr)
		}
	}

	tickBoth()
	require.Len(t, recorder.records, 1, "Debug is below the handler's level")

	record := recorder.records[0]
	assert.Equal(t, "ticked", record.Message)
	assert.Equal(t, slog.LevelInfo, record.Level)
	assert.True(t, record.Time.IsZero(), "a system has no wall clock")

	var attrs []string

	record.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, a.String())
		return true
	})

	assert.Equal(t, []string{"system=log.logSystem", "tick=1", "n=1", "who=me"}, attrs)

	tickBoth()
	require.Len(t, recorder.records, 4)
	assert.Equal(t, slog.LevelWarn, recorder.records[2].Level)
	assert.Equal(t, slog.LevelError, recorder.records[3].Level)

	// Replaying: the ticks run, and say nothing.
	shard.SetReplaying(true)
	assert.True(t, shard.Replaying())

	tickBoth()
	tickBoth()
	assert.Len(t, recorder.records, 4)

	shard.SetReplaying(false)
	tickBoth()
	assert.Len(t, recorder.records, 5)

	assert.Equal(t, quiet.Digest(), shard.Digest(), "logging is not state")
}

// TestDiscardedLogDoesNotAllocate: with no handler, a log call costs a nil check.
func TestDiscardedLogDoesNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what escapes to the heap")
	}

	shard, err := world.New(logModule())
	require.NoError(t, err)

	tick := func() {
		if _, tickErr := shard.Tick(); tickErr != nil {
			t.Fatal(tickErr)
		}
	}

	tick()
	require.Zero(t, testing.AllocsPerRun(100, tick))

	// A replaying shard with a handler is as cheap.
	loud, err := world.NewWithOptions(world.Options{Log: &logRecorder{}}, logModule())
	require.NoError(t, err)

	loud.SetReplaying(true)

	tickLoud := func() {
		if _, tickErr := loud.Tick(); tickErr != nil {
			t.Fatal(tickErr)
		}
	}

	tickLoud()
	require.Zero(t, testing.AllocsPerRun(100, tickLoud))
}
