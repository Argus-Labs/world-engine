package physics2d_test

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/require"
)

// spawnTouchingCirclePair creates two overlapping circles 0.9 apart on the X axis and returns each
// entity's position. reverse mirrors the scene; staticFirst makes the first-created body static.
// Mirroring and swapping body types change Box2D's internal shape order relative to EntityID order,
// so at least one variant reports the raw contact with shape A on the larger EntityID.
func spawnTouchingCirclePair(
	w *cardinal.TestWorld, reverse, staticFirst bool,
) (map[cardinal.EntityID]physics.Vec2, cardinal.EntityID) {
	positions := make(map[cardinal.EntityID]physics.Vec2, 2)

	var first cardinal.EntityID

	for i := range 2 {
		x := float64(i) * 0.9
		if reverse {
			x = 0.9 - x
		}

		bodyType := physics.BodyTypeDynamic
		if (i == 0) == staticFirst {
			bodyType = physics.BodyTypeStatic
		}

		row := w.Create[spawnArchetype]()
		row.Set(physics.Transform2D{Position: physics.Vec2{X: x}})
		row.Set(physics.Velocity2D{})
		row.Set(newRigid(bodyType, circleColliderShapes()...))

		positions[row.ID()] = physics.Vec2{X: x}
		if i == 0 {
			first = row.ID()
		}
	}

	return positions, first
}

// requireNormalFromAToB asserts the payload's normal points from its reported EntityA toward its
// reported EntityB, which is the documented Box2D manifold convention.
func requireNormalFromAToB(
	t *testing.T, positions map[cardinal.EntityID]physics.Vec2, p physics.ContactEventPayload,
) {
	t.Helper()

	require.True(t, p.NormalValid, "normal must be valid")

	a, b := positions[p.EntityA], positions[p.EntityB]
	dot := p.Normal.X*(b.X-a.X) + p.Normal.Y*(b.Y-a.Y)
	require.Positive(t, dot,
		"normal %v must point from EntityA %v at %v to EntityB %v at %v", p.Normal, p.EntityA, a, p.EntityB, b)
}

// TestContactBeginNormalPointsFromAToB covers Begin events from the post-rebuild diff (the first
// tick, which gathers live contacts and normalizes pair order) and from an ordinary step (the
// control, which emits Box2D's raw order unchanged).
func TestContactBeginNormalPointsFromAToB(t *testing.T) {
	t.Parallel()

	for _, ordinaryStep := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			for _, staticFirst := range []bool{false, true} {
				name := fmt.Sprintf("ordinaryStep=%t/reverse=%t/staticFirst=%t", ordinaryStep, reverse, staticFirst)
				t.Run(name, func(t *testing.T) {
					t.Parallel()

					w, _ := makeWorld(t, physics.Vec2{}, nil)
					if ordinaryStep {
						w.Tick() // Consume the one-time post-rebuild diff before the pair exists.
					}

					positions, _ := spawnTouchingCirclePair(w, reverse, staticFirst)
					w.Tick()

					begins := w.Emitted[physics.ContactBeginEvent]()
					require.Len(t, begins, 1)
					requireNormalFromAToB(t, positions, begins[0].ContactEventPayload)
				})
			}
		}
	}
}

// TestContactEndNormalPointsFromAToBAfterRemoval covers the End synthesized from the cached pair
// when an entity is destroyed while touching. The cached pair uses normalized entity order, so its
// normal must be oriented to match that order rather than Box2D's raw shape order.
func TestContactEndNormalPointsFromAToBAfterRemoval(t *testing.T) {
	t.Parallel()

	for _, reverse := range []bool{false, true} {
		for _, staticFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("reverse=%t/staticFirst=%t", reverse, staticFirst), func(t *testing.T) {
				t.Parallel()

				w, _ := makeWorld(t, physics.Vec2{}, nil)
				w.Tick() // Consume the one-time post-rebuild diff so Begin comes from an ordinary step.

				positions, victim := spawnTouchingCirclePair(w, reverse, staticFirst)
				w.Tick()

				begins := w.Emitted[physics.ContactBeginEvent]()
				require.Len(t, begins, 1)
				requireNormalFromAToB(t, positions, begins[0].ContactEventPayload)

				require.True(t, w.Entity(victim).Destroy())
				w.Tick()

				ends := w.Emitted[physics.ContactEndEvent]()
				require.Len(t, ends, 1)
				requireNormalFromAToB(t, positions, ends[0].ContactEventPayload)
			})
		}
	}
}
