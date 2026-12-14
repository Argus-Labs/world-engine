// Behavior tests for the float64 port of Box2D v3.2.0 joints (stage E8):
// CRUD across all joint types, distance joint (rigid/spring/limit/motor),
// revolute joint (pendulum/limit/motor/reactions), b2Body_SetType, sleeping
// with joints, joint events, collide-connected toggling and cross-world
// determinism.

package box2d_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
)

const (
	jointTimeStep = 1.0 / 60.0
	// Documented accuracy of b2Atan2 (~0.0023 degrees).
	jointAtan2Tolerance = 0.0023 * math.Pi / 180.0
)

// jointTestWorld creates a world with the given gravity.
func jointTestWorld(gravity box2d.Vec2) *box2d.World {
	def := box2d.DefaultWorldDef()
	def.Gravity = gravity

	return box2d.NewWorld(&def)
}

// jointTestBoxBody creates a body carrying one 0.5x0.5 box (density 1, mass 0.25).
func jointTestBoxBody(
	w *box2d.World,
	bodyType box2d.BodyType,
	pos box2d.Vec2,
	rot box2d.Rot,
) box2d.BodyID {
	bd := box2d.DefaultBodyDef()
	bd.Type = bodyType
	bd.Position = pos
	bd.Rotation = rot
	bodyID := w.CreateBody(&bd)

	sd := box2d.DefaultShapeDef()
	box := box2d.MakeBox(0.25, 0.25)
	w.CreatePolygonShape(bodyID, &sd, &box)

	return bodyID
}

// jointTestCircleBody creates a dynamic circle body (radius 0.25, density 1).
func jointTestCircleBody(w *box2d.World, pos box2d.Vec2) box2d.BodyID {
	bd := box2d.DefaultBodyDef()
	bd.Type = box2d.DynamicBody
	bd.Position = pos
	bodyID := w.CreateBody(&bd)

	circle := box2d.Circle{Center: box2d.Vec2Zero, Radius: 0.25}
	sd := box2d.DefaultShapeDef()
	w.CreateCircleShape(bodyID, &sd, &circle)

	return bodyID
}

// jointTestStaticBody creates a static body with no shapes.
func jointTestStaticBody(w *box2d.World, pos box2d.Vec2) box2d.BodyID {
	bd := box2d.DefaultBodyDef()
	bd.Position = pos

	return w.CreateBody(&bd)
}

func TestJointCRUDAllTypes(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	bodyA := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: 0.0})
	bodyB := jointTestCircleBody(w, box2d.Vec2{X: 1.0, Y: 0.0})

	makeBase := func(userData uint64) box2d.JointDef {
		dd := box2d.DefaultDistanceJointDef()
		base := dd.Base
		base.BodyIDA = bodyA
		base.BodyIDB = bodyB
		base.UserData = userData

		return base
	}

	var (
		jointIDs  []box2d.JointID
		wantTypes []box2d.JointType
	)

	{
		def := box2d.DefaultDistanceJointDef()
		def.Base = makeBase(1)
		jointIDs = append(jointIDs, w.CreateDistanceJoint(&def))
		wantTypes = append(wantTypes, box2d.DistanceJoint)
	}
	{
		def := box2d.DefaultMotorJointDef()
		def.Base = makeBase(2)
		jointIDs = append(jointIDs, w.CreateMotorJoint(&def))
		wantTypes = append(wantTypes, box2d.MotorJoint)
	}
	{
		def := box2d.DefaultFilterJointDef()
		def.Base = makeBase(3)
		jointIDs = append(jointIDs, w.CreateFilterJoint(&def))
		wantTypes = append(wantTypes, box2d.FilterJoint)
	}
	{
		def := box2d.DefaultPrismaticJointDef()
		def.Base = makeBase(4)
		jointIDs = append(jointIDs, w.CreatePrismaticJoint(&def))
		wantTypes = append(wantTypes, box2d.PrismaticJoint)
	}
	{
		def := box2d.DefaultRevoluteJointDef()
		def.Base = makeBase(5)
		jointIDs = append(jointIDs, w.CreateRevoluteJoint(&def))
		wantTypes = append(wantTypes, box2d.RevoluteJoint)
	}
	{
		def := box2d.DefaultWeldJointDef()
		def.Base = makeBase(6)
		jointIDs = append(jointIDs, w.CreateWeldJoint(&def))
		wantTypes = append(wantTypes, box2d.WeldJoint)
	}
	{
		def := box2d.DefaultWheelJointDef()
		def.Base = makeBase(7)
		jointIDs = append(jointIDs, w.CreateWheelJoint(&def))
		wantTypes = append(wantTypes, box2d.WheelJoint)
	}

	require.Equal(t, 7, w.BodyJointCount(bodyA))
	require.Equal(t, 7, w.BodyJointCount(bodyB))
	require.Equal(t, 7, w.Counters().JointCount)

	jointArray := make([]box2d.JointID, 8)
	require.Equal(t, 7, w.BodyJoints(bodyA, jointArray))

	for i, jointID := range jointIDs {
		require.True(t, w.IsJointValid(jointID))
		require.Equal(t, wantTypes[i], w.JointType(jointID))
		require.Equal(t, bodyA, w.JointBodyA(jointID))
		require.Equal(t, bodyB, w.JointBodyB(jointID))
		require.Equal(t, uint64(i+1), w.JointUserData(jointID))

		w.SetJointUserData(jointID, uint64(100+i))
		require.Equal(t, uint64(100+i), w.JointUserData(jointID))

		// Base tuning accessors work for every type.
		w.SetJointForceThreshold(jointID, 10.0)
		require.InDelta(t, 10.0, w.JointForceThreshold(jointID), 0)
		w.SetJointTorqueThreshold(jointID, 20.0)
		require.InDelta(t, 20.0, w.JointTorqueThreshold(jointID), 0)
		w.SetJointConstraintTuning(jointID, 30.0, 3.0)
		hertz, damping := w.JointConstraintTuning(jointID)
		require.InDelta(t, 30.0, hertz, 0)
		require.InDelta(t, 3.0, damping, 0)

		frame := box2d.Transform{P: box2d.Vec2{X: 0.5, Y: 0.25}, Q: box2d.RotIdentity}
		w.SetJointLocalFrameA(jointID, frame)
		require.Equal(t, frame, w.JointLocalFrameA(jointID))
		w.SetJointLocalFrameB(jointID, frame)
		require.Equal(t, frame, w.JointLocalFrameB(jointID))
	}

	// NOTE: no Step here — motor/prismatic/weld/wheel joints are E9
	// placeholders whose prepare functions panic.

	for _, jointID := range jointIDs {
		w.DestroyJoint(jointID, true)
		require.False(t, w.IsJointValid(jointID))
	}

	require.Equal(t, 0, w.BodyJointCount(bodyA))
	require.Equal(t, 0, w.BodyJointCount(bodyB))
	require.Equal(t, 0, w.Counters().JointCount)

	// The world still steps after all placeholders are gone.
	w.Step(jointTimeStep, 4)
}

