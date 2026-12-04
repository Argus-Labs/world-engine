package physics2d_test

import (
	"fmt"
	"math"
	"sort"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	restoreSettleTicks = 240
	restoreDriftTicks  = 120
	restoreExactTol    = 1e-12
	restoreDriftTol    = 0.25
)

// TestRestore snapshots a rich settled world, round-trips every component through MessagePack via
// World.Snapshot/World.Restore into a fresh world (in Cardinal's real Init-then-restore order),
// simulates both worlds forward, and compares — once with Plugin.Reset and once without.
func TestRestore(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		reset bool
	}{
		{name: "with-plugin-reset", reset: true},
		{name: "without-plugin-reset", reset: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Original world: settle, snapshot, capture, then continue simulating.
			orig := newWorld(t, withInit(buildRestoreScene))
			orig.tickN(restoreSettleTicks)

			snap, err := orig.w.Snapshot()
			require.NoError(t, err, "snapshot world")

			atSnapshot := captureWorld(orig.w)
			orig.tickN(restoreDriftTicks)
			atEnd := captureWorld(orig.w)

			// Replacement world: Init first (via newWorld), then Restore — Cardinal's real order.
			repl := newWorld(t, withInit(buildRestoreScene))
			require.NoError(t, repl.w.Restore(snap), "restore snapshot into fresh world")

			// Capture deserialized ECS untouched before any physics tick runs.
			restoredAtStart := captureWorld(repl.w)

			if tc.reset {
				repl.p.Reset()
			}

			// First tick rebuilds (with Reset) or reconciles+steps (without Reset).
			repl.tick()
			require.NotNil(t, repl.p.Engine(), "restored world must have a live Box2D engine after tick")

			checkAwakeIsNotStale(t, atSnapshot)
			checkDeserialized(t, atSnapshot, restoredAtStart)

			// Match original's step count: after Plugin.Reset the rebuild tick did not step.
			remaining := restoreDriftTicks
			if !tc.reset {
				remaining--
			}

			repl.tickN(remaining)
			restoredAtEnd := captureWorld(repl.w)

			checkDrift(t, atEnd, restoredAtEnd)
		})
	}
}

