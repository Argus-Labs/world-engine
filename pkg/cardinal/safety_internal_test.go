package cardinal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type safetyPos struct{ X, Y float64 }
type safetyGeneric[T any] struct{ V T }

func TestSafety_APIValidationAndGuardrails(t *testing.T) {
	t.Parallel()

	t.Run("event name collision panics across distinct types", func(t *testing.T) {
		t.Parallel()

		regA := func(w *World) {
			type Hit struct{ Damage int }

			w.RegisterEvent[Hit]()
		}
		regB := func(w *World) {
			type Hit struct{ Reason string }

			w.RegisterEvent[Hit]()
		}

		require.Panics(t, func() {
			NewTestWorld(t, func(w *World) {
				regA(w)
				regB(w)
			})
		})
	})

	t.Run("unnamed generic types rejected on RegisterComponent/Command/Event", func(t *testing.T) {
		t.Parallel()

		require.Panics(t, func() {
			NewTestWorld(t, func(w *World) { w.RegisterComponent[safetyGeneric[safetyPos]]() })
		})
		require.Panics(t, func() {
			NewTestWorld(t, func(w *World) { w.RegisterCommand[safetyGeneric[safetyPos]]() })
		})
		require.Panics(t, func() {
			NewTestWorld(t, func(w *World) { w.RegisterEvent[safetyGeneric[safetyPos]]() })
		})
	})

	t.Run("unencodable command rejected at registration", func(t *testing.T) {
		t.Parallel()

		type badCmd struct{ Fn func() }

		require.Panics(t, func() {
			NewTestWorld(t, func(w *World) { w.RegisterCommand[badCmd]() })
		})
	})

	t.Run("SendToShard rejects primitive non-struct payloads", func(t *testing.T) {
		t.Parallel()

		w := NewTestWorld(t, func(*World) {})
		other := OtherWorld{Project: "p", ShardID: "s"}

		require.Panics(t, func() { w.SendToShard(other, 42) })
		require.Panics(t, func() { w.SendToShard(other, "hello") })
	})

	t.Run("Event.SendTo panics on empty recipient", func(t *testing.T) {
		t.Parallel()

		type ping struct{ N int }

		var ev Event[ping]

		NewTestWorld(t, func(w *World) { ev = w.RegisterEvent[ping]() })

		require.Panics(t, func() { ev.SendTo("", ping{N: 1}) })
	})

	t.Run("WithName distinguishes closures from the same factory", func(t *testing.T) {
		t.Parallel()

		factory := func(counter *int) func(*World) {
			return func(*World) { *counter++ }
		}

		var a, b int

		w := NewTestWorld(t, func(w *World) {
			w.AddSystem(factory(&a), WithName("counter-a"))
			w.AddSystem(factory(&b), WithName("counter-b"))
		})

		var names []string

		for _, sched := range w.world.Schedules() {
			for _, sys := range sched.Systems {
				names = append(names, sys.Name)
			}
		}

		assert.Equal(t, []string{"counter-a", "counter-b"}, names)

		w.Tick()
		assert.Equal(t, 1, a)
		assert.Equal(t, 1, b)
	})

	t.Run("TestWorld detects shared slice aliasing automatically", func(t *testing.T) {
		t.Parallel()

		type bag struct{ Items []int }

		var bags Component[bag]

		w := NewTestWorld(t, func(w *World) { bags = w.RegisterComponent[bag]() })

		shared := []int{1, 2, 3}
		e1, e2 := w.Create(), w.Create()
		bags.Set(e1, bag{Items: shared})
		bags.Set(e2, bag{Items: shared})

		require.Panics(t, func() { w.Tick() })
	})
}
