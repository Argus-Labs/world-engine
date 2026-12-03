package cardinal

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/pkg/testutils"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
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

func TestWorldMethods_EntityLifecycle(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	other := newBareWorld()
	compA, err := w.tryRegisterComponent[testutils.ComponentA]()
	require.NoError(t, err)

	eid := w.Create()
	require.True(t, w.Alive(eid))
	require.False(t, other.Alive(eid))
	require.False(t, compA.Has(eid))

	ptr, err := compA.Set(eid, testutils.ComponentA{X: 3, Y: 4, Z: 5})
	require.NoError(t, err)
	require.True(t, compA.Has(eid))

	// Direct mutation through *T reaches the store without calling Set again.
	ptr.X = 99

	got, ok := compA.Get(eid)
	require.True(t, ok)
	require.Equal(t, testutils.ComponentA{X: 99, Y: 4, Z: 5}, *got)
	require.Same(t, ptr, got)

	var values []testutils.ComponentA
	for _, item := range compA.All() {
		values = append(values, *item)
	}

	require.Equal(t, []testutils.ComponentA{{X: 99, Y: 4, Z: 5}}, values)
	require.NoError(t, compA.Remove(eid))
	_, ok = compA.Get(eid)
	require.False(t, ok)

	_, err = compA.GetOrErr(eid)
	require.ErrorIs(t, err, errComponentNotPresent)

	require.True(t, w.Destroy(eid))
	require.False(t, w.Alive(eid))
	require.False(t, w.Destroy(eid))

	empty := w.Create()
	require.True(t, w.Alive(empty))
	require.NoError(t, w.state.checkWorld())
}

func TestWorldMethods_SystemEvents(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	evQueue, err := w.tryRegisterSystemEvent[testutils.SimpleSystemEvent]()
	require.NoError(t, err)
	require.NoError(t, w.registerSystemFn("emit", Update, func() {
		evQueue.Emit(testutils.SimpleSystemEvent{Value: 42})
	}))

	var values []testutils.SimpleSystemEvent

	require.NoError(t, w.registerSystemFn("receive", PostUpdate, func() {
		values = append(values, evQueue.Events()...)
	}))
	w.initECS()
	w.tickECS()
	require.Equal(t, []testutils.SimpleSystemEvent{{Value: 42}}, values)
	require.Empty(t, evQueue.Events())
}

func TestWorldMethods_SystemEvents_ResetClearsInitBuffer(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	evQueue, err := w.tryRegisterSystemEvent[testutils.SimpleSystemEvent]()
	require.NoError(t, err)
	require.NoError(t, w.registerSystemFn("emit-on-init", Init, func() {
		evQueue.Emit(testutils.SimpleSystemEvent{Value: 1})
	}))

	w.initECS()
	require.Len(t, evQueue.Events(), 1)

	w.resetECS()
	require.Empty(t, evQueue.Events(), "Reset must clear buffered system events")
}

