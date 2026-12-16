package box2d_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
)

// djb2Fold folds one uint64 value into a djb2 hash, byte by byte
// (little-endian).
func djb2Fold(hash uint64, value uint64) uint64 {
	for i := range 8 {
		b := byte(value >> (8 * i))
		hash = hash*33 + uint64(b)
	}

	return hash
}

// hashWorldState hashes all body states (position, rotation, velocities) in
// body creation order plus the contact and island counts.
func hashWorldState(w *box2d.World, bodies []box2d.BodyID) uint64 {
	hash := uint64(5381)

	for _, body := range bodies {
		p := w.BodyPosition(body)
		q := w.BodyRotation(body)
		v := w.BodyLinearVelocity(body)
		av := w.BodyAngularVelocity(body)

		hash = djb2Fold(hash, math.Float64bits(p.X))
		hash = djb2Fold(hash, math.Float64bits(p.Y))
		hash = djb2Fold(hash, math.Float64bits(q.C))
		hash = djb2Fold(hash, math.Float64bits(q.S))
		hash = djb2Fold(hash, math.Float64bits(v.X))
		hash = djb2Fold(hash, math.Float64bits(v.Y))
		hash = djb2Fold(hash, math.Float64bits(av))
	}

	counters := w.Counters()
	hash = djb2Fold(hash, uint64(counters.ContactCount))
	hash = djb2Fold(hash, uint64(counters.IslandCount))

	return hash
}

// buildPyramidScene builds a 6-row pyramid of boxes on the ground.
func buildPyramidScene(w *box2d.World) []box2d.BodyID {
	var bodies []box2d.BodyID

	gd := box2d.DefaultBodyDef()
	gd.Position = box2d.Vec2{X: 0.0, Y: -10.0}
	ground := w.CreateBody(&gd)
	groundBox := box2d.MakeBox(50.0, 10.0)
	gsd := box2d.DefaultShapeDef()
	w.CreatePolygonShape(ground, &gsd, &groundBox)

	const rows = 6

	h := 0.5
	for i := range rows {
		y := (2.0*float64(i)+1.0)*h + 0.02*float64(i)
		for j := i; j < rows; j++ {
			x := float64(i)*h + 2.0*h*float64(j-i) - h*float64(rows-i-1)

			bd := box2d.DefaultBodyDef()
			bd.Type = box2d.DynamicBody
			bd.Position = box2d.Vec2{X: x, Y: y}
			body := w.CreateBody(&bd)

			box := box2d.MakeBox(h, h)
			sd := box2d.DefaultShapeDef()
			sd.Density = 1.0
			w.CreatePolygonShape(body, &sd, &box)
			bodies = append(bodies, body)
		}
	}

	return bodies
}

// buildRestitutionScene builds a row of balls with varying restitution.
func buildRestitutionScene(w *box2d.World) []box2d.BodyID {
	var bodies []box2d.BodyID

	gd := box2d.DefaultBodyDef()
	gd.Position = box2d.Vec2{X: 0.0, Y: -10.0}
	ground := w.CreateBody(&gd)
	groundBox := box2d.MakeBox(50.0, 10.0)
	gsd := box2d.DefaultShapeDef()
	w.CreatePolygonShape(ground, &gsd, &groundBox)

	restitutions := []float64{0.0, 0.2, 0.4, 0.6, 0.8}
	for i, r := range restitutions {
		bd := box2d.DefaultBodyDef()
		bd.Type = box2d.DynamicBody
		bd.Position = box2d.Vec2{X: -4.0 + 2.0*float64(i), Y: 6.0}
		ball := w.CreateBody(&bd)

		circle := box2d.Circle{Center: box2d.Vec2Zero, Radius: 0.5}
		sd := box2d.DefaultShapeDef()
		sd.Density = 1.0
		sd.Material.Restitution = r
		w.CreateCircleShape(ball, &sd, &circle)
		bodies = append(bodies, ball)
	}

	return bodies
}

// TestStepDeterminism compares every step with a fresh serial run of the
// same build. Both an explicit single worker and the default run serially.
func TestStepDeterminism(t *testing.T) {
	for _, scene := range []struct {
		name  string
		build func(*box2d.World) []box2d.BodyID
	}{
		{"pyramid", buildPyramidScene},
		{"mixed_rain", buildMixedScene},
		{"restitution_balls", buildRestitutionScene},
		{"bullet_storm", func(w *box2d.World) []box2d.BodyID { return buildBulletStormScene(w, 40) }},
	} {
		t.Run(scene.name, func(t *testing.T) {
			run := func(workers int) []uint64 {
				def := box2d.DefaultWorldDef()
				def.WorkerCount = workers

				w := box2d.NewWorld(&def)
				defer w.Destroy()

				return stepSignature(w, scene.build(w), 240)
			}

			want := run(0)

			for _, workers := range []int{1, 2, 4, 8} {
				t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
					for i, hash := range run(workers) {
						require.Equal(t, want[i], hash, "diverged from serial at step %d", i+1)
					}
				})
			}
		})
	}
}
