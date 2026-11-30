package cardinal

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/testhook"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWithName_DistinguishesClosuresFromTheSameFactory(t *testing.T) {
	t.Parallel()

	factory := func(counter *int) func(*World) {
		return func(*World) { *counter++ }
	}

	var (
		a, b int
		rec  testhook.Recorder
	)

	w, err := newHarnessTestWorld(zerolog.NewTestWriter(t), func(w *World) {
		w.AddSystem(factory(&a), WithName("counter-a"))
		w.AddSystem(factory(&b), WithName("counter-b"))
	}, &rec)
	require.NoError(t, err)

	var names []string

	for _, sched := range w.schedules() {
		for _, sys := range sched.systems {
			names = append(names, sys.name)
		}
	}

	assert.Equal(t, []string{"counter-a", "counter-b"}, names)

	harnessStep(w, &rec, w.tickECS)
	assert.Equal(t, 1, a)
	assert.Equal(t, 1, b)
}
