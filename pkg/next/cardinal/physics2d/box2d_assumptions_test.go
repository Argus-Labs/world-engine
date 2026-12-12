package physics2d_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin what the module assumes about Box2D worlds that are built with bodies already
// asleep, which is what a rebuild does. The step's handling of pairs that were touching before a
// rebuild (keeping them without an End, and waking what rests on a body that wakes or goes) is
// written against exactly this behaviour: if one of these fails after a Box2D change, that code
// has to be looked at again.

const assumedStep = 1.0 / 60

func assumedWorld() *box2d.World {
	def := box2d.DefaultWorldDef()
	def.Gravity = box2d.Vec2{Y: -10}

	return box2d.NewWorld(&def)
}

func assumedBox(w *box2d.World, kind box2d.BodyType, x, y, hx, hy float64, awake bool) box2d.BodyID {
	def := box2d.DefaultBodyDef()
	def.Type = kind
	def.Position = box2d.Vec2{X: x, Y: y}
	def.IsAwake = awake
	id := w.CreateBody(&def)

	shape := box2d.DefaultShapeDef()
	shape.Density = 1
	polygon := box2d.MakeBox(hx, hy)
	w.CreatePolygonShape(id, &shape, &polygon)

	return id
}

func assumedTouching(w *box2d.World, id box2d.BodyID) int {
	buf := make([]box2d.ContactData, w.BodyContactCapacity(id))

	return w.BodyContactData(id, buf)
}

// A world built with a stack already asleep holds contacts between the sleepers, but has not
// looked at them: none is touching. Nothing in it is awake, and a static body never is.
func TestBox2DAssumption_SleepersBuiltAsleepHaveUnevaluatedContacts(t *testing.T) {
	t.Parallel()

	w := assumedWorld()
	defer w.Destroy()

	ground := assumedBox(w, box2d.StaticBody, 0, -0.5, 10, 0.5, true)
	lower := assumedBox(w, box2d.DynamicBody, 0, 0.5, 0.5, 0.5, false)
	upper := assumedBox(w, box2d.DynamicBody, 0, 1.5, 0.5, 0.5, false)

	for range 3 {
		w.Step(assumedStep, 4)
	}

	assert.False(t, w.IsBodyAwake(ground), "a static body is never awake")
	assert.False(t, w.IsBodyAwake(lower))
	assert.False(t, w.IsBodyAwake(upper))
	assert.Positive(t, w.BodyContactCapacity(lower), "the sleepers have contacts")
	assert.Zero(t, assumedTouching(w, lower), "and none has been evaluated")
	assert.Zero(t, assumedTouching(w, upper))
	assert.InDelta(t, 1.5, w.BodyPosition(upper).Y, 0, "a sleeper does not move")
	assert.Empty(t, w.BodyEvents().MoveEvents, "nor is it listed as moved")
}

// Waking one sleeper has its contacts evaluated on the next step, and Box2D then wakes what it
// finds touching it.
func TestBox2DAssumption_WakingOneSleeperEvaluatesItsContacts(t *testing.T) {
	t.Parallel()

	w := assumedWorld()
	defer w.Destroy()

	assumedBox(w, box2d.StaticBody, 0, -0.5, 10, 0.5, true)
	lower := assumedBox(w, box2d.DynamicBody, 0, 0.5, 0.5, 0.5, false)
	upper := assumedBox(w, box2d.DynamicBody, 0, 1.5, 0.5, 0.5, false)

	w.Step(assumedStep, 4)
	w.SetBodyAwake(lower, true)
	require.True(t, w.IsBodyAwake(lower))
	require.False(t, w.IsBodyAwake(upper), "waking one body built asleep wakes no other")

	w.Step(assumedStep, 4)

	assert.Equal(t, 2, assumedTouching(w, lower), "ground and upper box")
	assert.True(t, w.IsBodyAwake(upper), "the touch wakes the neighbour")
}

// A sleeper that an impact wakes during a step does not have its other contacts evaluated in
// that step: what rests on it is still asleep, and their contact still not touching, when the
// step returns.
func TestBox2DAssumption_ImpactWakeDoesNotReachTheNeighbourInTheSameStep(t *testing.T) {
	t.Parallel()

	w := assumedWorld()
	defer w.Destroy()

	assumedBox(w, box2d.StaticBody, 0, -0.5, 20, 0.5, true)
	lower := assumedBox(w, box2d.DynamicBody, 0, 0.5, 0.5, 0.5, false)
	upper := assumedBox(w, box2d.DynamicBody, 0, 1.5, 0.5, 0.5, false)

	bullet := assumedBox(w, box2d.DynamicBody, -3, 0.5, 0.25, 0.25, true)
	w.SetBodyLinearVelocity(bullet, box2d.Vec2{X: 20})

	woke := false

	for range 60 {
		w.Step(assumedStep, 4)

		if w.IsBodyAwake(lower) {
			woke = true
			break
		}
	}

	require.True(t, woke, "the bullet never woke the lower box")
	assert.False(t, w.IsBodyAwake(upper), "the upper box is still asleep on the step the lower one woke")

	w.Step(assumedStep, 4)
	assert.True(t, w.IsBodyAwake(upper), "and wakes on the next")
}

// Removing or disabling what a sleeper built asleep rests on does not wake it: Box2D wakes the
// bodies of touching contacts only, and these have not been evaluated.
func TestBox2DAssumption_RemovingTheSupportLeavesTheSleeperAsleep(t *testing.T) {
	t.Parallel()

	for name, remove := range map[string]func(*box2d.World, box2d.BodyID){
		"destroyed": func(w *box2d.World, id box2d.BodyID) { w.DestroyBody(id) },
		"disabled":  func(w *box2d.World, id box2d.BodyID) { w.DisableBody(id) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := assumedWorld()
			defer w.Destroy()

			ground := assumedBox(w, box2d.StaticBody, 0, -0.5, 10, 0.5, true)
			sleeper := assumedBox(w, box2d.DynamicBody, 0, 0.5, 0.5, 0.5, false)

			w.Step(assumedStep, 4)
			remove(w, ground)

			for range 10 {
				w.Step(assumedStep, 4)
			}

			assert.False(t, w.IsBodyAwake(sleeper))
			assert.InDelta(t, 0.5, w.BodyPosition(sleeper).Y, 0, "it hangs where it was")
		})
	}
}
