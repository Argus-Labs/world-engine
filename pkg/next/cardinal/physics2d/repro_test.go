package physics2d_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// TestReproUntrackedVelocityRelease guards parity between the sync of a live world and a rebuild
// when a body leaves a type whose velocity Box2D does not hold (Manual or Static) for a simulated
// type (Dynamic or Kinematic) without its Velocity2D being rewritten in the same tick: the
// velocity that sat in the table all along has to reach Box2D at the release.
func TestReproUntrackedVelocityRelease(t *testing.T) {
	t.Parallel()

	t.Run("linear_displacement", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name          string
			fromType      physics.BodyType
			toType        physics.BodyType
			fixedRotation bool
			vx            float64
		}{
			{"manual_to_dynamic", physics.BodyTypeManual, physics.BodyTypeDynamic, false, 7.0},
			{"manual_to_dynamic_fixed_rot", physics.BodyTypeManual, physics.BodyTypeDynamic, true, 7.0},
			{"manual_to_kinematic", physics.BodyTypeManual, physics.BodyTypeKinematic, false, 5.0},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				const releaseTick, checkTick = 20, 60

				wantX := tc.vx * float64(checkTick-releaseTick) / tickRate

				mk := func(bt physics.BodyType) physics.PhysicsBody2D {
					pb := physics.NewPhysicsBody2D(bt, box(0.5, 0.5))
					pb.GravityScale = 0
					pb.FixedRotation = tc.fixedRotation

					return pb
				}

				h := newWorld(t, withZeroGravity())
				released := h.spawnMoving("released", 0, 10, tc.vx, 0, mk(tc.fromType))

				h.tickN(releaseTick)
				require.InDelta(t, 0, h.pos(released).X, 0, "a manual body does not move by its Velocity2D")

				h.editBody(released, func(pb *physics.PhysicsBody2D) { pb.BodyType = tc.toType })
				control := h.spawnMoving("control", 0, 5, tc.vx, 0, mk(tc.toType))

				h.tickN(checkTick - releaseTick)
				// Both moved at a constant velocity for the same ticks: less than one tick's travel
				// apart, and in fact at the same place.
				assert.InDelta(t, wantX, h.pos(control).X, 0.1)
				assert.InDelta(t, h.pos(control).X, h.pos(released).X, 0.1)
				assert.InDelta(t, h.pos(control).X, h.pos(released).X, 1e-9,
					"the released body moves from the tick of its release, as the control does")
			})
		}
	})

	t.Run("manual_to_dynamic_angular", func(t *testing.T) {
		t.Parallel()

		const (
			releaseTick, checkTick = 20, 60
			av                     = 1.0
		)

		wantRot := av * float64(checkTick-releaseTick) / tickRate

		mk := func(bt physics.BodyType) physics.PhysicsBody2D {
			pb := physics.NewPhysicsBody2D(bt, circle(0.5))
			pb.SleepingAllowed = false

			return pb
		}

		h := newWorld(t, withZeroGravity())
		released := h.spawnSpinning("released", 0, 10, av, mk(physics.BodyTypeManual))

		h.tickN(releaseTick)
		require.InDelta(t, 0, h.rot(released), 0, "a manual body does not turn by its Velocity2D")

		h.editBody(released, func(pb *physics.PhysicsBody2D) { pb.BodyType = physics.BodyTypeDynamic })
		control := h.spawnSpinning("control", 0, 5, av, mk(physics.BodyTypeDynamic))

		h.tickN(checkTick - releaseTick)
		// The angle read back is exact, so what is left is Box2D's integrator: a few millionths of
		// a radian over these 160 sub-steps. The two bodies turn through the same steps.
		assert.InDelta(t, wantRot, h.rot(control), 1e-4)
		assert.InDelta(t, h.rot(control), h.rot(released), 1e-9)
	})

	t.Run("parity_vs_reset_rebuild", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name     string
			fromType physics.BodyType
		}{
			{"manual_to_dynamic", physics.BodyTypeManual},
			{"static_to_dynamic", physics.BodyTypeStatic},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				const vx = 7.0

				mk := func(bt physics.BodyType) physics.PhysicsBody2D {
					pb := physics.NewPhysicsBody2D(bt, box(0.5, 0.5))
					pb.SleepingAllowed = false

					return pb
				}

				h := newWorld(t, withZeroGravity())
				released := h.spawnMoving("released", 0, 10, vx, 0, mk(tc.fromType))

				h.tickN(20)
				require.InDelta(t, 0, miscEngineBodyOf(h, released).Linear.X, 0,
					"Box2D holds no velocity for a static or manual body")

				h.editBody(released, func(pb *physics.PhysicsBody2D) { pb.BodyType = physics.BodyTypeDynamic })
				control := h.spawnMoving("control", 0, 5, vx, 0, mk(physics.BodyTypeDynamic))

				requireParity := func(phase string) {
					t.Helper()

					engine := miscEngineBodies(h, control, released)
					require.True(t, engine[0].Exists, "%s: control has no Box2D body", phase)
					require.True(t, engine[1].Exists, "%s: released has no Box2D body", phase)

					assert.InDelta(t, vx, engine[0].Linear.X, 0.01, phase)
					assert.InDelta(t, vx, engine[1].Linear.X, 0.01, phase)
					assert.InDelta(t, engine[0].Linear.X, engine[1].Linear.X, 0.01, phase)
				}

				h.tickN(5)
				requireParity("after the release")

				h.invalidate()
				h.tickN(5)
				requireParity("after a rebuild")
			})
		}
	})
}