func TestDestroyBodyDestroysJoints(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	bodyA := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: 0.0})
	bodyB := jointTestCircleBody(w, box2d.Vec2{X: 1.0, Y: 0.0})
	bodyC := jointTestCircleBody(w, box2d.Vec2{X: 2.0, Y: 0.0})

	def1 := box2d.DefaultDistanceJointDef()
	def1.Base.BodyIDA = bodyA
	def1.Base.BodyIDB = bodyB
	joint1 := w.CreateDistanceJoint(&def1)

	def2 := box2d.DefaultDistanceJointDef()
	def2.Base.BodyIDA = bodyB
	def2.Base.BodyIDB = bodyC
	joint2 := w.CreateDistanceJoint(&def2)

	require.Equal(t, 2, w.BodyJointCount(bodyB))

	w.DestroyBody(bodyB)

	require.False(t, w.IsJointValid(joint1))
	require.False(t, w.IsJointValid(joint2))
	require.Equal(t, 0, w.BodyJointCount(bodyA))
	require.Equal(t, 0, w.BodyJointCount(bodyC))
	require.Equal(t, 0, w.Counters().JointCount)

	w.Step(jointTimeStep, 4)
}

func TestJointCollideConnectedTogglesContacts(t *testing.T) {
	w := jointTestWorld(box2d.Vec2Zero)
	defer w.Destroy()

	// Two overlapping circles.
	bodyA := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: 0.0})
	bodyB := jointTestCircleBody(w, box2d.Vec2{X: 0.3, Y: 0.0})

	def := box2d.DefaultDistanceJointDef()
	def.Base.BodyIDA = bodyA
	def.Base.BodyIDB = bodyB
	def.Length = 0.3
	def.Base.CollideConnected = false
	jointID := w.CreateDistanceJoint(&def)
	require.False(t, w.JointCollideConnected(jointID))

	w.Step(jointTimeStep, 4)
	require.Equal(t, 0, w.BodyContactCapacity(bodyA))

	// Enabling collision buffers broad-phase moves; the next step creates the
	// contact pair between the connected bodies.
	w.SetJointCollideConnected(jointID, true)
	require.True(t, w.JointCollideConnected(jointID))
	w.Step(jointTimeStep, 4)
	require.Positive(t, w.BodyContactCapacity(bodyA))

	// Disabling collision destroys the contacts immediately.
	w.SetJointCollideConnected(jointID, false)
	require.Equal(t, 0, w.BodyContactCapacity(bodyA))
	w.Step(jointTimeStep, 4)
	require.Equal(t, 0, w.BodyContactCapacity(bodyA))
}

func TestDistanceJointRigid(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	bodyA := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: 0.0})
	bodyB := jointTestCircleBody(w, box2d.Vec2{X: 1.0, Y: 0.0})

	// Small relative velocity so the constraint actually works.
	w.SetBodyLinearVelocity(bodyB, box2d.Vec2{X: 0.0, Y: 1.0})

	def := box2d.DefaultDistanceJointDef()
	def.Base.BodyIDA = bodyA
	def.Base.BodyIDB = bodyB
	def.Length = 1.0
	jointID := w.CreateDistanceJoint(&def)

	require.InDelta(t, 1.0, w.DistanceJointCurrentLength(jointID), 1e-12)
	require.InDelta(t, 1.0, w.DistanceJointLength(jointID), 0)

	for range 120 {
		w.Step(jointTimeStep, 4)
	}

	pA := w.BodyPosition(bodyA)
	pB := w.BodyPosition(bodyB)
	dist := box2d.Distance(pA, pB)
	require.InDelta(t, 1.0, dist, 1e-3)
	require.InDelta(t, dist, w.DistanceJointCurrentLength(jointID), 1e-12)
}

func TestDistanceJointSpring(t *testing.T) {
	w := jointTestWorld(box2d.Vec2Zero)
	defer w.Destroy()

	anchor := jointTestStaticBody(w, box2d.Vec2{X: 0.0, Y: 0.0})
	body := jointTestCircleBody(w, box2d.Vec2{X: 1.5, Y: 0.0})

	def := box2d.DefaultDistanceJointDef()
	def.Base.BodyIDA = anchor
	def.Base.BodyIDB = body
	def.Length = 1.0
	def.EnableSpring = true
	def.Hertz = 2.0
	def.DampingRatio = 0.1
	jointID := w.CreateDistanceJoint(&def)
	require.True(t, w.IsDistanceJointSpringEnabled(jointID))
	require.InDelta(t, 2.0, w.DistanceJointSpringHertz(jointID), 0)
	require.InDelta(t, 0.1, w.DistanceJointSpringDampingRatio(jointID), 0)

	// The spring must overshoot below the rest length (oscillation) ...
	minLength := 1.5

	for range 120 {
		w.Step(jointTimeStep, 4)
		minLength = math.Min(minLength, w.DistanceJointCurrentLength(jointID))
	}

	require.Less(t, minLength, 0.99)

	// ... and settle near the rest length.
	for range 600 {
		w.Step(jointTimeStep, 4)
	}

	require.InDelta(t, 1.0, w.DistanceJointCurrentLength(jointID), 0.02)
	require.Less(t, box2d.Length(w.BodyLinearVelocity(body)), 0.05)
}

func TestDistanceJointLimit(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	anchor := jointTestStaticBody(w, box2d.Vec2{X: 0.0, Y: 0.0})
	body := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: -1.0})

	// Weak spring so gravity stretches the joint into the limit.
	def := box2d.DefaultDistanceJointDef()
	def.Base.BodyIDA = anchor
	def.Base.BodyIDB = body
	def.Length = 1.0
	def.EnableSpring = true
	def.Hertz = 0.5
	def.DampingRatio = 0.5
	def.EnableLimit = true
	def.MinLength = 0.5
	def.MaxLength = 1.2
	jointID := w.CreateDistanceJoint(&def)
	require.True(t, w.IsDistanceJointLimitEnabled(jointID))
	require.InDelta(t, 0.5, w.DistanceJointMinLength(jointID), 0)
	require.InDelta(t, 1.2, w.DistanceJointMaxLength(jointID), 0)

	maxLength := 0.0

	for range 240 {
		w.Step(jointTimeStep, 4)
		maxLength = math.Max(maxLength, w.DistanceJointCurrentLength(jointID))
	}

	// The limit clamps the stretch (small tolerance for the soft solver).
	require.Less(t, maxLength, 1.2+0.01)
	require.InDelta(t, 1.2, w.DistanceJointCurrentLength(jointID), 0.01)
}

func TestDistanceJointMotor(t *testing.T) {
	w := jointTestWorld(box2d.Vec2Zero)
	defer w.Destroy()

	anchor := jointTestStaticBody(w, box2d.Vec2{X: 0.0, Y: 0.0})
	body := jointTestCircleBody(w, box2d.Vec2{X: 1.0, Y: 0.0})

	def := box2d.DefaultDistanceJointDef()
	def.Base.BodyIDA = anchor
	def.Base.BodyIDB = body
	def.Length = 1.0
	// The motor only runs on the soft path: spring enabled with zero hertz.
	def.EnableSpring = true
	def.Hertz = 0.0
	def.EnableMotor = true
	def.MotorSpeed = 0.5
	def.MaxMotorForce = 1000.0
	jointID := w.CreateDistanceJoint(&def)
	require.True(t, w.IsDistanceJointMotorEnabled(jointID))
	require.InDelta(t, 0.5, w.DistanceJointMotorSpeed(jointID), 0)
	require.InDelta(t, 1000.0, w.DistanceJointMaxMotorForce(jointID), 0)

	for range 60 {
		w.Step(jointTimeStep, 4)
	}

	// The motor drives the length change to motorSpeed within a band.
	speed := box2d.Length(w.BodyLinearVelocity(body))
	require.InDelta(t, 0.5, speed, 0.05)
	require.InDelta(t, 1.5, w.DistanceJointCurrentLength(jointID), 0.1)
	require.True(t, box2d.IsValidFloat(w.DistanceJointMotorForce(jointID)))
}

