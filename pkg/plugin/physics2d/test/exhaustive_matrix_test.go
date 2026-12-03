package physics2d_test

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/argus-labs/world-engine/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

// Exhaustive body matrix: every body type x every shape type x every combination of the five body
// flags (896 combinations) in one zero-gravity world. Verifies that every flag reaches Box2D
// (read back through Engine()), that MessagePack round-tripping is lossless, and that a
// Plugin.Reset rebuild recreates the same engine state.

var (
	matrixKinds = []physics.BodyType{
		physics.BodyTypeStatic, physics.BodyTypeDynamic, physics.BodyTypeKinematic, physics.BodyTypeManual,
	}
	matrixShapes = []physics.ShapeType{
		physics.ShapeTypeCircle, physics.ShapeTypeBox, physics.ShapeTypeConvexPolygon,
		physics.ShapeTypeStaticChain, physics.ShapeTypeStaticChainLoop,
		physics.ShapeTypeEdge, physics.ShapeTypeCapsule,
	}
	kindName = map[physics.BodyType]string{
		physics.BodyTypeStatic: "static", physics.BodyTypeDynamic: "dynamic",
		physics.BodyTypeKinematic: "kinematic", physics.BodyTypeManual: "manual",
	}
	shapeName = map[physics.ShapeType]string{
		physics.ShapeTypeCircle: "circle", physics.ShapeTypeBox: "box",
		physics.ShapeTypeConvexPolygon: "polygon", physics.ShapeTypeStaticChain: "chain",
		physics.ShapeTypeStaticChainLoop: "chainloop", physics.ShapeTypeEdge: "edge",
		physics.ShapeTypeCapsule: "capsule",
	}
	engineKind = map[physics.BodyType]box2d.BodyType{
		physics.BodyTypeStatic:    box2d.StaticBody,
		physics.BodyTypeDynamic:   box2d.DynamicBody,
		physics.BodyTypeKinematic: box2d.KinematicBody,
		physics.BodyTypeManual:    box2d.KinematicBody,
	}
)

type matrixCombo struct {
	kind                                   physics.BodyType
	shape                                  physics.ShapeType
	active, awake, sleep, bullet, fixedRot bool
}

func (m matrixCombo) label() string {
	b := func(v bool) int {
		if v {
			return 1
		}

		return 0
	}

	return fmt.Sprintf("%s/%s/active%d-awake%d-sleep%d-bullet%d-fixed%d",
		kindName[m.kind], shapeName[m.shape], b(m.active), b(m.awake), b(m.sleep), b(m.bullet), b(m.fixedRot))
}

func (m matrixCombo) body() physics.PhysicsBody2D {
	pb := physics.NewPhysicsBody2D(m.kind, sampleShape(m.shape))
	pb.Active = m.active
	pb.Awake = m.awake
	pb.SleepingAllowed = m.sleep
	pb.Bullet = m.bullet
	pb.FixedRotation = m.fixedRot

	return pb
}

func (m matrixCombo) lineShape() bool {
	return m.shape == physics.ShapeTypeStaticChain ||
		m.shape == physics.ShapeTypeStaticChainLoop || m.shape == physics.ShapeTypeEdge
}

// expectBody is the documented rule: chains and edges belong on static or kinematic bodies only.
func (m matrixCombo) expectBody() bool {
	return !m.lineShape() || m.kind != physics.BodyTypeDynamic
}

// knownDivergence pins a documented divergence so enforcing the rule flips the test rather than
// absorbing it silently.
func (m matrixCombo) knownDivergence() (string, bool) {
	if m.lineShape() && m.kind == physics.BodyTypeDynamic {
		return "a chain or edge on a dynamic body is accepted although component docs say static or kinematic only", true
	}

	return "", false
}

// expectAwake is Box2D's creation rule: (isAwake || !enableSleep) && isEnabled.
func (m matrixCombo) expectAwake() bool {
	return (m.awake || !m.sleep) && m.active
}

func allMatrixCombos() []matrixCombo {
	var combos []matrixCombo

	g := testutils.NewGen()
	for !g.Done() {
		combos = append(combos, matrixCombo{
			kind:     testutils.Pick(g, matrixKinds),
			shape:    testutils.Pick(g, matrixShapes),
			active:   g.Bool(),
			awake:    g.Bool(),
			sleep:    g.Bool(),
			bullet:   g.Bool(),
			fixedRot: g.Bool(),
		})
	}

	return combos
}

func TestExhaustiveBodyMatrix(t *testing.T) {
	t.Parallel()

	combos := allMatrixCombos()
	require.Len(t, combos, len(matrixKinds)*len(matrixShapes)*32, "generator did not walk every combination")

	ids := make([]cardinal.EntityID, len(combos))

	const (
		perRow  = 32
		spacing = 4.0
	)

	h := newWorld(t, withZeroGravity(), withInit(func(h *worldHelper) {
		for i, m := range combos {
			pb := m.body()

			raw, err := msgpack.Marshal(pb)
			if assert.NoError(t, err, "wire encodes: %s", m.label()) {
				var decoded physics.PhysicsBody2D
				if assert.NoError(t, msgpack.Unmarshal(raw, &decoded), "wire decodes: %s", m.label()) {
					assert.True(t, reflect.DeepEqual(decoded, pb), "wire round-trip lossless: %s", m.label())
				}
			}

			ids[i] = h.spawn(m.label(), float64(i%perRow)*spacing, float64(i/perRow)*spacing, pb)
		}
	}))

	checkEngine := func(phase string) {
		eng := h.p.Engine()
		require.NotNil(t, eng, "%s: engine nil", phase)

		for i, m := range combos {
			label := phase + ": " + m.label()
			bodyID, ok := h.p.BodyID(ids[i])

			want := m.expectBody()
			if reason, known := m.knownDivergence(); known {
				want = true

				if !assert.Equal(t, want, ok, "%s: known divergence gone (%s), remove from knownDivergence",
					label, reason) || !ok {
					continue
				}
			} else if !assert.Equal(t, want, ok, "%s: body existence", label) || !ok {
				continue
			}

			assert.Equal(t, engineKind[m.kind], eng.BodyType(bodyID), "%s: body type", label)
			assert.Equal(t, m.active, eng.IsBodyEnabled(bodyID), "%s: Active", label)
			assert.Equal(t, m.sleep, eng.IsBodySleepEnabled(bodyID), "%s: SleepingAllowed", label)
			assert.Equal(t, m.bullet, eng.IsBodyBullet(bodyID), "%s: Bullet", label)
			assert.Equal(t, m.fixedRot, eng.BodyMotionLocks(bodyID).AngularZ, "%s: FixedRotation", label)

			if m.kind != physics.BodyTypeStatic {
				assert.Equal(t, m.expectAwake(), eng.IsBodyAwake(bodyID), "%s: Awake rule", label)

				// Writeback mirrors Awake for dynamic and kinematic bodies (manual is ECS-owned).
				if m.active && m.kind != physics.BodyTypeManual {
					assert.Equal(t, eng.IsBodyAwake(bodyID), h.body(ids[i]).Awake, "%s: component Awake mirror", label)
				}
			}
		}
	}

	h.tickN(3)
	checkEngine("created")

	h.tickN(2)
	h.p.Reset()
	// First tick after Reset rebuilds without stepping; subsequent ticks step and mirror.
	h.tickN(4)
	checkEngine("after Reset rebuild")
}
