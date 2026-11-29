package ecs

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorld_ModelFuzz(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	world := NewWorld()
	evQueue, err := world.RegisterSystemEvent[testutils.SimpleSystemEvent]()
	require.NoError(t, err)

	numInitSystems := prng.IntN(5) + 1
	initOrder := make([]int, 0, numInitSystems)
	expectedInitOrder := make([]int, numInitSystems)

	for systemID := range numInitSystems {
		expectedInitOrder[systemID] = systemID

		world.systems[Init] = append(world.systems[Init], systemMetadata{
			name: fmt.Sprintf("init-%d", systemID),
			fn: func() {
				initOrder = append(initOrder, systemID)
			},
		})
	}

	expectedTickOrder := make([]string, 0)
	tickOrder := make([]string, 0)

	for _, phase := range []Phase{PreUpdate, Update, PostUpdate} {
		numSystems := prng.IntN(5) + 1
		for systemID := range numSystems {
			name := fmt.Sprintf("%d-%d", phase, systemID)
			expectedTickOrder = append(expectedTickOrder, name)

			world.systems[phase] = append(world.systems[phase], systemMetadata{
				name: name,
				fn: func() {
					tickOrder = append(tickOrder, name)

					if phase == Update {
						evQueue.Emit(testutils.SimpleSystemEvent{Value: 1})
					}
				},
			})
		}
	}

	world.Init()
	assert.Equal(t, expectedInitOrder, initOrder)

	const (
		opsMax  = 1 << 12
		opTick  = "tick"
		opReset = "reset"
	)

	operations := []string{opTick, opReset}
	weights := testutils.RandOpWeights(prng, operations)

	for range opsMax {
		switch testutils.RandWeightedOp(prng, weights) {
		case opTick:
			tickOrder = tickOrder[:0]

			world.Tick()
			assert.Equal(t, expectedTickOrder, tickOrder)
			assert.Empty(t, evQueue.Events(), "system event should be cleared after tick")

		case opReset:
			initOrder = initOrder[:0]

			world.Reset()
			world.Init()
			assert.Equal(t, expectedInitOrder, initOrder)

		default:
			panic("unreachable")
		}
	}
}
