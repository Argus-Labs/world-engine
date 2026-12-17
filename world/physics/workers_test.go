package physics_test

// Config.Workers coverage for the module's clamp. box2d.NewWorld refuses a worker count outside
// [0, MaxWorkers], so the clamp in the module is load-bearing: a negative or an absurdly large
// Config.Workers must build a shard that ticks, never one that panics.

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
)

func TestWorkersClampTicksWithoutPanic(t *testing.T) {
	t.Parallel()

	const ticks = 30

	for _, workers := range []int{-1, 1000} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			t.Parallel()

			require.True(t, workers < 0 || workers > box2d.MaxWorkers, "the case must be outside Box2D's range")

			h := newWorld(t, withWorkers(workers))
			ids := miscSpawnFallingCircles(h)
			miscTickNNoAbort(h, ticks, fmt.Sprintf("stepping with Workers=%d", workers))

			// The clamp changes how a step is scheduled and nothing it computes. The digests are
			// compared before any query: a query is a tick of its own, and the tick number is state.
			serial := newWorld(t)
			miscSpawnFallingCircles(serial)
			serial.tickN(ticks)
			assert.Equal(t, serial.w.Digest(), h.w.Digest(), "a clamped worker count computes what a serial step does")

			for _, got := range miscEngineBodies(h, ids...) {
				require.True(t, got.Exists, "every body of the scene is simulated")
			}
		})
	}
}

func countBox2DWorkerGoroutines() int {
	buf := make([]byte, 1<<18)

	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return bytes.Count(buf[:n], []byte("workerLoop("))
		}

		buf = make([]byte, 2*len(buf))
	}
}

// TestWorkersReleaseGoroutinesOnCleanupAndGC verifies that multi-worker Box2D worlds neither leak
// worker goroutines on worldtest exit nor when discarded and reclaimed by GC without an explicit
// InvalidateResources call.
func TestWorkersReleaseGoroutinesOnCleanupAndGC(t *testing.T) {
	require.Eventually(t, func() bool {
		runtime.GC()
		return countBox2DWorkerGoroutines() == 0
	}, 5*time.Second, 10*time.Millisecond, "prior Box2D worker goroutines should be stopped")

	t.Run("worldtest cleanup destroys clamped workers", func(t *testing.T) {
		var keep *worldHelper

		t.Run("run", func(t *testing.T) {
			h := newWorld(t, withWorkers(1000))
			keep = h

			miscSpawnFallingCircles(h)
			h.tickN(5)

			// Both primary and shadow worlds spawned box2d.MaxWorkers-1 worker goroutines.
			require.Eventually(t, func() bool {
				return countBox2DWorkerGoroutines() == 2*(box2d.MaxWorkers-1)
			}, 5*time.Second, 10*time.Millisecond, "primary and shadow worlds must spawn clamped worker pools")
		})

		runtime.KeepAlive(keep)
		require.Eventually(t, func() bool {
			return countBox2DWorkerGoroutines() == 0
		}, 5*time.Second, 10*time.Millisecond, "worldtest t.Cleanup must destroy Box2D worker pools")
	})

	t.Run("GC cleanup destroys workers of discarded multi-worker worlds", func(t *testing.T) {
		spawnAndDiscard := func() {
			s, err := world.New(physics.Module(physics.Config{Gravity: vec(0, -10), Workers: 4}))
			require.NoError(t, err)

			_, err = s.Spawn("p:a", physics.Transform2D{Position: vec(0, 5)}, physics.Velocity2D{},
				body(physics.BodyTypeDynamic, circle(0.5)))
			require.NoError(t, err)

			_, err = s.Tick()
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				return countBox2DWorkerGoroutines() == 3
			}, 5*time.Second, 10*time.Millisecond, "4-worker Box2D world must spawn 3 worker goroutines")
			runtime.KeepAlive(s)
		}

		spawnAndDiscard()

		require.Eventually(t, func() bool {
			runtime.GC()
			return countBox2DWorkerGoroutines() == 0
		}, 5*time.Second, 10*time.Millisecond, "GC cleanup must destroy worker goroutines of discarded physics worlds")
	})
}