// jointTestHangingDistance builds a loaded rigid distance joint carrying
// gravity tension so its stored constraint impulse is non-zero.
func jointTestHangingDistance(t *testing.T) (*box2d.World, box2d.JointID) {
	t.Helper()

	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	t.Cleanup(w.Destroy)

	anchor := jointTestBoxBody(w, box2d.StaticBody, box2d.Vec2Zero, box2d.RotIdentity)
	load := jointTestBoxBody(w, box2d.DynamicBody, box2d.Vec2{X: 0.0, Y: -1.0}, box2d.RotIdentity)

	def := box2d.DefaultDistanceJointDef()
	def.Base.BodyIDA = anchor
	def.Base.BodyIDB = load
	def.Length = 1.0
	jointID := w.CreateDistanceJoint(&def)

	for range 20 {
		w.Step(jointTimeStep, 4)
	}

	return w, jointID
}

func TestDistanceJointAccessors(t *testing.T) {
	t.Parallel()

	t.Run("SetLengthClampsToLinearSlopAndHuge", func(t *testing.T) {
		t.Parallel()

		w := jointTestWorld(box2d.Vec2Zero)
		t.Cleanup(w.Destroy)

		anchor := jointTestBoxBody(w, box2d.StaticBody, box2d.Vec2Zero, box2d.RotIdentity)
		load := jointTestBoxBody(w, box2d.DynamicBody, box2d.Vec2{X: 2.0, Y: 0.0}, box2d.RotIdentity)
		def := box2d.DefaultDistanceJointDef()
		def.Base.BodyIDA = anchor
		def.Base.BodyIDB = load
		jointID := w.CreateDistanceJoint(&def)

		w.SetDistanceJointLength(jointID, -5.0)
		require.InDelta(t, box2d.LinearSlop, w.DistanceJointLength(jointID), 0)

		w.SetDistanceJointLength(jointID, 0.0)
		require.InDelta(t, box2d.LinearSlop, w.DistanceJointLength(jointID), 0)

		w.SetDistanceJointLength(jointID, 4.0*box2d.Huge)
		require.InDelta(t, box2d.Huge, w.DistanceJointLength(jointID), 0)

		w.SetDistanceJointLength(jointID, 2.5)
		require.InDelta(t, 2.5, w.DistanceJointLength(jointID), 0)
	})

	t.Run("SetLengthZeroesConstraintImpulses", func(t *testing.T) {
		t.Parallel()

		w, jointID := jointTestHangingDistance(t)
		require.Greater(t, box2d.Length(w.JointConstraintForce(jointID)), 0.1)

		w.SetDistanceJointLength(jointID, 1.0)
		force := w.JointConstraintForce(jointID)
		require.InDelta(t, 0.0, force.X, 0)
		require.InDelta(t, 0.0, force.Y, 0)
		require.InDelta(t, 0.0, w.JointConstraintTorque(jointID), 0)
	})

	t.Run("SetLengthRangeClampsThenOrders", func(t *testing.T) {
		t.Parallel()

		w := jointTestWorld(box2d.Vec2Zero)
		t.Cleanup(w.Destroy)

		anchor := jointTestBoxBody(w, box2d.StaticBody, box2d.Vec2Zero, box2d.RotIdentity)
		load := jointTestBoxBody(w, box2d.DynamicBody, box2d.Vec2{X: 2.0, Y: 0.0}, box2d.RotIdentity)
		def := box2d.DefaultDistanceJointDef()
		def.Base.BodyIDA = anchor
		def.Base.BodyIDB = load
		jointID := w.CreateDistanceJoint(&def)

		w.SetDistanceJointLengthRange(jointID, 0.5, 3.0)
		require.InDelta(t, 0.5, w.DistanceJointMinLength(jointID), 0)
		require.InDelta(t, 3.0, w.DistanceJointMaxLength(jointID), 0)

		// Reversed arguments are ordered after clamping.
		w.SetDistanceJointLengthRange(jointID, 3.0, 0.5)
		require.InDelta(t, 0.5, w.DistanceJointMinLength(jointID), 0)
		require.InDelta(t, 3.0, w.DistanceJointMaxLength(jointID), 0)

		// Both bounds clamp before ordering.
		w.SetDistanceJointLengthRange(jointID, -1.0, 4.0*box2d.Huge)
		require.InDelta(t, box2d.LinearSlop, w.DistanceJointMinLength(jointID), 0)
		require.InDelta(t, box2d.Huge, w.DistanceJointMaxLength(jointID), 0)
	})

	t.Run("SetLengthRangeZeroesConstraintImpulses", func(t *testing.T) {
		t.Parallel()

		w, jointID := jointTestHangingDistance(t)
		require.Greater(t, box2d.Length(w.JointConstraintForce(jointID)), 0.1)

		w.SetDistanceJointLengthRange(jointID, 0.5, 2.0)
		force := w.JointConstraintForce(jointID)
		require.InDelta(t, 0.0, force.X, 0)
		require.InDelta(t, 0.0, force.Y, 0)
	})

	t.Run("SpringLimitAndMotorAccessors", func(t *testing.T) {
		t.Parallel()

		w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
		t.Cleanup(w.Destroy)

		anchor := jointTestBoxBody(w, box2d.StaticBody, box2d.Vec2Zero, box2d.RotIdentity)
		load := jointTestBoxBody(w, box2d.DynamicBody, box2d.Vec2{X: 0.0, Y: -1.0}, box2d.RotIdentity)
		def := box2d.DefaultDistanceJointDef()
		def.Base.BodyIDA = anchor
		def.Base.BodyIDB = load
		def.Length = 1.0
		jointID := w.CreateDistanceJoint(&def)

		require.False(t, w.IsDistanceJointLimitEnabled(jointID))
		w.EnableDistanceJointLimit(jointID, true)
		require.True(t, w.IsDistanceJointLimitEnabled(jointID))
		w.EnableDistanceJointLimit(jointID, false)
		require.False(t, w.IsDistanceJointLimitEnabled(jointID))

		require.False(t, w.IsDistanceJointSpringEnabled(jointID))
		w.EnableDistanceJointSpring(jointID, true)
		require.True(t, w.IsDistanceJointSpringEnabled(jointID))

		w.SetDistanceJointSpringHertz(jointID, 3.5)
		w.SetDistanceJointSpringDampingRatio(jointID, 0.25)
		require.InDelta(t, 3.5, w.DistanceJointSpringHertz(jointID), 0)
		require.InDelta(t, 0.25, w.DistanceJointSpringDampingRatio(jointID), 0)

		lower, upper := w.DistanceJointSpringForceRange(jointID)
		require.InDelta(t, -math.MaxFloat32, lower, 0)
		require.InDelta(t, math.MaxFloat32, upper, 0)

		w.SetDistanceJointSpringForceRange(jointID, -12.0, 34.0)
		lower, upper = w.DistanceJointSpringForceRange(jointID)
		require.InDelta(t, -12.0, lower, 0)
		require.InDelta(t, 34.0, upper, 0)

		w.SetDistanceJointSpringHertz(jointID, 0.0)
		w.SetDistanceJointMotorSpeed(jointID, 0.0)
		w.SetDistanceJointMaxMotorForce(jointID, 50.0)
		require.InDelta(t, 0.0, w.DistanceJointMotorSpeed(jointID), 0)
		require.InDelta(t, 50.0, w.DistanceJointMaxMotorForce(jointID), 0)

		w.EnableDistanceJointMotor(jointID, true)
		require.True(t, w.IsDistanceJointMotorEnabled(jointID))

		for range 10 {
			w.Step(jointTimeStep, 4)
		}

		running := w.DistanceJointMotorForce(jointID)
		require.Greater(t, math.Abs(running), 0.0)

		// Re-enabling an already enabled motor preserves the impulse; disabling clears it.
		w.EnableDistanceJointMotor(jointID, true)
		require.InDelta(t, running, w.DistanceJointMotorForce(jointID), 0)

		w.EnableDistanceJointMotor(jointID, false)
		require.False(t, w.IsDistanceJointMotorEnabled(jointID))
		require.InDelta(t, 0.0, w.DistanceJointMotorForce(jointID), 0)

		w.SetDistanceJointMotorSpeed(jointID, -4.25)
		w.SetDistanceJointMaxMotorForce(jointID, 17.5)
		require.InDelta(t, -4.25, w.DistanceJointMotorSpeed(jointID), 0)
		require.InDelta(t, 17.5, w.DistanceJointMaxMotorForce(jointID), 0)
	})
}

