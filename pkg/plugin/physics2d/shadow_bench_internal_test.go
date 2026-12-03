package physics2d

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
)

// BenchmarkShadowClassifyShapeDiff measures the per-body, per-tick check that an unchanged body's
// shapes need no reconcile.
func BenchmarkShadowClassifyShapeDiff(b *testing.B) {
	circle := component.PhysicsBody2D{
		Shapes: shapeSlice{{ShapeType: component.ShapeTypeCircle, Radius: 1}},
	}

	chain := make([]component.Vec2, 1000)
	for i := range chain {
		chain[i] = component.Vec2{X: float64(i), Y: float64(i % 7)}
	}

	terrain := component.PhysicsBody2D{
		Shapes: shapeSlice{{ShapeType: component.ShapeTypeStaticChain, ChainPoints: chain}},
	}

	var compound component.PhysicsBody2D
	for range 8 {
		compound.Shapes = append(compound.Shapes, component.ColliderShape{
			ShapeType:   component.ShapeTypeConvexPolygon,
			VertexCount: 6,
		})
	}

	for _, c := range []struct {
		name string
		pb   component.PhysicsBody2D
	}{{"circle", circle}, {"8 polygons", compound}, {"chain 1000 points", terrain}} {
		b.Run(c.name, func(b *testing.B) {
			s := newShadowState(component.Transform2D{}, component.Velocity2D{}, c.pb)
			for b.Loop() {
				if classifyShapeDiff(s.physicsBody.Shapes, c.pb.Shapes) != shapesUnchanged {
					b.Fatal("differs")
				}
			}
		})
	}
}
