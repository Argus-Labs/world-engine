package physics2d_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	json "github.com/goccy/go-json"
	"github.com/stretchr/testify/require"
)

// TestQuery_EmptyOverlapMarshalsAsEmptyArray pins the JSON shape of a miss: an empty hit list must
// stay non-nil so it marshals as "hits":[] rather than "hits":null.
func TestQuery_EmptyOverlapMarshalsAsEmptyArray(t *testing.T) {
	t.Parallel()

	w, p := makeWorld(t, physics.Vec2{}, func(w *cardinal.World, _ *physics.Plugin) {
		w.RegisterSystem(funcSystem(func(w *cardinal.World) {
			row := w.Create[spawnArchetype]()
			row.Set(harnessTag{Role: "far"})
			row.Set(physics.Transform2D{Position: physics.Vec2{X: 500, Y: 500}})
			row.Set(physics.Velocity2D{})
			row.Set(newRigid(physics.BodyTypeStatic, physics.ColliderShape{
				ShapeType:    physics.ShapeTypeBox,
				HalfExtents:  physics.Vec2{X: 1, Y: 1},
				CategoryBits: 0xFFFF,
				MaskBits:     0xFFFF,
			}))
		}), cardinal.WithPhase(cardinal.Init))
	})
	tickN(t, w, 2)

	res := p.OverlapAABB(physics.AABBOverlapRequest{
		Min: physics.Vec2{X: -1, Y: -1},
		Max: physics.Vec2{X: 1, Y: 1},
	})
	require.Empty(t, res.Hits, "region is empty, so there should be no hits")
	require.NotNil(t, res.Hits, "an empty hit list must stay non-nil so it marshals as []")

	encoded, err := json.Marshal(res)
	require.NoError(t, err)
	require.JSONEq(t, `{"hits":[]}`, string(encoded))
}