// jointTestPendulum builds a revolute pendulum: a dynamic circle attached to
// a static anchor at the origin with arm length 1.
func jointTestPendulum(w *box2d.World, def *box2d.RevoluteJointDef, bobPos box2d.Vec2) (box2d.BodyID, box2d.JointID) {
	anchor := jointTestStaticBody(w, box2d.Vec2Zero)
	bob := jointTestCircleBody(w, bobPos)

	def.Base.BodyIDA = anchor
	def.Base.BodyIDB = bob
	def.Base.LocalFrameA.P = box2d.Vec2Zero
	def.Base.LocalFrameB.P = box2d.Vec2{X: -bobPos.X, Y: -bobPos.Y}
	jointID := w.CreateRevoluteJoint(def)

	return bob, jointID
}

func TestRevoluteJointPendulum(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	def := box2d.DefaultRevoluteJointDef()
	bob, jointID := jointTestPendulum(w, &def, box2d.Vec2{X: 1.0, Y: 0.0})

	// Energy sanity: starting horizontal with arm length 1, the speed can
	// never exceed sqrt(2*g*h) = sqrt(20) plus solver slack.
	maxSpeed := math.Sqrt(20.0) + 0.5

	swungDown := false

	for range 300 {
		w.Step(jointTimeStep, 4)

		p := w.BodyPosition(bob)
		require.InDelta(t, 1.0, box2d.Length(p), 0.02, "pendulum bob left the circle")
		require.Less(t, box2d.Length(w.BodyLinearVelocity(bob)), maxSpeed, "pendulum gained energy")

		if p.Y < -0.5 {
			swungDown = true
		}
	}

	require.True(t, swungDown, "pendulum did not swing")
	require.Less(t, w.JointLinearSeparation(jointID), 0.01)
}

func TestRevoluteJointLimit(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	def := box2d.DefaultRevoluteJointDef()
	def.EnableLimit = true
	def.LowerAngle = -0.25
	def.UpperAngle = 0.25
	_, jointID := jointTestPendulum(w, &def, box2d.Vec2{X: 1.0, Y: 0.0})

	require.True(t, w.IsRevoluteJointLimitEnabled(jointID))
	require.InDelta(t, -0.25, w.RevoluteJointLowerLimit(jointID), 0)
	require.InDelta(t, 0.25, w.RevoluteJointUpperLimit(jointID), 0)

	for range 300 {
		w.Step(jointTimeStep, 4)
		angle := w.RevoluteJointAngle(jointID)
		require.GreaterOrEqual(t, angle, -0.25-0.02)
		require.LessOrEqual(t, angle, 0.25+0.02)
	}

	// Gravity holds the pendulum against the lower limit at steady state.
	require.InDelta(t, -0.25, w.RevoluteJointAngle(jointID), 0.03)
}

// jointTestRevolutePendulum builds a hinge at the world origin with a dynamic
// box arm whose centre sits one metre to the +x side, so frame B on the arm
// coincides with frame A on the static anchor.
func jointTestRevolutePendulum(
	t *testing.T,
	gravity box2d.Vec2,
	tune func(*box2d.RevoluteJointDef),
) (*box2d.World, box2d.BodyID, box2d.JointID) {
	t.Helper()

	w := jointTestWorld(gravity)
	t.Cleanup(w.Destroy)

	anchor := jointTestBoxBody(w, box2d.StaticBody, box2d.Vec2Zero, box2d.RotIdentity)
	arm := jointTestBoxBody(w, box2d.DynamicBody, box2d.Vec2{X: 1.0, Y: 0.0}, box2d.RotIdentity)

	def := box2d.DefaultRevoluteJointDef()
	def.Base.BodyIDA = anchor
	def.Base.BodyIDB = arm
	def.Base.LocalFrameB.P = box2d.Vec2{X: -1.0, Y: 0.0}

	if tune != nil {
		tune(&def)
	}

	jointID := w.CreateRevoluteJoint(&def)

	return w, arm, jointID
}

