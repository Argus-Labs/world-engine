package cardinal_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"

	"github.com/stretchr/testify/require"
)

type safetyPos struct{ X, Y float64 }
type safetyGeneric[T any] struct{ V T }

func TestSafety_APIValidationAndGuardrails(t *testing.T) {
	t.Parallel()

	t.Run("event name collision panics across distinct types", func(t *testing.T) {
		t.Parallel()

		regA := func(w *cardinal.World) {
			type Hit struct{ Damage int }

			w.RegisterEvent[Hit]()
		}
		regB := func(w *cardinal.World) {
			type Hit struct{ Reason string }

			w.RegisterEvent[Hit]()
		}

		require.Panics(t, func() {
			cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
				regA(w)
				regB(w)
			})
		})
	})

	t.Run("unnamed generic types rejected on RegisterComponent/Command/Event", func(t *testing.T) {
		t.Parallel()

		require.Panics(t, func() {
			cardinaltest.NewTestWorld(t, func(w *cardinal.World) { w.RegisterComponent[safetyGeneric[safetyPos]]() })
		})
		require.Panics(t, func() {
			cardinaltest.NewTestWorld(t, func(w *cardinal.World) { w.RegisterCommand[safetyGeneric[safetyPos]]() })
		})
		require.Panics(t, func() {
			cardinaltest.NewTestWorld(t, func(w *cardinal.World) { w.RegisterEvent[safetyGeneric[safetyPos]]() })
		})
	})

	t.Run("unencodable command rejected at registration", func(t *testing.T) {
		t.Parallel()

		type badCmd struct{ Fn func() }

		require.Panics(t, func() {
			cardinaltest.NewTestWorld(t, func(w *cardinal.World) { w.RegisterCommand[badCmd]() })
		})
	})

	t.Run("SendToShard rejects primitive non-struct payloads", func(t *testing.T) {
		t.Parallel()

		w := cardinaltest.NewTestWorld(t, func(*cardinal.World) {})
		other := cardinal.OtherWorld{Project: "p", ShardID: "s"}

		require.Panics(t, func() { w.SendToShard(other, 42) })
		require.Panics(t, func() { w.SendToShard(other, "hello") })
	})

	t.Run("Event.SendTo panics on empty recipient", func(t *testing.T) {
		t.Parallel()

		type ping struct{ N int }

		var ev cardinal.Event[ping]

		cardinaltest.NewTestWorld(t, func(w *cardinal.World) { ev = w.RegisterEvent[ping]() })

		require.Panics(t, func() { ev.SendTo("", ping{N: 1}) })
	})

	t.Run("TestWorld detects shared slice aliasing automatically", func(t *testing.T) {
		t.Parallel()

		type bag struct{ Items []int }

		var bags cardinal.Component[bag]

		w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) { bags = w.RegisterComponent[bag]() })

		shared := []int{1, 2, 3}
		e1, e2 := w.Create(), w.Create()
		bags.Set(e1, bag{Items: shared})
		bags.Set(e2, bag{Items: shared})

		require.Panics(t, func() { w.Tick() })
	})
}
