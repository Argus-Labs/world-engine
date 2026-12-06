package physics2d

import "math"

// A sleep stamp is a fingerprint of everything about a sleeping body that the game can edit
// except its velocity: its pose, its parameters and its shapes. The step writes it to
// PhysicsBody2D.SleepStamp when it records the body as asleep, and clears it when the body wakes.
//
// It exists for the rebuild. In a world that is kept, an edit to a sleeping body wakes it when
// the sync applies the edit. A rebuild has no earlier world to compare the tables with: without
// the stamp it could not tell a body that has slept untouched for an hour from one that was
// teleported a moment ago, and would leave both asleep. A sleeper whose stamp no longer matches
// was edited, and is built awake.

type stamper struct{ h uint64 }

func (s *stamper) word(v uint64) {
	h := (s.h ^ v) * 0x9E3779B97F4A7C15
	s.h = h ^ (h >> 29)
}

func (s *stamper) float(v float64) { s.word(math.Float64bits(v)) }

func (s *stamper) vec(v Vec2) {
	s.float(v.X)
	s.float(v.Y)
}

func (s *stamper) flag(v bool) {
	if v {
		s.word(1)
	} else {
		s.word(0)
	}
}

func (s *stamper) shape(sh *ColliderShape) {
	s.word(uint64(sh.ShapeType))
	s.vec(sh.LocalOffset)
	s.float(sh.LocalRotation)
	s.flag(sh.IsSensor)
	s.float(sh.Radius)
	s.vec(sh.HalfExtents)

	for _, v := range sh.Vertices {
		s.vec(v)
	}

	s.word(uint64(sh.VertexCount))       //nolint:gosec // G115: hashed as bits.
	s.word(uint64(sh.ChainPoints.Len())) //nolint:gosec // G115: a length is not negative.

	for v := range sh.ChainPoints.Values() {
		s.vec(v)
	}

	s.vec(sh.EdgeVertices[0])
	s.vec(sh.EdgeVertices[1])
	s.vec(sh.CapsuleCenter1)
	s.vec(sh.CapsuleCenter2)
	s.float(sh.Friction)
	s.float(sh.Restitution)
	s.float(sh.Density)
	s.word(sh.CategoryBits)
	s.word(sh.MaskBits)
	s.word(uint64(sh.GroupIndex)) //nolint:gosec // G115: hashed as bits.
}

// sleepStamp returns the stamp of a body with the given pose and parameters. It is never zero:
// zero is a body the step has not recorded as asleep.
func sleepStamp(tr Transform2D, pb *PhysicsBody2D) uint64 {
	s := stamper{h: 0x243F6A8885A308D3}

	s.vec(tr.Position)
	s.float(tr.Rotation)
	s.word(uint64(pb.BodyType))
	s.float(pb.LinearDamping)
	s.float(pb.AngularDamping)
	s.float(pb.GravityScale)
	s.flag(pb.Active)
	s.flag(pb.SleepingAllowed)
	s.flag(pb.Bullet)
	s.flag(pb.FixedRotation)
	s.word(uint64(pb.Shapes.Len())) //nolint:gosec // G115: a length is not negative.

	for _, sh := range pb.Shapes.All() {
		s.shape(&sh)
	}

	if s.h == 0 {
		return 1
	}

	return s.h
}
