package physics_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
)

// iv is the tick interval the history tests run at: 20 Hz.
const iv = 50 * time.Millisecond

func TestHistoricalOverlapRequiresAnExactRecentPose(t *testing.T) {
	t.Parallel()

	var h physics.CircleHistory

	now := world.TickNum(43)

	const limit = 150 * time.Millisecond

	at := world.TickNum(40)
	_, ok := h.At(now, iv, 40, limit)
	require.False(t, ok)
	require.True(t, h.Record(at, physics.Vec2{X: -1}, 2))
	require.True(t, h.Record(now, physics.Vec2{X: 50}, 2))
	old, ok := h.At(now, iv, 40, limit)
	require.True(t, ok)
	assert.True(t, old.Overlaps(physics.Vec2{X: 2}, 1))
	assert.False(t, old.Overlaps(physics.Vec2{X: 2.01}, 1))
	assert.True(t, old.IntersectsSweep(physics.Vec2{X: -6, Y: 3}, physics.Vec2{X: 4, Y: 3}, 1))
	assert.False(t, old.IntersectsSweep(physics.Vec2{X: 4}, physics.Vec2{X: 8}, 1))
	assert.True(t, old.IntersectsSweep(physics.Vec2{}, physics.Vec2{}, 0))

	latest, ok := h.At(now, iv, 43, 0)
	require.True(t, ok)
	assert.False(t, latest.Overlaps(physics.Vec2{X: 2}, 1))

	_, ok = h.At(now, iv, 40, limit-time.Nanosecond)
	assert.False(t, ok)
	_, ok = h.At(now, iv, 41, limit)
	assert.False(t, ok)
	_, ok = h.At(at, iv, 43, limit)
	assert.False(t, ok)
	_, ok = h.At(now, iv, 43, -1)
	assert.False(t, ok)
}

func TestCircleHistoryRejectsNonFiniteAndWrappedSlots(t *testing.T) {
	t.Parallel()

	var h physics.CircleHistory

	origin := physics.Vec2{}
	now := world.TickNum(1 << 60)
	require.True(t, h.Record(now, origin, 1))
	assert.False(t, h.Record(now, physics.Vec2{Y: math.Inf(1)}, 1))
	_, ok := h.At(now, iv, now, time.Second)
	assert.False(t, ok)
	assert.False(t, h.Record(now, origin, math.NaN()))
	assert.False(t, h.Record(now, origin, -1))
	require.True(t, h.Record(now, origin, 1))
	earlier := now
	now += 32
	require.True(t, h.Record(now, physics.Vec2{X: 5}, 1))
	_, ok = h.At(now, iv, earlier, 2*time.Second)
	assert.False(t, ok)
	_, ok = h.At(earlier, iv, earlier, 0)
	assert.False(t, ok)
}