func TestRevoluteJointLimitClamp(t *testing.T) {
	t.Parallel()

	t.Run("LimitsClampOutOfRangeToSolverBand", func(t *testing.T) {
		t.Parallel()

		// Box2D v3.2.0 clamps the min/max-swapped limits to ±0.99*pi in both
		// b2RevoluteJoint_SetLimits and b2CreateRevoluteJoint, and the port
		// follows v3.2.0 here. solveRevoluteJoint compares them against the
		// joint angle from RotGetAngle, whose range is [-pi, pi], so a limit
		// stored outside the band can never engage. Clamping ensures the
		// documented "Minimum of -0.99*pi / Maximum of 0.99*pi" contract in
		// types.go holds in every build, including default builds where
		// B2_ASSERT is compiled out.
		const band = 0.99 * box2d.Pi

		// CreateRevoluteJoint clamps the definition's out-of-range limits.
		world, _, jointID := jointTestRevolutePendulum(t, box2d.Vec2Zero,
			func(def *box2d.RevoluteJointDef) {
				def.EnableLimit = true
				def.LowerAngle = -2 * box2d.Pi
				def.UpperAngle = 2 * box2d.Pi
			})
		require.InDelta(t, -band, world.RevoluteJointLowerLimit(jointID), 0)
		require.InDelta(t, band, world.RevoluteJointUpperLimit(jointID), 0)

		// SetRevoluteJointLimits clamps too: the ±pi boundary and the
		// multi-turn case both collapse to the band.
		world.SetRevoluteJointLimits(jointID, -box2d.Pi, box2d.Pi)
		require.InDelta(t, -band, world.RevoluteJointLowerLimit(jointID), 0)
		require.InDelta(t, band, world.RevoluteJointUpperLimit(jointID), 0)

		world.SetRevoluteJointLimits(jointID, -2*box2d.Pi, 2*box2d.Pi)
		require.InDelta(t, -band, world.RevoluteJointLowerLimit(jointID), 0)
		require.InDelta(t, band, world.RevoluteJointUpperLimit(jointID), 0)

		// A "locked" joint whose single limit sits beyond the band clamps
		// both sides to the edge of the band.
		world.SetRevoluteJointLimits(jointID, 1.5*box2d.Pi, 1.5*box2d.Pi)
		require.InDelta(t, band, world.RevoluteJointLowerLimit(jointID), 0)
		require.InDelta(t, band, world.RevoluteJointUpperLimit(jointID), 0)

		// In-range limits pass through unchanged (min/max swap only, no
		// clamping), preserving the round-trip contract.
		world.SetRevoluteJointLimits(jointID, -0.4, 0.9)
		require.InDelta(t, -0.4, world.RevoluteJointLowerLimit(jointID), 0)
		require.InDelta(t, 0.9, world.RevoluteJointUpperLimit(jointID), 0)
	})

	t.Run("SetLimitsIsANoOpWhenUnchangedOutOfRange", func(t *testing.T) {
		t.Parallel()

		// The change guard must compare the normalized, clamped pair — not the
		// raw arguments — against the stored pair. A pendulum created with the
		// out-of-band pair (-0.05, Pi) stores the effective pair (-0.05, 0.99*Pi);
		// re-issuing that same out-of-band request must therefore be a no-op
		// and preserve the accumulated limit impulses/torque instead of
		// clearing them.
		world, _, jointID := jointTestRevolutePendulum(t, box2d.Vec2{X: 0.0, Y: -10.0},
			func(def *box2d.RevoluteJointDef) {
				def.EnableLimit = true
				def.LowerAngle = -0.05
				def.UpperAngle = box2d.Pi
			})

		require.InDelta(t, -0.05, world.RevoluteJointLowerLimit(jointID), 0)
		require.InDelta(t, 0.99*box2d.Pi, world.RevoluteJointUpperLimit(jointID), 0)

		for range 60 {
			world.Step(jointTimeStep, 4)
		}

		loaded := world.JointConstraintTorque(jointID)
		require.Greater(t, math.Abs(loaded), 0.0)

		// Re-issuing the identical out-of-band request is a no-op: the
		// effective pair is unchanged, so the impulses are preserved.
		world.SetRevoluteJointLimits(jointID, -0.05, box2d.Pi)
		require.InDelta(t, loaded, world.JointConstraintTorque(jointID), 0)

		require.InDelta(t, -0.05, world.RevoluteJointLowerLimit(jointID), 0)
		require.InDelta(t, 0.99*box2d.Pi, world.RevoluteJointUpperLimit(jointID), 0)
	})

	t.Run("ClampedOutOfRangeLimitsEngageAtSolverBand", func(t *testing.T) {
		t.Parallel()

		// Clamping multi-turn requests such as ±2*pi to ±0.99*pi lets the
		// upper limit stop the motor at the band instead of letting it spin
		// past RotGetAngle's [-pi, pi] wrap point indefinitely.
		const band = 0.99 * box2d.Pi

		world, arm, jointID := jointTestRevolutePendulum(t, box2d.Vec2Zero,
			func(def *box2d.RevoluteJointDef) {
				def.EnableLimit = true
				def.LowerAngle = -2 * box2d.Pi
				def.UpperAngle = 2 * box2d.Pi
				def.EnableMotor = true
				def.MotorSpeed = 2.0
				def.MaxMotorTorque = 5.0
			})

		// The stored upper limit is clamped to the band.
		require.InDelta(t, band, world.RevoluteJointUpperLimit(jointID), 0)

		// Unconstrained, three seconds at 2 rad/s would pass 0.99*pi
		// (~3.11 rad) and keep going; the clamped upper limit must halt it
		// at the band and park it there. (A modest max torque keeps the
		// approach below the ±pi wrap edge so the limit holds cleanly —
		// the band sits only ~0.03 rad below pi, a margin a strong motor
		// can overshoot, which is a wrap-edge fragility independent of the
		// clamp fix.)
		for range 180 {
			world.Step(jointTimeStep, 4)
		}

		angle := world.RevoluteJointAngle(jointID)
		require.LessOrEqual(t, angle, band+0.05)
		require.Greater(t, angle, band-0.1)

		// The arm is parked at the limit, not still spinning through the
		// wrap point as the unclamped ±2*pi limits (which never engage)
		// would let it.
		require.InDelta(t, 0.0, world.BodyAngularVelocity(arm), 0.1)
	})

	t.Run("ClampedLockedLimitHoldsAgainstGravity", func(t *testing.T) {
		t.Parallel()

		// A "locked" revolute joint (lower == upper) requested beyond the band
		// (1.5*pi) collapses to 0.99*pi so the lower and upper impulses
		// together hold the joint there instead of letting gravity swing the
		// arm past the ±pi wrap point.
		const band = 0.99 * box2d.Pi

		world := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
		t.Cleanup(world.Destroy)

		anchor := jointTestBoxBody(world, box2d.StaticBody, box2d.Vec2Zero, box2d.RotIdentity)
		// Start the arm already at the locked angle so the limit only has
		// to hold it, not haul it in. With frame B at the arm's local
		// (-1, 0), the hinge stays at the origin when the arm centre sits
		// at (cos(band), sin(band)) and the arm is rotated by band.
		// Use exact double-precision cos/sin rather than MakeRot's polynomial
		// approximation so the initial angle matches band within jointAtan2Tolerance.
		armPos := box2d.Vec2{X: math.Cos(band), Y: math.Sin(band)}
		armRot := box2d.Rot{C: math.Cos(band), S: math.Sin(band)}
		arm := jointTestBoxBody(world, box2d.DynamicBody, armPos, armRot)

		def := box2d.DefaultRevoluteJointDef()
		def.Base.BodyIDA = anchor
		def.Base.BodyIDB = arm
		def.Base.LocalFrameB.P = box2d.Vec2{X: -1.0, Y: 0.0}
		def.EnableLimit = true
		def.LowerAngle = 1.5 * box2d.Pi
		def.UpperAngle = 1.5 * box2d.Pi
		jointID := world.CreateRevoluteJoint(&def)

		// The locked limit clamps to the band on both sides, and the joint
		// starts at the band.
		require.InDelta(t, band, world.RevoluteJointLowerLimit(jointID), 0)
		require.InDelta(t, band, world.RevoluteJointUpperLimit(jointID), 0)
		require.InDelta(t, band, world.RevoluteJointAngle(jointID), jointAtan2Tolerance)

		// Gravity swings the arm counterclockwise (its centre sits just
		// above the -x axis) past the band toward the ±pi wrap point. The
		// clamped lock must hold the joint at the band for the whole run.
		for range 180 {
			world.Step(jointTimeStep, 4)
			require.InDelta(t, band, world.RevoluteJointAngle(jointID), 0.05)
		}
	})
}

