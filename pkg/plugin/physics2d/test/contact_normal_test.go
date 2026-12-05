package physics2d_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// contactNormalScene is one layout of two overlapping circles 0.9 apart on the X axis.
//
// The dynamic body is created first in regression scenes, which makes Box2D report the raw contact
// with shape A on the larger EntityID, so pair normalization swaps the endpoints. Control scenes
// create the static body first, so the raw order already matches the normalized order.
type contactNormalScene struct {
	reverse    bool // mirror the layout along X
	regression bool // dynamic body first: raw order is swapped relative to normalized order
}

func (s contactNormalScene) String() string {
	kind := "control"
	if s.regression {
		kind = "regression"
	}

	return fmt.Sprintf("%s/reverse=%t", kind, s.reverse)
}

func contactNormalScenes() []contactNormalScene {
	return []contactNormalScene{
		{reverse: false, regression: true},
		{reverse: true, regression: true},
		{reverse: false, regression: false},
		{reverse: true, regression: false},
	}
}

// spawnedPair records where each body of a contactNormalScene was created.
type spawnedPair struct {
	positions map[cardinal.EntityID]physics.Vec2
	dynamic   cardinal.EntityID
	static    cardinal.EntityID
}

// spawn creates the scene's two bodies with zero gravity and velocity.
func (s contactNormalScene) spawn(w *cardinal.TestWorld) spawnedPair {
	pair := spawnedPair{positions: make(map[cardinal.EntityID]physics.Vec2, 2)}

	for i := range 2 {
		x := float64(i) * 0.9
		if s.reverse {
			x = 0.9 - x
		}

		dynamic := (i == 0) == s.regression

		bodyType := physics.BodyTypeStatic
		if dynamic {
			bodyType = physics.BodyTypeDynamic
		}

		row := w.Create[spawnArchetype]()
		row.Set(physics.Transform2D{Position: physics.Vec2{X: x}})
		row.Set(physics.Velocity2D{})
		row.Set(newRigid(bodyType, circleColliderShapes()...))

		pair.positions[row.ID()] = physics.Vec2{X: x}
		if dynamic {
			pair.dynamic = row.ID()
		} else {
			pair.static = row.ID()
		}
	}

	return pair
}

// requireRawOrder asserts that an event emitted in Box2D's raw shape order (an ordinary-step Begin
// or a live End) is swapped relative to normalized order exactly in regression scenes. This keeps
// the regression scenes from passing vacuously if Box2D's shape order ever changes.
func requireRawOrder(t *testing.T, s contactNormalScene, raw physics.ContactEventPayload) {
	t.Helper()

	swapped := raw.EntityA > raw.EntityB
	require.Equal(t, s.regression, swapped,
		"raw order A=%v B=%v: regression scenes must swap, controls must not", raw.EntityA, raw.EntityB)
}

// requireNormalFromAToB asserts the payload's normal points from its reported EntityA toward its
// reported EntityB.
func requireNormalFromAToB(t *testing.T, pair spawnedPair, p physics.ContactEventPayload) {
	t.Helper()

	require.True(t, p.NormalValid, "normal must be valid")

	a, b := pair.positions[p.EntityA], pair.positions[p.EntityB]
	dot := p.Normal.X*(b.X-a.X) + p.Normal.Y*(b.Y-a.Y)
	require.Positive(t, dot,
		"normal %v must point from EntityA %v at %v to EntityB %v at %v", p.Normal, p.EntityA, a, p.EntityB, b)
}

// TestContactBeginNormalAfterRebuild covers Begin events from the post-rebuild diff, which gathers
// live contacts and emits them in normalized order (collectBodyContacts).
func TestContactBeginNormalAfterRebuild(t *testing.T) {
	t.Parallel()

	for _, s := range contactNormalScenes() {
		t.Run(s.String(), func(t *testing.T) {
			t.Parallel()

			w, _ := makeWorld(t, physics.Vec2{}, nil)
			pair := s.spawn(w)
			w.Tick() // First tick: the post-rebuild diff emits the Begin.

			begins := w.Emitted[physics.ContactBeginEvent]()
			require.Len(t, begins, 1)
			requireNormalFromAToB(t, pair, begins[0].ContactEventPayload)

			// Fling the dynamic body away so Box2D ends the contact and reports its raw order.
			away := pair.positions[pair.dynamic].X - pair.positions[pair.static].X
			w.Entity(pair.dynamic).Set(physics.Velocity2D{Linear: physics.Vec2{X: math.Copysign(100, away)}})

			var ends []physics.ContactEndEvent

			for range 5 {
				w.Tick()

				ends = w.Emitted[physics.ContactEndEvent]()
				if len(ends) > 0 {
					break
				}
			}

			require.Len(t, ends, 1)
			requireRawOrder(t, s, ends[0].ContactEventPayload)
		})
	}
}

