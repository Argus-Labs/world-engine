package cardinal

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

	world := newBareWorld()
	evQueue, err := world.tryRegisterSystemEvent[testutils.SimpleSystemEvent]()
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

	world.initECS()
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

			world.tickECS()
			assert.Equal(t, expectedTickOrder, tickOrder)
			assert.Empty(t, evQueue.Events(), "system event should be cleared after tick")

		case opReset:
			initOrder = initOrder[:0]

			world.resetECS()
			world.initECS()
			assert.Equal(t, expectedInitOrder, initOrder)

		default:
			panic("unreachable")
		}
	}
}

func (w *World) tryRegisterComponent[T any]() (*componentStore[T], error) {
	name, err := typeName[T]()
	if err != nil {
		return nil, err
	}

	return registerComponentStore[T](w.state, name)
}

func (w *World) tryLookupComponent[T any]() (*componentStore[T], error) {
	name, err := typeName[T]()
	if err != nil {
		return nil, err
	}

	return lookupComponentStore[T](w.state, name)
}

func (w *World) tryRegisterSystemEvent[T any]() (*systemEventQueue[T], error) {
	name, err := typeName[T]()
	if err != nil {
		return nil, err
	}

	q, _, err := w.systemEvents.register[T](name)

	return q, err
}