func TestRevoluteJointAccessors(t *testing.T) {
	t.Parallel()

	t.Run("SpringAndMotorParametersRoundTrip", func(t *testing.T) {
		t.Parallel()

		w, _, jointID := jointTestRevolutePendulum(t, box2d.Vec2Zero, nil)

		require.False(t, w.IsRevoluteJointSpringEnabled(jointID))
		w.EnableRevoluteJointSpring(jointID, true)
		require.True(t, w.IsRevoluteJointSpringEnabled(jointID))
		w.EnableRevoluteJointSpring(jointID, true)
		require.True(t, w.IsRevoluteJointSpringEnabled(jointID))
		w.EnableRevoluteJointSpring(jointID, false)
		require.False(t, w.IsRevoluteJointSpringEnabled(jointID))

		w.SetRevoluteJointSpringHertz(jointID, 4.0)
		w.SetRevoluteJointSpringDampingRatio(jointID, 0.8)
		require.InDelta(t, 4.0, w.RevoluteJointSpringHertz(jointID), 0)
		require.InDelta(t, 0.8, w.RevoluteJointSpringDampingRatio(jointID), 0)

		w.SetRevoluteJointTargetAngle(jointID, 0.75)
		require.InDelta(t, 0.75, w.RevoluteJointTargetAngle(jointID), 0)
		w.SetRevoluteJointTargetAngle(jointID, -0.75)
		require.InDelta(t, -0.75, w.RevoluteJointTargetAngle(jointID), 0)

		w.SetRevoluteJointMotorSpeed(jointID, -3.25)
		require.InDelta(t, -3.25, w.RevoluteJointMotorSpeed(jointID), 0)
		w.SetRevoluteJointMaxMotorTorque(jointID, 22.5)
		require.InDelta(t, 22.5, w.RevoluteJointMaxMotorTorque(jointID), 0)
		require.InDelta(t, 0.0, w.RevoluteJointMotorTorque(jointID), 0)
	})

	t.Run("EnableLimitZeroesLimitImpulsesOnChangeOnly", func(t *testing.T) {
		t.Parallel()

		w, _, jointID := jointTestRevolutePendulum(t, box2d.Vec2{X: 0.0, Y: -10.0},
			func(def *box2d.RevoluteJointDef) {
				def.EnableLimit = true
				def.LowerAngle = -0.05
				def.UpperAngle = 0.05
			})

		for range 60 {
			w.Step(jointTimeStep, 4)
		}

		loaded := w.JointConstraintTorque(jointID)
		require.Greater(t, math.Abs(loaded), 0.0)

		w.EnableRevoluteJointLimit(jointID, true)
		require.InDelta(t, loaded, w.JointConstraintTorque(jointID), 0)

		w.EnableRevoluteJointLimit(jointID, false)
		require.False(t, w.IsRevoluteJointLimitEnabled(jointID))
		require.InDelta(t, 0.0, w.JointConstraintTorque(jointID), 0)
	})

	t.Run("EnableMotorZeroesMotorImpulseOnChangeOnly", func(t *testing.T) {
		t.Parallel()

		w, _, jointID := jointTestRevolutePendulum(t, box2d.Vec2{X: 0.0, Y: -10.0},
			func(def *box2d.RevoluteJointDef) {
				def.EnableMotor = true
				def.MotorSpeed = 0.0
				def.MaxMotorTorque = 100.0
			})
		require.True(t, w.IsRevoluteJointMotorEnabled(jointID))

		for range 30 {
			w.Step(jointTimeStep, 4)
		}

		running := w.RevoluteJointMotorTorque(jointID)
		require.Greater(t, math.Abs(running), 0.0)

		w.EnableRevoluteJointMotor(jointID, true)
		require.InDelta(t, running, w.RevoluteJointMotorTorque(jointID), 0)

		w.EnableRevoluteJointMotor(jointID, false)
		require.False(t, w.IsRevoluteJointMotorEnabled(jointID))
		require.InDelta(t, 0.0, w.RevoluteJointMotorTorque(jointID), 0)
	})
}

func TestRevoluteJointMotor(t *testing.T) {
	w := jointTestWorld(box2d.Vec2Zero)
	defer w.Destroy()

	def := box2d.DefaultRevoluteJointDef()
	def.EnableMotor = true
	def.MotorSpeed = 2.0
	def.MaxMotorTorque = 100.0
	bob, jointID := jointTestPendulum(w, &def, box2d.Vec2{X: 1.0, Y: 0.0})

	require.True(t, w.IsRevoluteJointMotorEnabled(jointID))
	require.InDelta(t, 2.0, w.RevoluteJointMotorSpeed(jointID), 0)
	require.InDelta(t, 100.0, w.RevoluteJointMaxMotorTorque(jointID), 0)

	for range 120 {
		w.Step(jointTimeStep, 4)
	}

	// The motor reaches the target speed band.
	require.InDelta(t, 2.0, w.BodyAngularVelocity(bob), 0.1)
	require.True(t, box2d.IsValidFloat(w.RevoluteJointMotorTorque(jointID)))
}

func TestRevoluteJointReactions(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	// Bob hanging straight down at rest: the constraint force carries the
	// weight m*g.
	def := box2d.DefaultRevoluteJointDef()
	bob, jointID := jointTestPendulum(w, &def, box2d.Vec2{X: 0.0, Y: -1.0})

	for range 120 {
		w.Step(jointTimeStep, 4)
	}

	mass := w.BodyMass(bob)
	require.Positive(t, mass)

	force := w.JointConstraintForce(jointID)
	torque := w.JointConstraintTorque(jointID)

	require.True(t, box2d.IsValidVec2(force))
	require.True(t, box2d.IsValidFloat(torque))

	weight := 10.0 * mass
	require.InDelta(t, weight, box2d.Length(force), 0.25*weight)
	require.InDelta(t, 0.0, w.JointAngularSeparation(jointID), 1e-9)
}

func TestJointAngularSeparation(t *testing.T) {
	t.Parallel()

	const relativeAngle = 0.5

	makeStaticPair := func(t *testing.T, posB box2d.Vec2, angleB float64) (*box2d.World, box2d.BodyID, box2d.BodyID) {
		t.Helper()

		w := jointTestWorld(box2d.Vec2Zero)
		t.Cleanup(w.Destroy)

		rotB := box2d.Rot{C: math.Cos(angleB), S: math.Sin(angleB)}
		bodyA := jointTestBoxBody(w, box2d.StaticBody, box2d.Vec2Zero, box2d.RotIdentity)
		bodyB := jointTestBoxBody(w, box2d.StaticBody, posB, rotB)

		return w, bodyA, bodyB
	}

	t.Run("PrismaticReportsRelativeAngle", func(t *testing.T) {
		t.Parallel()

		w, bodyA, bodyB := makeStaticPair(t, box2d.Vec2{X: 1.0, Y: 0.0}, relativeAngle)
		def := box2d.DefaultPrismaticJointDef()
		def.Base.BodyIDA = bodyA
		def.Base.BodyIDB = bodyB
		jointID := w.CreatePrismaticJoint(&def)

		require.InDelta(t, relativeAngle, w.JointAngularSeparation(jointID), jointAtan2Tolerance)
	})

	t.Run("RevoluteReportsLimitViolationOnly", func(t *testing.T) {
		t.Parallel()

		w, bodyA, bodyB := makeStaticPair(t, box2d.Vec2Zero, relativeAngle)
		def := box2d.DefaultRevoluteJointDef()
		def.Base.BodyIDA = bodyA
		def.Base.BodyIDB = bodyB
		jointID := w.CreateRevoluteJoint(&def)

		// Limit disabled: the free rotation is admissible.
		require.InDelta(t, 0.0, w.JointAngularSeparation(jointID), 0)

		// Over the upper limit by 0.4.
		w.EnableRevoluteJointLimit(jointID, true)
		w.SetRevoluteJointLimits(jointID, -0.1, 0.1)
		require.InDelta(t, relativeAngle-0.1, w.JointAngularSeparation(jointID), jointAtan2Tolerance)

		// Inside the limits.
		w.SetRevoluteJointLimits(jointID, -1.0, 1.0)
		require.InDelta(t, 0.0, w.JointAngularSeparation(jointID), 0)

		// Under the lower limit by 0.4.
		w.SetRevoluteJointLimits(jointID, 0.9, 1.0)
		require.InDelta(t, 0.9-relativeAngle, w.JointAngularSeparation(jointID), jointAtan2Tolerance)

		// Negative relative angle below a symmetric limit range.
		mirrored, mirroredA, mirroredB := makeStaticPair(t, box2d.Vec2Zero, -relativeAngle)
		mirroredDef := box2d.DefaultRevoluteJointDef()
		mirroredDef.Base.BodyIDA = mirroredA
		mirroredDef.Base.BodyIDB = mirroredB
		mirroredDef.EnableLimit = true
		mirroredDef.LowerAngle = -0.1
		mirroredDef.UpperAngle = 0.1
		mirroredJoint := mirrored.CreateRevoluteJoint(&mirroredDef)
		require.InDelta(t, relativeAngle-0.1, mirrored.JointAngularSeparation(mirroredJoint), jointAtan2Tolerance)
	})

	t.Run("WeldDependsOnAngularHertz", func(t *testing.T) {
		t.Parallel()

		w, bodyA, bodyB := makeStaticPair(t, box2d.Vec2{X: 1.0, Y: 0.0}, relativeAngle)
		def := box2d.DefaultWeldJointDef()
		def.Base.BodyIDA = bodyA
		def.Base.BodyIDB = bodyB
		jointID := w.CreateWeldJoint(&def)

		require.InDelta(t, relativeAngle, w.JointAngularSeparation(jointID), jointAtan2Tolerance)

		w.SetWeldJointAngularHertz(jointID, 2.0)
		require.InDelta(t, 0.0, w.JointAngularSeparation(jointID), 0)
	})
}

