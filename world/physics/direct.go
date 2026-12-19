package physics

import (
	"cmp"
	"slices"

	"github.com/argus-labs/world-engine/world"
)

type movedBody struct {
	id  world.ID
	pos Vec2
	vel Vec2
}

// SetBody attaches or updates id with the given position, linear velocity, and body definition.
// It tracks id in the backing bag if needed, then writes [Transform2D], [Velocity2D], and
// [Body2D] in one call. A zero id is a no-op.
func (s *Space) SetBody(id world.ID, pos, vel Vec2, body Body2D) {
	if id.IsZero() {
		return
	}

	s.bag.Track(id)
	s.Attach(id, Transform2D{Position: pos}, Velocity2D{Linear: vel}, body)
}

// RemoveBody removes id's physics body immediately so subsequent queries in the same tick no
// longer see it, and clears its rows. On a direct space created with [NewDirectSpace], id is
// also destroyed in the internal bag; on an external-bag space created with [NewSpace], other
// tables on that bag are left untouched. Removing a zero or absent id is a no-op.
func (s *Space) RemoveBody(id world.ID) {
	if id.IsZero() {
		return
	}

	if s.ownsBag {
		s.bag.Destroy(id)
		return
	}

	s.Detach(id)
	s.onDestroy(id)
}

// HasBody reports whether id currently has all three physics components attached.
func (s *Space) HasBody(id world.ID) bool {
	return s.Bodies.Has(id) && s.Transforms.Has(id) && s.Velocities.Has(id)
}

// Pos returns id's world-space position and whether it has a [Transform2D].
func (s *Space) Pos(id world.ID) (Vec2, bool) {
	tr, ok := s.Transforms.Get(id)
	if !ok {
		return Vec2{}, false
	}

	return tr.Position, true
}

// SetPos sets id's world-space position while preserving its rotation. It is a no-op if id has no
// [Transform2D].
func (s *Space) SetPos(id world.ID, pos Vec2) {
	if tr, ok := s.Transforms.Mut(id); ok {
		tr.Position = pos
	}
}

// Vel returns id's linear velocity and whether it has a [Velocity2D].
func (s *Space) Vel(id world.ID) (Vec2, bool) {
	v, ok := s.Velocities.Get(id)
	if !ok {
		return Vec2{}, false
	}

	return v.Linear, true
}

// SetVel sets id's linear velocity while preserving its angular velocity. It is a no-op if id has
// no [Velocity2D].
func (s *Space) SetVel(id world.ID, vel Vec2) {
	if v, ok := s.Velocities.Mut(id); ok {
		v.Linear = vel
	}
}

// ForEachMoved calls fn for every non-static, non-manual body whose pose or velocity changed in
// the most recent [Space.Step], in deterministic [world.ID] order. Static, manual, and sleeping
// bodies are skipped. Calling ForEachMoved with a nil fn is a no-op.
func (s *Space) ForEachMoved(fn func(id world.ID, pos, vel Vec2)) {
	if fn == nil || len(s.moved) == 0 {
		return
	}

	s.prepareMoved()

	for i := range s.moved {
		m := s.moved[i]
		fn(m.id, m.pos, m.vel)
	}
}

func (s *Space) prepareMoved() {
	if s.movedSorted {
		return
	}

	if len(s.moved) > 1 {
		slices.SortStableFunc(s.moved, func(a, b movedBody) int {
			return cmp.Compare(a.id, b.id)
		})

		write := 0

		for read := 1; read < len(s.moved); read++ {
			if s.moved[read].id == s.moved[write].id {
				// Keep the later update (e.g. sleepRequested zeroing velocity after a move event).
				s.moved[write] = s.moved[read]
				continue
			}

			write++
			s.moved[write] = s.moved[read]
		}

		s.moved = s.moved[:write+1]
	}

	s.movedSorted = true
}
