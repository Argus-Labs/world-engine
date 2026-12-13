package physics2d_test

// Config.Workers coverage for the module's clamp. box2d.NewWorld refuses a worker count outside
// [0, MaxWorkers], so the clamp in the module is load-bearing: a negative or an absurdly large
// Config.Workers must build a shard that ticks, never one that panics.

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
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