func TestJointEvents(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	anchor := jointTestStaticBody(w, box2d.Vec2Zero)
	body := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: -1.0})

	def := box2d.DefaultDistanceJointDef()
	def.Base.BodyIDA = anchor
	def.Base.BodyIDB = body
	def.Length = 1.0
	def.Base.UserData = 4242
	def.Base.ForceThreshold = 0.5 // well below the hanging weight
	jointID := w.CreateDistanceJoint(&def)

	for range 10 {
		w.Step(jointTimeStep, 4)
	}

	events := w.JointEvents()
	require.NotEmpty(t, events.JointEvents)
	require.Equal(t, jointID, events.JointEvents[0].JointID)
	require.Equal(t, uint64(4242), events.JointEvents[0].UserData)

	// Raising the threshold silences the event.
	w.SetJointForceThreshold(jointID, 1.0e6)
	w.Step(jointTimeStep, 4)
	require.Empty(t, w.JointEvents().JointEvents)
}

func TestJointedPairSleepsAndWakes(t *testing.T) {
	w := jointTestWorld(box2d.Vec2Zero)
	defer w.Destroy()

	bodyA := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: 0.0})
	bodyB := jointTestCircleBody(w, box2d.Vec2{X: 1.0, Y: 0.0})

	def := box2d.DefaultDistanceJointDef()
	def.Base.BodyIDA = bodyA
	def.Base.BodyIDB = bodyB
	def.Length = 1.0
	jointID := w.CreateDistanceJoint(&def)

	for range 60 {
		w.Step(jointTimeStep, 4)
	}

	// The joined pair sleeps together.
	require.False(t, w.IsBodyAwake(bodyA))
	require.False(t, w.IsBodyAwake(bodyB))

	// Wake via the joint wake API.
	w.WakeJointBodies(jointID)
	require.True(t, w.IsBodyAwake(bodyA))
	require.True(t, w.IsBodyAwake(bodyB))

	// Solving still works after the sleep/wake round trip.
	for range 30 {
		w.Step(jointTimeStep, 4)
	}

	require.InDelta(t, 1.0, w.DistanceJointCurrentLength(jointID), 1e-3)
}

func TestSetBodyTypeDynamicToStaticMidContact(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	// Ground box.
	gd := box2d.DefaultBodyDef()
	gd.Position = box2d.Vec2{X: 0.0, Y: -1.0}
	ground := w.CreateBody(&gd)
	groundBox := box2d.MakeBox(10.0, 1.0)
	gsd := box2d.DefaultShapeDef()
	w.CreatePolygonShape(ground, &gsd, &groundBox)

	box := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: 1.0})

	// Let the circle land and rest on the ground (mid-contact).
	for range 120 {
		w.Step(jointTimeStep, 4)
	}

	require.Positive(t, w.BodyContactCapacity(box))

	w.SetBodyType(box, box2d.StaticBody)
	require.Equal(t, box2d.StaticBody, w.BodyType(box))

	// Contacts destroyed by the type change.
	require.Equal(t, 0, w.BodyContactCapacity(box))
	require.InDelta(t, 0.0, w.BodyMass(box), 0)

	// The now-static circle does not move and another body rests on it
	// (proves the proxy moved to the static tree).
	posBefore := w.BodyPosition(box)

	ball := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: 1.5})
	for range 180 {
		w.Step(jointTimeStep, 4)
	}

	require.Equal(t, posBefore, w.BodyPosition(box))
	require.Greater(t, w.BodyPosition(ball).Y, posBefore.Y+0.4)
}

func TestSetBodyTypeStaticToDynamicFalls(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	bd := box2d.DefaultBodyDef()
	bd.Position = box2d.Vec2{X: 0.0, Y: 5.0}
	body := w.CreateBody(&bd)
	circle := box2d.Circle{Center: box2d.Vec2Zero, Radius: 0.25}
	sd := box2d.DefaultShapeDef()
	w.CreateCircleShape(body, &sd, &circle)

	for range 30 {
		w.Step(jointTimeStep, 4)
	}

	require.InDelta(t, 5.0, w.BodyPosition(body).Y, 0)

	w.SetBodyType(body, box2d.DynamicBody)
	require.Equal(t, box2d.DynamicBody, w.BodyType(body))
	require.Positive(t, w.BodyMass(body))

	for range 30 {
		w.Step(jointTimeStep, 4)
	}

	require.Less(t, w.BodyPosition(body).Y, 4.0)
}

func TestSetBodyTypeKinematic(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	body := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: 2.0})

	w.SetBodyType(body, box2d.KinematicBody)
	require.Equal(t, box2d.KinematicBody, w.BodyType(body))
	w.SetBodyLinearVelocity(body, box2d.Vec2{X: 1.0, Y: 0.0})

	for range 60 {
		w.Step(jointTimeStep, 4)
	}

	// Kinematic bodies ignore gravity and move with their velocity.
	p := w.BodyPosition(body)
	require.InDelta(t, 1.0, p.X, 1e-9)
	require.InDelta(t, 2.0, p.Y, 1e-9)

	// Back to dynamic: gravity applies again.
	w.SetBodyType(body, box2d.DynamicBody)

	for range 30 {
		w.Step(jointTimeStep, 4)
	}

	require.Less(t, w.BodyPosition(body).Y, 2.0)
}

