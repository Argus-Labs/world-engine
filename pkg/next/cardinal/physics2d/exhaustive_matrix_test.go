package physics2d_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// Exhaustive body matrix: every body type x every shape type x every combination of the five body
// flags (896 combinations) in one zero-gravity world. Verifies that every flag reaches Box2D (read
// back through the test accessors), that Validate and the step agree on which combinations are
// simulated, and that a rebuild after an invalidation recreates the same Box2D state.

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
		miscKindName(m.kind), miscShapeName(m.shape), b(m.active), b(m.awake), b(m.sleep), b(m.bullet), b(m.fixedRot))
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

// expectBody is the documented rule: chains and edges have no mass, so they belong on a static,
// kinematic or manual body.
func (m matrixCombo) expectBody() bool {
	return !m.lineShape() || m.kind != physics.BodyTypeDynamic
}

// knownDivergence pins a case the module documents and does not reject, so that a Validate that
// starts to reject it flips the test and is not absorbed silently.
func (m matrixCombo) knownDivergence() (string, bool) {
	if m.lineShape() && m.kind == physics.BodyTypeDynamic {
		return "a chain or edge on a dynamic body passes Validate and gets a body of no mass, as the " +
			"ShapeType docs say: a dynamic body of chains and edges only is not pushed by anything", true
	}

	return "", false
}

// expectAwake is Box2D's creation rule: (isAwake || !enableSleep) && isEnabled.
func (m matrixCombo) expectAwake() bool {
	return (m.awake || !m.sleep) && m.active
}

func allMatrixCombos() []matrixCombo {
	var combos []matrixCombo

	for _, kind := range miscBodyTypes() {
		for _, shape := range miscShapeTypes() {
			for flags := range 32 {
				combos = append(combos, matrixCombo{
					kind:     kind,
					shape:    shape,
					active:   flags&1 != 0,
					awake:    flags&2 != 0,
					sleep:    flags&4 != 0,
					bullet:   flags&8 != 0,
					fixedRot: flags&16 != 0,
				})
			}
		}
	}

	return combos
}

// matrixCheck compares one combination with what Box2D holds for it and reports whether there is
// a body to compare further.
func matrixCheck(t *testing.T, label string, m matrixCombo, got miscEngineBody, component physics.PhysicsBody2D) bool {
	t.Helper()

	// Validate is the module's only guard: what it accepts is simulated, and nothing else is.
	valid := m.body().Validate() == nil
	assert.Equal(t, valid, got.Exists, "%s: Validate and the step disagree on whether there is a body", label)
	assert.Equal(t, valid, got.Rejected == "", "%s: rejection reason %q", label, got.Rejected)

	want := m.expectBody()
	if reason, known := m.knownDivergence(); known {
		if !assert.True(t, got.Exists, "%s: known divergence gone (%s), remove it from knownDivergence",
			label, reason) {
			return false
		}

		assert.Zero(t, got.Mass, "%s: a body of line shapes only has no mass", label)
	} else if !assert.Equal(t, want, got.Exists, "%s: body existence", label) || !got.Exists {
		return false
	}

	assert.Zero(t, got.MissingShapes, "%s: Box2D built a shape for the collider slot", label)
	assert.Equal(t, miscEngineKind(m.kind), got.Type, "%s: body type", label)
	assert.Equal(t, m.active, got.Enabled, "%s: Active", label)
	assert.Equal(t, m.sleep, got.SleepEnabled, "%s: SleepingAllowed", label)
	assert.Equal(t, m.bullet, got.Bullet, "%s: Bullet", label)
	assert.Equal(t, m.fixedRot, got.FixedRotation, "%s: FixedRotation", label)

	if m.kind != physics.BodyTypeStatic {
		assert.Equal(t, m.expectAwake(), got.Awake, "%s: Awake rule", label)

		// The write-back mirrors Awake for dynamic and kinematic bodies; a manual body's
		// components are the game's.
		if m.active && m.kind != physics.BodyTypeManual {
			assert.Equal(t, got.Awake, component.Awake, "%s: component Awake mirror", label)
		}
	}

	return true
}

func TestExhaustiveBodyMatrix(t *testing.T) {
	t.Parallel()

	combos := allMatrixCombos()
	require.Len(t, combos, len(miscBodyTypes())*len(miscShapeTypes())*32,
		"the generator did not walk every combination")

	const (
		perRow  = 32
		spacing = 4.0
	)

	h := newWorld(t, withZeroGravity())

	ids := make([]cardinal.Entity, len(combos))
	for i, m := range combos {
		ids[i] = h.spawn(m.label(), float64(i%perRow)*spacing, float64(i/perRow)*spacing, m.body())
	}

	checkEngine := func(phase string) []miscEngineBody {
		t.Helper()

		require.True(t, miscWorldBuilt(h), "%s: no Box2D world", phase)

		// One query reads every body: a query is a tick of its own on both shards.
		engine := miscEngineBodies(h, ids...)

		for i, m := range combos {
			label := phase + ": " + m.label()
			if !matrixCheck(t, label, m, engine[i], h.body(ids[i])) {
				continue
			}

			assert.Equal(t, ids[i], engine[i].Entity, "%s: the body belongs to the entity", label)
			assert.Equal(t, h.pos(ids[i]), engine[i].Position, "%s: nothing moves in this scene", label)
		}

		return engine
	}

	h.tickN(3)

	created := checkEngine("created")

	assert.Equal(t, [2]int{len(combos), len(combos)}, miscTracked(h), "every combination has a record and a body")

	h.tickN(2)
	// The bodies stand apart, so nothing one of them does wakes another, and the Awake rule below
	// is the creation rule alone.
	require.Empty(t, h.activePairs(), "no two bodies of the matrix touch")

	h.invalidate()
	require.False(t, miscWorldBuilt(h), "an invalidation drops the Box2D world")

	// The first tick after an invalidation rebuilds and steps; the next ones step and mirror.
	h.tickN(4)

	rebuilt := checkEngine("after invalidation")

	for i, m := range combos {
		assert.Equal(t, created[i], rebuilt[i], "%s: the rebuilt world holds what the first one held", m.label())
	}
}
