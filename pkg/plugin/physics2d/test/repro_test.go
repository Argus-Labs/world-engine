package physics2d_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReproUntrackedVelocityRelease guards parity between ReconcileFromECS and FullRebuildFromECS
// when a body transitions out of an untracked-velocity type (Manual or Static) into a simulated
// type (Dynamic or Kinematic) without rewriting Velocity2D in the same tick.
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

				var released cardinal.EntityID

				h := newWorld(t, withZeroGravity(), withInit(func(h *worldHelper) {
					released = h.spawnMoving("released", 0, 10, tc.vx, 0, mk(tc.fromType))
				}))

				h.tickN(releaseTick)
				h.editBody(released, func(pb *physics.PhysicsBody2D) { pb.BodyType = tc.toType })
				control := h.spawnMoving("control", 0, 5, tc.vx, 0, mk(tc.toType))

				h.tickN(checkTick - releaseTick)
				assert.InDelta(t, wantX, h.pos(control).X, 0.1)
				assert.InDelta(t, h.pos(control).X, h.pos(released).X, 0.1)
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

		var released cardinal.EntityID

		h := newWorld(t, withZeroGravity(), withInit(func(h *worldHelper) {
			released = h.spawnSpinning("released", 0, 10, av, mk(physics.BodyTypeManual))
		}))

		h.tickN(releaseTick)
		h.editBody(released, func(pb *physics.PhysicsBody2D) { pb.BodyType = physics.BodyTypeDynamic })
		control := h.spawnSpinning("control", 0, 5, av, mk(physics.BodyTypeDynamic))

		h.tickN(checkTick - releaseTick)
		assert.InDelta(t, wantRot, h.rot(control), 0.01)
		assert.InDelta(t, h.rot(control), h.rot(released), 0.01)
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

				var released cardinal.EntityID

				h := newWorld(t, withZeroGravity(), withInit(func(h *worldHelper) {
					released = h.spawnMoving("released", 0, 10, vx, 0, mk(tc.fromType))
				}))

				engVelX := func(id cardinal.EntityID) float64 {
					bodyID, ok := h.p.BodyID(id)
					require.True(t, ok, "entity %v has no engine body", id)

					return h.p.Engine().BodyLinearVelocity(bodyID).X
				}

				h.tickN(20)
				h.editBody(released, func(pb *physics.PhysicsBody2D) { pb.BodyType = physics.BodyTypeDynamic })
				control := h.spawnMoving("control", 0, 5, vx, 0, mk(physics.BodyTypeDynamic))

				h.tickN(5)
				assert.InDelta(t, vx, engVelX(control), 0.01)
				assert.InDelta(t, vx, engVelX(released), 0.01)
				assert.InDelta(t, engVelX(control), engVelX(released), 0.01)

				h.p.Reset()
				h.tickN(5)
				assert.InDelta(t, vx, engVelX(control), 0.01)
				assert.InDelta(t, vx, engVelX(released), 0.01)
				assert.InDelta(t, engVelX(control), engVelX(released), 0.01)
			})
		}
	})
}