func TestSetBodyTypeWithJointBothDirections(t *testing.T) {
	w := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w.Destroy()

	// The anchor gets a shape so it has mass once it becomes dynamic.
	abd := box2d.DefaultBodyDef()
	abd.Position = box2d.Vec2Zero
	anchor := w.CreateBody(&abd)
	anchorCircle := box2d.Circle{Center: box2d.Vec2Zero, Radius: 0.25}
	asd := box2d.DefaultShapeDef()
	w.CreateCircleShape(anchor, &asd, &anchorCircle)

	bob := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: -1.0})

	def := box2d.DefaultRevoluteJointDef()
	def.Base.BodyIDA = anchor
	def.Base.BodyIDB = bob
	def.Base.LocalFrameB.P = box2d.Vec2{X: 0.0, Y: 1.0}
	jointID := w.CreateRevoluteJoint(&def)

	for range 30 {
		w.Step(jointTimeStep, 4)
	}

	// static -> dynamic: both bodies fall, the joint keeps holding.
	w.SetBodyType(anchor, box2d.DynamicBody)
	require.True(t, w.IsJointValid(jointID))

	for range 60 {
		w.Step(jointTimeStep, 4)
	}

	require.Less(t, w.BodyPosition(anchor).Y, -1.0)
	require.Less(t, w.JointLinearSeparation(jointID), 0.01)
	dist := box2d.Distance(w.BodyPosition(anchor), w.BodyPosition(bob))
	require.InDelta(t, 1.0, dist, 0.01)

	// dynamic -> static: the anchor freezes and the pendulum still solves.
	w.SetBodyType(anchor, box2d.StaticBody)
	require.True(t, w.IsJointValid(jointID))

	frozen := w.BodyPosition(anchor)
	for range 60 {
		w.Step(jointTimeStep, 4)
	}

	require.Equal(t, frozen, w.BodyPosition(anchor))
	require.Less(t, w.JointLinearSeparation(jointID), 0.01)
}

// jointTestMixedScene builds a scene with a ground, a revolute pendulum, a
// distance-jointed pair and a loose box, then runs a scripted SetBodyType
// sequence while stepping.
func jointTestMixedScene(w *box2d.World, steps int) []box2d.BodyID {
	gd := box2d.DefaultBodyDef()
	gd.Position = box2d.Vec2{X: 0.0, Y: -2.0}
	ground := w.CreateBody(&gd)
	groundBox := box2d.MakeBox(20.0, 1.0)
	gsd := box2d.DefaultShapeDef()
	w.CreatePolygonShape(ground, &gsd, &groundBox)

	anchor := jointTestStaticBody(w, box2d.Vec2{X: -3.0, Y: 2.0})
	bob := jointTestCircleBody(w, box2d.Vec2{X: -2.0, Y: 2.0})
	rd := box2d.DefaultRevoluteJointDef()
	rd.Base.BodyIDA = anchor
	rd.Base.BodyIDB = bob
	rd.Base.LocalFrameB.P = box2d.Vec2{X: -1.0, Y: 0.0}
	w.CreateRevoluteJoint(&rd)

	pairA := jointTestCircleBody(w, box2d.Vec2{X: 2.0, Y: 1.0})
	pairB := jointTestCircleBody(w, box2d.Vec2{X: 3.0, Y: 1.0})
	dd := box2d.DefaultDistanceJointDef()
	dd.Base.BodyIDA = pairA
	dd.Base.BodyIDB = pairB
	dd.Length = 1.0
	w.CreateDistanceJoint(&dd)

	loose := jointTestCircleBody(w, box2d.Vec2{X: 0.0, Y: 3.0})

	bodies := []box2d.BodyID{anchor, bob, pairA, pairB, loose}

	for step := 1; step <= steps; step++ {
		switch step {
		case 20:
			w.SetBodyType(loose, box2d.StaticBody)
		case 40:
			w.SetBodyType(anchor, box2d.DynamicBody)
		case 60:
			w.SetBodyType(loose, box2d.DynamicBody)
		case 80:
			w.SetBodyType(pairA, box2d.KinematicBody)
		case 100:
			w.SetBodyType(pairA, box2d.DynamicBody)
		default:
		}

		w.Step(jointTimeStep, 4)
	}

	return bodies
}

func TestSetBodyTypeDeterminism(t *testing.T) {
	const steps = 200

	w1 := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w1.Destroy()

	w2 := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w2.Destroy()

	bodies1 := jointTestMixedScene(w1, steps)
	bodies2 := jointTestMixedScene(w2, steps)

	require.Equal(t, hashWorldState(w1, bodies1), hashWorldState(w2, bodies2))

	for i := range bodies1 {
		p1 := w1.BodyPosition(bodies1[i])
		p2 := w2.BodyPosition(bodies2[i])
		require.Equal(t, math.Float64bits(p1.X), math.Float64bits(p2.X))
		require.Equal(t, math.Float64bits(p1.Y), math.Float64bits(p2.Y))
	}
}

// jointTestDeterminismScene builds a distance+revolute scene for the
// two-world determinism check.
func jointTestDeterminismScene(w *box2d.World) []box2d.BodyID {
	gd := box2d.DefaultBodyDef()
	gd.Position = box2d.Vec2{X: 0.0, Y: -2.0}
	ground := w.CreateBody(&gd)
	groundBox := box2d.MakeBox(20.0, 1.0)
	gsd := box2d.DefaultShapeDef()
	w.CreatePolygonShape(ground, &gsd, &groundBox)

	anchor := jointTestStaticBody(w, box2d.Vec2{X: 0.0, Y: 3.0})
	bob := jointTestCircleBody(w, box2d.Vec2{X: 1.0, Y: 3.0})
	rd := box2d.DefaultRevoluteJointDef()
	rd.Base.BodyIDA = anchor
	rd.Base.BodyIDB = bob
	rd.Base.LocalFrameB.P = box2d.Vec2{X: -1.0, Y: 0.0}
	w.CreateRevoluteJoint(&rd)

	swingA := jointTestCircleBody(w, box2d.Vec2{X: 4.0, Y: 2.0})
	swingB := jointTestCircleBody(w, box2d.Vec2{X: 5.0, Y: 2.0})
	w.SetBodyLinearVelocity(swingB, box2d.Vec2{X: 0.0, Y: 2.0})

	dd := box2d.DefaultDistanceJointDef()
	dd.Base.BodyIDA = swingA
	dd.Base.BodyIDB = swingB
	dd.Length = 1.0
	w.CreateDistanceJoint(&dd)

	springA := jointTestStaticBody(w, box2d.Vec2{X: -4.0, Y: 3.0})
	springB := jointTestCircleBody(w, box2d.Vec2{X: -4.0, Y: 1.0})
	sd := box2d.DefaultDistanceJointDef()
	sd.Base.BodyIDA = springA
	sd.Base.BodyIDB = springB
	sd.Length = 1.0
	sd.EnableSpring = true
	sd.Hertz = 3.0
	sd.DampingRatio = 0.2
	w.CreateDistanceJoint(&sd)

	return []box2d.BodyID{bob, swingA, swingB, springB}
}

func TestJointDeterminism(t *testing.T) {
	w1 := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w1.Destroy()

	w2 := jointTestWorld(box2d.Vec2{X: 0.0, Y: -10.0})
	defer w2.Destroy()

	bodies1 := jointTestDeterminismScene(w1)
	bodies2 := jointTestDeterminismScene(w2)

	for step := 1; step <= 200; step++ {
		w1.Step(jointTimeStep, 4)
		w2.Step(jointTimeStep, 4)

		if step%50 == 0 {
			require.Equal(t, hashWorldState(w1, bodies1), hashWorldState(w2, bodies2),
				"worlds diverged at step %d", step)
		}
	}
}