// TestContactBeginNormalOrdinaryStep is the control path: an ordinary step emits Box2D's raw order
// with the raw normal, which was already consistent before the fix.
func TestContactBeginNormalOrdinaryStep(t *testing.T) {
	t.Parallel()

	for _, s := range contactNormalScenes() {
		t.Run(s.String(), func(t *testing.T) {
			t.Parallel()

			w, _ := makeWorld(t, physics.Vec2{}, nil)
			w.Tick() // Consume the one-time post-rebuild diff before the pair exists.

			pair := s.spawn(w)
			w.Tick()

			begins := w.Emitted[physics.ContactBeginEvent]()
			require.Len(t, begins, 1)
			requireRawOrder(t, s, begins[0].ContactEventPayload)
			requireNormalFromAToB(t, pair, begins[0].ContactEventPayload)
		})
	}
}

// TestContactEndNormalAfterRemoval covers the End synthesized from the cached pair when an entity
// is destroyed while touching. The cached info is refreshed from live contacts every tick
// (refreshActiveContactsFromLive -> collectBodyContacts), so this pins the collectBodyContacts
// flip. The Begin-time flip in contactInfoFromEvent is overwritten by that refresh, so it is pinned
// by TestContactInfoFromEventOrientsToKey in internal/.
func TestContactEndNormalAfterRemoval(t *testing.T) {
	t.Parallel()

	for _, s := range contactNormalScenes() {
		t.Run(s.String(), func(t *testing.T) {
			t.Parallel()

			w, _ := makeWorld(t, physics.Vec2{}, nil)
			w.Tick() // Consume the one-time post-rebuild diff so Begin comes from an ordinary step.

			pair := s.spawn(w)
			w.Tick()

			begins := w.Emitted[physics.ContactBeginEvent]()
			require.Len(t, begins, 1)
			requireRawOrder(t, s, begins[0].ContactEventPayload)

			require.True(t, w.Entity(pair.dynamic).Destroy())
			w.Tick()

			ends := w.Emitted[physics.ContactEndEvent]()
			require.Len(t, ends, 1)
			requireNormalFromAToB(t, pair, ends[0].ContactEventPayload)
		})
	}
}

// TestTriggerEndAfterRemovalKeepsPositiveZeroNormal checks that a sensor pair cached in swapped raw
// order keeps its invalid normal at +0. A cached -0 would serialize as "-0" in the synthesized
// TriggerEnd, while a world restored from a snapshot reloads +0, so replays would differ bitwise.
func TestTriggerEndAfterRemovalKeepsPositiveZeroNormal(t *testing.T) {
	t.Parallel()

	w, _ := makeWorld(t, physics.Vec2{}, nil)
	w.Tick() // Consume the one-time post-rebuild diff so TriggerBegin comes from an ordinary step.

	visitor := w.Create[spawnArchetype]()
	visitor.Set(physics.Transform2D{})
	visitor.Set(physics.Velocity2D{})
	visitor.Set(newRigid(physics.BodyTypeDynamic, circleColliderShapes()...))

	sensorShapes := circleColliderShapes()
	sensorShapes[0].IsSensor = true

	sensor := w.Create[spawnArchetype]()
	sensor.Set(physics.Transform2D{Position: physics.Vec2{X: 0.5}})
	sensor.Set(physics.Velocity2D{})
	sensor.Set(newRigid(physics.BodyTypeStatic, sensorShapes...))

	sensorID := sensor.ID()
	require.Less(t, visitor.ID(), sensorID, "visitor must sort first so the sensor-first raw order swaps")

	var begins []physics.TriggerBeginEvent

	for range 3 {
		w.Tick()

		begins = w.Emitted[physics.TriggerBeginEvent]()
		if len(begins) > 0 {
			break
		}
	}

	require.Len(t, begins, 1)
	require.Equal(t, sensorID, begins[0].EntityA, "raw sensor order reports the sensor as A")

	require.True(t, w.Entity(sensorID).Destroy())
	w.Tick()

	ends := w.Emitted[physics.TriggerEndEvent]()
	require.Len(t, ends, 1)

	end := ends[0].ContactEventPayload
	assert.False(t, end.NormalValid)
	assert.False(t, math.Signbit(end.Normal.X), "normal.X must be +0, got %v", end.Normal.X)
	assert.False(t, math.Signbit(end.Normal.Y), "normal.Y must be +0, got %v", end.Normal.Y)
}