// buildRestoreScene populates a world where every body carries non-default values (flags, gravity
// scales, damping, body types, all 7 shape types, compound shapes, high-bit and signed-group
// filters, live contacts/sensors, and an awake-drift pair) so any lost or defaulted field shows up.
func buildRestoreScene(h *worldHelper) {
	h.spawn("floor", 0, groundY, body(physics.BodyTypeStatic, withFriction(box(20, 1), 0.55)))

	for i := range 3 {
		h.spawn(fmt.Sprintf("stack-%d", i), 0, 0.5+float64(i), body(physics.BodyTypeDynamic,
			withRestitution(withFriction(box(0.5, 0.5), 0.44), 0.11)))
	}

	inactive := body(physics.BodyTypeDynamic, circle(0.5))
	inactive.Active = false
	h.spawn("flag-inactive", -30, 20, inactive)

	asleep := body(physics.BodyTypeDynamic, circle(0.5))
	asleep.Awake = false
	h.spawn("flag-asleep", -26, 20, asleep)

	noSleep := zeroG(circle(0.5))
	noSleep.SleepingAllowed = false
	h.spawn("flag-never-sleeps", -22, 20, noSleep)

	bullet := zeroG(circle(0.25))
	bullet.Bullet = true
	h.spawn("flag-bullet", -18, 20, bullet)

	locked := zeroG(box(0.5, 0.5))
	locked.FixedRotation = true
	h.spawnSpinning("flag-fixed-rotation", -14, 20, 3, locked)

	h.spawn("gravity-floor", -8, 30, body(physics.BodyTypeStatic, box(10, 1)))

	heavyG := body(physics.BodyTypeDynamic, circle(0.5))
	heavyG.GravityScale = 2.5
	h.spawn("flag-gravity-2.5", -10, 40, heavyG)

	upwards := body(physics.BodyTypeDynamic, circle(0.5))
	upwards.GravityScale = -0.75
	h.spawn("flag-gravity-negative", -6, 45, upwards)

	damped := zeroG(circle(0.5))
	damped.LinearDamping = 0.35
	damped.AngularDamping = 0.65
	h.spawnMoving("flag-damped", -2, 45, 4, 0, damped)

	h.spawn("kind-floor", 16, 50, body(physics.BodyTypeStatic, box(14, 1)))
	h.spawn("kind-static", 10, 60, body(physics.BodyTypeStatic, box(1, 1)))
	h.spawn("kind-dynamic", 14, 60, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
	h.spawnMoving("kind-kinematic", 18, 65, 0.4, 0, body(physics.BodyTypeKinematic, box(0.5, 0.5)))
	h.spawnMoving("kind-manual", 24, 65, 7, -3, body(physics.BodyTypeManual, box(0.5, 0.5)))

	h.spawn("shape-floor", -24, 70, body(physics.BodyTypeStatic, box(8, 1)))
	h.spawn("shape-circle", -30, 80, body(physics.BodyTypeDynamic, circle(0.65)))
	h.spawn("shape-box", -26, 80, body(physics.BodyTypeDynamic, box(0.4, 0.7)))
	h.spawn("shape-polygon", -22, 80, body(physics.BodyTypeDynamic,
		polygon(vec(-0.6, -0.4), vec(0.6, -0.4), vec(0.3, 0.5), vec(-0.3, 0.5))))
	h.spawn("shape-capsule", -18, 80, body(physics.BodyTypeDynamic,
		capsule(vec(-0.45, 0), vec(0.45, 0), 0.28)))
	h.spawn("shape-chain", -10, 80, body(physics.BodyTypeStatic,
		chain(vec(3, 0), vec(1, 0), vec(-1, 0), vec(-3, 0))))
	h.spawn("shape-chain-loop", 0, 80, body(physics.BodyTypeStatic,
		chainLoop(vec(-2, -2), vec(-2, 2), vec(2, 2), vec(2, -2))))
	h.spawn("shape-edge", 8, 80, body(physics.BodyTypeStatic, edge(vec(-2.5, 0), vec(2.5, 0))))

	h.spawn("compound-floor", 20, 90, body(physics.BodyTypeStatic, box(6, 1)))
	h.spawn("compound", 20, 100, body(physics.BodyTypeDynamic,
		withDensity(atOffset(box(0.4, 0.4), -1.2, 0), 3),
		rotatedBy(atOffset(box(0.9, 0.15), 0, 0.6), math.Pi/6),
		withFilter(asSensor(atOffset(circle(1.1), 1.2, 0)), 1<<41, 1<<41, 0),
	))

	h.spawn("filter-high-bits", -30, 120, body(physics.BodyTypeStatic,
		withFilter(box(1, 1), 1<<40, (1<<40)|(1<<55), 0)))
	h.spawn("filter-negative-group", -24, 120, body(physics.BodyTypeStatic,
		withFilter(box(1, 1), 0x20, 0xFF, -9)))
	h.spawn("filter-positive-group", -18, 120, body(physics.BodyTypeStatic,
		withFilter(box(1, 1), 0x40, 0xFF, 12)))

	h.spawn("sensor-gate", 0, 140, body(physics.BodyTypeStatic, asSensor(box(3, 3))))

	visitor := zeroG(circle(0.5))
	visitor.SleepingAllowed = false
	h.spawn("sensor-visitor", 0, 140, visitor)

	// Awake-mirror test pair: a sleeping body woken by a bouncy falling box must have Awake=true
	// mirrored into ECS by writeback so a snapshot rebuild does not freeze it mid-air.
	h.spawn("awake-drift-floor", 40, -80, body(physics.BodyTypeStatic, box(6, 1)))
	dormant := body(physics.BodyTypeDynamic, box(0.6, 0.6))
	dormant.Awake = false
	h.spawn("awake-drift-sleeper", 40, 200, dormant)
	h.spawn("awake-drift-waker", 40, 212,
		body(physics.BodyTypeDynamic, withRestitution(box(0.6, 0.6), 0.95)))
}

// -----------------------------------------------------------------------------
// Snapshot reflection plumbing and capture comparison
// -----------------------------------------------------------------------------

type captureRow struct {
	transform physics.Transform2D
	velocity  physics.Velocity2D
	body      physics.PhysicsBody2D
}

type worldCapture struct {
	rows       map[string]captureRow
	singletons int
}

func (c worldCapture) labels() []string {
	out := make([]string, 0, len(c.rows))
	for k := range c.rows {
		out = append(out, k)
	}

	sort.Strings(out)

	return out
}

func captureWorld(w *cardinal.World) worldCapture {
	rows := make(map[string]captureRow)

	for _, row := range probeBodies(w).All() {
		rows[row.A.Label] = captureRow{
			transform: *row.B,
			velocity:  *row.C,
			body:      cloneBody(*row.D),
		}
	}

	return worldCapture{rows: rows, singletons: physicsSingletons(w).Count()}
}

// checkAwakeIsNotStale verifies that writeback mirrors Box2D's awake state back into
// PhysicsBody2D.Awake so no moving active body is persisted with Awake=false.
func checkAwakeIsNotStale(t *testing.T, at worldCapture) {
	t.Helper()

	var stale []string

	for _, label := range at.labels() {
		row := at.rows[label]
		if row.body.Awake || !row.body.Active {
			continue
		}

		speed := math.Abs(row.velocity.Linear.X) + math.Abs(row.velocity.Linear.Y)
		if speed > 0.5 {
			stale = append(stale, fmt.Sprintf("%s (Awake=false, speed=%.2f)", label, speed))
		}
	}

	assert.Empty(t, stale, "moving bodies must not carry stale Awake=false")
}

// checkDeserialized requires the restored ECS to equal the snapshotted ECS exactly.
func checkDeserialized(t *testing.T, want, got worldCapture) {
	t.Helper()
	assert.Equal(t, 1, got.singletons, "physics singleton survives snapshot")
	assert.Equal(t, want.rows, got.rows, "snapshot round-trip changed fields")
}

// checkDrift requires every body to keep its PhysicsBody2D flags and stay within restoreDriftTol
// of the original world's position.
func checkDrift(t *testing.T, want, got worldCapture) {
	t.Helper()
	require.Len(t, got.rows, len(want.rows), "post-drift body count")

	for _, label := range want.labels() {
		w, g := want.rows[label], got.rows[label]
		assert.InDelta(t, w.transform.Position.X, g.transform.Position.X, restoreDriftTol, "%s position x", label)
		assert.InDelta(t, w.transform.Position.Y, g.transform.Position.Y, restoreDriftTol, "%s position y", label)

		w.body.Shapes, g.body.Shapes = nil, nil
		assert.Equal(t, w.body, g.body, "%s body flags diverged", label)
	}
}
