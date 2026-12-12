package physics2d_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/box2d"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The module does not relay Box2D's begin and end events. It compares the pairs touching after
// each step with the list it keeps in the tables, because that is the only scheme a rebuilt
// world can continue. This test checks the scheme against Box2D's own events where the two can
// be compared: a world that is never rebuilt, with no chains (Box2D reports each segment of a
// chain, the module one pair per collider slot) and no shape destroyed (Box2D reports no end for
// one). There, tick for tick, the signals must be exactly Box2D's events.

func differentialKey(kind string, w *box2d.World, a, b box2d.ShapeID) string {
	ea, eb := w.BodyUserData(w.ShapeBody(a)), w.BodyUserData(w.ShapeBody(b))
	sa, sb := w.ShapeUserData(a), w.ShapeUserData(b)

	if ea > eb || (ea == eb && sa > sb) {
		ea, eb, sa, sb = eb, ea, sb, sa
	}

	return fmt.Sprintf("%s %d.%d %d.%d", kind, ea, sa, eb, sb)
}

func differentialSignals(events []loggedEvent) []string {
	names := map[eventKind]string{
		contactBegin: "begin", contactEnd: "end", triggerBegin: "enter", triggerEnd: "leave",
	}
	out := make([]string, 0, len(events))

	for _, ev := range events {
		c := ev.payload
		out = append(out, fmt.Sprintf("%s %d.%d %d.%d", names[ev.kind], c.EntityA, c.ShapeA, c.EntityB, c.ShapeB))
	}

	slices.Sort(out)

	return out
}

func TestSignalsMatchBox2DEvents(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	h.spawn("floor", 0, -0.5, body(physics.BodyTypeStatic, box(16, 0.5)))
	h.spawn("left", -16, 10, body(physics.BodyTypeStatic, box(0.5, 10)))
	h.spawn("right", 16, 10, body(physics.BodyTypeStatic, box(0.5, 10)))
	h.spawn("band", 0, 4, body(physics.BodyTypeStatic, asSensor(box(16, 0.5))))
	h.spawnMoving("paddle", -10, 1.5, 4, 0, body(physics.BodyTypeKinematic, box(1.5, 0.25)))

	r := matrixDraw(7, 0, 1)
	for i := range 36 {
		shape := withRestitution(matrixShape(i), r.between(0, 0.7))
		if i%9 == 0 {
			shape = asSensor(shape)
		}

		h.spawnMoving(fmt.Sprintf("body-%d", i), r.between(-13, 13), r.between(6, 18),
			r.between(-5, 5), r.between(-3, 3), body(physics.BodyTypeDynamic, shape))
	}

	total, repeated := 0, 0

	for range 420 {
		before := len(h.events)
		h.tick()
		signals := differentialSignals(h.events[before:])

		events := make([]string, 0, len(signals))
		listed := 0

		h.query(func(q physics.Query) {
			w := physics.WorldOf(q)
			require.NotNil(t, w)

			events = events[:0]

			contacts := w.ContactEvents()
			for _, ev := range contacts.BeginEvents {
				events = append(events, differentialKey("begin", w, ev.ShapeIDA, ev.ShapeIDB))
			}

			for _, ev := range contacts.EndEvents {
				events = append(events, differentialKey("end", w, ev.ShapeIDA, ev.ShapeIDB))
			}

			sensors := w.SensorEvents()
			for _, ev := range sensors.BeginEvents {
				events = append(events, differentialKey("enter", w, ev.SensorShapeID, ev.VisitorShapeID))
			}

			for _, ev := range sensors.EndEvents {
				events = append(events, differentialKey("leave", w, ev.SensorShapeID, ev.VisitorShapeID))
			}

			// Box2D now and then lists one sensor event twice in a step. The module sends one
			// signal for a pair, so the repeats are dropped here, and counted.
			slices.Sort(events)
			listed = len(events)
			events = slices.Compact(events)
		})

		require.Equal(t, events, signals, "tick %d", h.w.Shard().TickNum())

		total += len(signals)
		repeated += listed - len(events)
	}

	t.Logf("Box2D listed %d events twice", repeated)

	var counts [4]int
	for _, ev := range h.events {
		counts[ev.kind]++
	}

	t.Logf("%d signals matched: begin=%d end=%d enter=%d leave=%d", total,
		counts[contactBegin], counts[contactEnd], counts[triggerBegin], counts[triggerEnd])

	for kind, n := range counts {
		assert.Positive(t, n, "the scene sent no signal of kind %d", kind)
	}
}