func TestWorldMethods_IterWhileMutating(t *testing.T) {
	t.Parallel()

	type fixture struct {
		*World

		a *componentStore[testutils.ComponentA]
		b *componentStore[testutils.ComponentB]
	}

	createWith := func(t *testing.T, f fixture, hasA, hasB bool, n int) {
		t.Helper()

		for range n {
			e := f.Create()
			if hasA {
				_, err := f.a.Set(e, testutils.ComponentA{})
				require.NoError(t, err)
			}

			if hasB {
				_, err := f.b.Set(e, testutils.ComponentB{})
				require.NoError(t, err)
			}
		}
	}

	type queryKind string

	const (
		qStore    queryKind = "store"
		qContains queryKind = "contains"
		qExact    queryKind = "exact"
		qAll      queryKind = "all"
	)

	cases := []struct {
		name   string
		kinds  []queryKind
		setup  func(t *testing.T, f fixture)
		mutate func(t *testing.T, f fixture, eid EntityID, first bool)
		want   []EntityID
	}{
		{
			name:  "add another component during iteration",
			kinds: []queryKind{qStore, qContains, qAll},
			setup: func(t *testing.T, f fixture) {
				createWith(t, f, true, false, 4)
				createWith(t, f, true, true, 1)
			},
			mutate: func(t *testing.T, f fixture, eid EntityID, _ bool) {
				_, err := f.b.Set(eid, testutils.ComponentB{})
				require.NoError(t, err)
			},
			want: firstIDs(0, 1, 2, 3, 4),
		},
		{
			name:  "remove another component during iteration",
			kinds: []queryKind{qStore, qContains, qAll},
			setup: func(t *testing.T, f fixture) {
				createWith(t, f, true, true, 4)
				createWith(t, f, true, false, 1)
			},
			mutate: func(t *testing.T, f fixture, eid EntityID, _ bool) {
				if f.b.Has(eid) {
					require.NoError(t, f.b.Remove(eid))
				}
			},
			want: firstIDs(0, 1, 2, 3, 4),
		},
		{
			name:  "destroy and respawn same index skips no live entity and does not yield respawn",
			kinds: []queryKind{qStore, qContains, qExact, qAll},
			setup: func(t *testing.T, f fixture) { createWith(t, f, true, false, 4) },
			mutate: func(t *testing.T, f fixture, eid EntityID, first bool) {
				if first {
					require.True(t, f.Destroy(eid))
					respawned := f.Create()
					_, err := f.a.Set(respawned, testutils.ComponentA{})
					require.NoError(t, err)
					require.Equal(t, eid.index(), respawned.index())
					require.NotEqual(t, eid, respawned)
				}
			},
			want: firstIDs(0, 1, 2, 3),
		},
		{
			name:  "destroy future entity and respawn same index is not yielded",
			kinds: []queryKind{qStore, qContains, qExact, qAll},
			setup: func(t *testing.T, f fixture) { createWith(t, f, true, false, 4) },
			mutate: func(t *testing.T, f fixture, _ EntityID, first bool) {
				if first {
					victim := newEntityID(2, firstGeneration)
					require.True(t, f.Destroy(victim))
					respawned := f.Create()
					_, err := f.a.Set(respawned, testutils.ComponentA{})
					require.NoError(t, err)
					require.Equal(t, victim.index(), respawned.index())
				}
			},
			want: firstIDs(0, 1, 3),
		},
		{
			name:  "entity that starts matching is not yielded",
			kinds: []queryKind{qStore, qContains},
			setup: func(t *testing.T, f fixture) {
				createWith(t, f, true, false, 2)
				createWith(t, f, true, true, 1)
				createWith(t, f, false, true, 1)
			},
			mutate: func(t *testing.T, f fixture, _ EntityID, first bool) {
				if first {
					_, err := f.a.Set(newEntityID(3, firstGeneration), testutils.ComponentA{})
					require.NoError(t, err)
				}
			},
			want: firstIDs(0, 1, 2),
		},
		{
			name:  "destroyed entities are not yielded",
			kinds: []queryKind{qStore, qContains, qExact, qAll},
			setup: func(t *testing.T, f fixture) { createWith(t, f, true, false, 4) },
			mutate: func(t *testing.T, f fixture, eid EntityID, first bool) {
				if !first {
					return
				}

				for _, other := range firstIDs(0, 1, 2, 3) {
					if other != eid {
						require.True(t, f.Destroy(other))
					}
				}
			},
			want: firstIDs(0),
		},
		{
			name:  "reset mid-search yields no entity from before it",
			kinds: []queryKind{qStore, qContains, qExact, qAll},
			setup: func(t *testing.T, f fixture) { createWith(t, f, true, false, 4) },
			mutate: func(_ *testing.T, f fixture, _ EntityID, first bool) {
				if first {
					f.resetECS()
				}
			},
			want: firstIDs(0),
		},
		{
			name:  "restore mid-search yields no entity from before it",
			kinds: []queryKind{qStore, qContains, qExact, qAll},
			setup: func(t *testing.T, f fixture) { createWith(t, f, true, false, 4) },
			mutate: func(t *testing.T, f fixture, _ EntityID, first bool) {
				if first {
					require.NoError(t, f.state.fromProto(&cardinalv1.WorldState{}))
				}
			},
			want: firstIDs(0),
		},
	}

	for _, tc := range cases {
		for _, kind := range tc.kinds {
			t.Run(fmt.Sprintf("%s/%s", tc.name, kind), func(t *testing.T) {
				t.Parallel()

				w := newBareWorld()
				a, err := w.tryRegisterComponent[testutils.ComponentA]()
				require.NoError(t, err)
				b, err := w.tryRegisterComponent[testutils.ComponentB]()
				require.NoError(t, err)

				f := fixture{World: w, a: a, b: b}
				tc.setup(t, f)

				var visited []EntityID

				switch kind {
				case qStore:
					for eid := range a.All() {
						require.True(t, a.Has(eid))
						visited = append(visited, eid)
						tc.mutate(t, f, eid, len(visited) == 1)
					}
				case qContains:
					spec, err := newQuerySpec(w.state, []anyComponentStore{a}, nil, false)
					require.NoError(t, err)
					spec.Iter(func(eid EntityID, _ uint32) bool {
						_, ok := spec.MatchEntity(eid)
						require.True(t, ok)

						visited = append(visited, eid)
						tc.mutate(t, f, eid, len(visited) == 1)

						return true
					})
				case qExact:
					spec, err := newQuerySpec(w.state, []anyComponentStore{a}, nil, true)
					require.NoError(t, err)
					spec.Iter(func(eid EntityID, _ uint32) bool {
						_, ok := spec.MatchEntity(eid)
						require.True(t, ok)

						visited = append(visited, eid)
						tc.mutate(t, f, eid, len(visited) == 1)

						return true
					})
				case qAll:
					spec, err := newQuerySpec(w.state, nil, nil, false)
					require.NoError(t, err)
					spec.Iter(func(eid EntityID, _ uint32) bool {
						require.True(t, w.Alive(eid))
						visited = append(visited, eid)
						tc.mutate(t, f, eid, len(visited) == 1)

						return true
					})
				}

				assert.Equal(t, tc.want, visited, "matching entities must be visited in ascending order")
				require.NoError(t, w.state.checkWorld())
			})
		}
	}
}

func TestWorldMethods_IterNested(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	a, err := w.tryRegisterComponent[testutils.ComponentA]()
	require.NoError(t, err)
	b, err := w.tryRegisterComponent[testutils.ComponentB]()
	require.NoError(t, err)

	for range 3 {
		_, err = a.Set(w.Create(), testutils.ComponentA{})
		require.NoError(t, err)
	}

	for range 2 {
		_, err = b.Set(w.Create(), testutils.ComponentB{})
		require.NoError(t, err)
	}

	for range a.All() {
		break
	}

	var outer, inner []EntityID

	for eidA := range a.All() {
		outer = append(outer, eidA)
		for eidB := range b.All() {
			inner = append(inner, eidB)
		}
	}

	assert.Equal(t, firstIDs(0, 1, 2), outer)
	assert.Equal(t, firstIDs(3, 4, 3, 4, 3, 4), inner)
}

func firstIDs(indices ...uint32) []EntityID {
	ids := make([]EntityID, len(indices))
	for i, index := range indices {
		ids[i] = newEntityID(index, firstGeneration)
	}

	return ids
}
