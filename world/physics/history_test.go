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

func TestHistoricalOverlapRequiresAnExactRecentPose(t *testing.T) {
	t.Parallel()

	var h physics.CircleHistory

	now := world.Tick{Number: 43}

	const limit = 150 * time.Millisecond

	at := world.Tick{Number: 40}
	_, ok := h.At(now, 40, limit)
	require.False(t, ok)
	require.True(t, h.Record(at, physics.Vec2{X: -1}, 2))
	require.True(t, h.Record(now, physics.Vec2{X: 50}, 2))
	old, ok := h.At(now, 40, limit)
	require.True(t, ok)
	assert.True(t, old.Overlaps(physics.Vec2{X: 2}, 1))
	assert.False(t, old.Overlaps(physics.Vec2{X: 2.01}, 1))
	assert.True(t, old.IntersectsSweep(physics.Vec2{X: -6, Y: 3}, physics.Vec2{X: 4, Y: 3}, 1))
	assert.False(t, old.IntersectsSweep(physics.Vec2{X: 4}, physics.Vec2{X: 8}, 1))
	assert.True(t, old.IntersectsSweep(physics.Vec2{}, physics.Vec2{}, 0))

	latest, ok := h.At(now, 43, 0)
	require.True(t, ok)
	assert.False(t, latest.Overlaps(physics.Vec2{X: 2}, 1))

	_, ok = h.At(now, 40, limit-time.Nanosecond)
	assert.False(t, ok)
	_, ok = h.At(now, 41, limit)
	assert.False(t, ok)
	_, ok = h.At(at, 43, limit)
	assert.False(t, ok)
	_, ok = h.At(now, 43, -1)
	assert.False(t, ok)
}

func TestCircleHistoryRejectsNonFiniteAndWrappedSlots(t *testing.T) {
	t.Parallel()

	var h physics.CircleHistory

	origin := physics.Vec2{}
	now := world.Tick{Number: 1 << 60}
	require.True(t, h.Record(now, origin, 1))
	assert.False(t, h.Record(now, physics.Vec2{Y: math.Inf(1)}, 1))
	_, ok := h.At(now, now.Number, time.Second)
	assert.False(t, ok)
	assert.False(t, h.Record(now, origin, math.NaN()))
	assert.False(t, h.Record(now, origin, -1))
	require.True(t, h.Record(now, origin, 1))
	earlier := now.Number
	now.Number += 32
	require.True(t, h.Record(now, physics.Vec2{X: 5}, 1))
	_, ok = h.At(now, earlier, 2*time.Second)
	assert.False(t, ok)
	_, ok = h.At(world.Tick{Number: earlier}, earlier, 0)
	assert.False(t, ok)
}

func TestCircleHistoryIsRestoredWithTheWorld(t *testing.T) {
	t.Parallel()

	w, err := world.New(world.Module("area", world.Component[physics.CircleHistory]()))
	require.NoError(t, err)

	var history physics.CircleHistory

	now := world.Tick{Number: 2}
	require.True(t, history.Record(now, physics.Vec2{X: 4}, 1))
	actor, err := w.Spawn(world.HostIdentity, history)
	require.NoError(t, err)

	checkpoint := w.Checkpoint()
	digest := w.Digest()

	require.True(t, history.Record(now, physics.Vec2{X: 5}, 1))
	require.NoError(t, world.Set(w, actor, history))
	require.NoError(t, w.Restore(checkpoint))
	assert.Equal(t, digest, w.Digest())
	restored, ok := world.Get[physics.CircleHistory](w, actor)
	require.True(t, ok)
	pose, ok := restored.At(now, now.Number, 0)
	require.True(t, ok)
	assert.InDelta(t, 4, pose.Center.X, 0)
}
