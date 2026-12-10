// Internal oracle tests for body mass, inertia and local center of mass
// (src/body.c b2UpdateBodyMassData / b2Body_ApplyMassFromShapes).

package box2d

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	bodyOracleDT       = 1.0 / 60.0
	bodyOracleSubSteps = 4
)

func newBodyOracleWorld(t *testing.T) *World {
	t.Helper()

	def := DefaultWorldDef()
	def.Gravity = Vec2{X: 0.0, Y: -10.0}
	w := NewWorld(&def)
	t.Cleanup(w.Destroy)

	return w
}

func testBodyMassData(w *World, bodyID BodyID) MassData {
	b := w.getBodyFullID(bodyID)
	bSim := w.getBodySim(b)

	return MassData{Mass: b.mass, Center: bSim.localCenter, RotationalInertia: b.inertia}
}

// TestOracleApplyMassFromShapes checks b2Body_ApplyMassFromShapes and
// b2UpdateBodyMassData (body.c): deferred mass with updateBodyMass=false
// (upstream DeferredMassFlagSyncTest, test_world.c:537), the analytic box
// mass/inertia, zero-density shapes, and the kinematic zero-mass path.
func TestOracleApplyMassFromShapes(t *testing.T) {
	t.Parallel()

	t.Run("DeferredMassThenApply", func(t *testing.T) {
		t.Parallel()

		w := newBodyOracleWorld(t)
		bd := DefaultBodyDef()
		bd.Type = DynamicBody
		body := w.CreateBody(&bd)

		box := MakeBox(0.5, 0.5)
		sd := DefaultShapeDef()
		sd.UpdateBodyMass = false
		w.CreatePolygonShape(body, &sd, &box)

		// No automatic mass update: the shapeless-body mass (zero) remains.
		require.InDelta(t, 0.0, w.BodyMass(body), 0.0)

		w.ApplyBodyMassFromShapes(body)

		// geometry.c b2ComputePolygonMass for a centered 1x1 box, density 1:
		// m = 1, I = m*(w^2 + h^2)/12 = 1/6 about the centroid.
		md := testBodyMassData(w, body)
		require.InDelta(t, 1.0, w.BodyMass(body), 1e-9)
		require.InDelta(t, 1.0, md.Mass, 1e-9)
		require.InDelta(t, 1.0/6.0, md.RotationalInertia, 1e-9)
		require.InDelta(t, 0.0, md.Center.X, 1e-12)
		require.InDelta(t, 0.0, md.Center.Y, 1e-12)

		w.Step(bodyOracleDT, bodyOracleSubSteps)
	})

	t.Run("ZeroDensityShapeIsSkipped", func(t *testing.T) {
		t.Parallel()

		w := newBodyOracleWorld(t)
		bd := DefaultBodyDef()
		bd.Type = DynamicBody
		body := w.CreateBody(&bd)

		box := MakeBox(0.5, 0.5)
		sd := DefaultShapeDef()
		w.CreatePolygonShape(body, &sd, &box)

		// body.c b2UpdateBodyMassData skips shapes with zero density.
		zeroSd := DefaultShapeDef()
		zeroSd.Density = 0.0
		circle := Circle{Center: Vec2{X: 2.0, Y: 0.0}, Radius: 0.5}
		w.CreateCircleShape(body, &zeroSd, &circle)

		md := testBodyMassData(w, body)
		require.InDelta(t, 1.0, w.BodyMass(body), 1e-9)
		require.InDelta(t, 0.0, md.Center.X, 1e-12)
	})

	t.Run("KinematicHasZeroMass", func(t *testing.T) {
		t.Parallel()

		w := newBodyOracleWorld(t)
		bd := DefaultBodyDef()
		bd.Type = KinematicBody
		body := w.CreateBody(&bd)

		circle := Circle{Center: Vec2Zero, Radius: 0.5}
		sd := DefaultShapeDef()
		w.CreateCircleShape(body, &sd, &circle)

		// body.c:716-736: non-dynamic bodies keep zero mass and inertia.
		w.ApplyBodyMassFromShapes(body)

		md := testBodyMassData(w, body)
		require.InDelta(t, 0.0, w.BodyMass(body), 0.0)
		require.InDelta(t, 0.0, md.RotationalInertia, 0.0)
	})
}

// TestOracleKinematicAndStaticSemantics encodes the docs body-type contracts
// (docs/simulation.md "Body types"): static and kinematic bodies store zero
// mass and inertia, static bodies never gain velocity, and kinematic bodies
// move by their velocity while ignoring gravity, forces and impulses
// (solver.c:99: gravity needs invMass > 0; body.c force/impulse setters
// early-out for non-dynamic bodies).
func TestOracleKinematicAndStaticSemantics(t *testing.T) {
	t.Parallel()

	w := newBodyOracleWorld(t)

	sbd := DefaultBodyDef()
	staticBody := w.CreateBody(&sbd)
	require.InDelta(t, 0.0, w.BodyMass(staticBody), 0.0)
	w.SetBodyLinearVelocity(staticBody, Vec2{X: 1.0, Y: 1.0})
	require.InDelta(t, 0.0, w.BodyLinearVelocity(staticBody).X, 0.0)

	kbd := DefaultBodyDef()
	kbd.Type = KinematicBody
	kbd.Position = Vec2{X: 0.0, Y: 5.0}
	kin := w.CreateBody(&kbd)
	circle := Circle{Center: Vec2Zero, Radius: 0.5}
	sd := DefaultShapeDef()
	w.CreateCircleShape(kin, &sd, &circle)

	kinMass := testBodyMassData(w, kin)
	require.InDelta(t, 0.0, w.BodyMass(kin), 0.0)
	require.InDelta(t, 0.0, kinMass.RotationalInertia, 0.0)

	w.SetBodyLinearVelocity(kin, Vec2{X: 2.0, Y: 0.0})
	w.ApplyBodyForceToCenter(kin, Vec2{X: 100.0, Y: 100.0}, true)
	w.ApplyBodyLinearImpulseToCenter(kin, Vec2{X: 100.0, Y: 100.0}, true)
	w.ApplyBodyAngularImpulse(kin, 50.0, true)

	for range 60 {
		w.Step(bodyOracleDT, bodyOracleSubSteps)
	}

	// Velocity is untouched by gravity/forces; x advances by v*t = 2.
	vel := w.BodyLinearVelocity(kin)
	require.InDelta(t, 2.0, vel.X, 1e-12)
	require.InDelta(t, 0.0, vel.Y, 1e-12)
	require.InDelta(t, 0.0, w.BodyAngularVelocity(kin), 1e-12)
	pos := w.BodyPosition(kin)
	require.InDelta(t, 2.0, pos.X, 1e-9)
	require.InDelta(t, 5.0, pos.Y, 1e-9)
}
