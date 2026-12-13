package worldtest_test

// Independent M1 review (lane m1r): FINDINGS in the harness.
//
// Every test in this file is expected to FAIL on base 31f50a61 and to pass once the finding it
// names is fixed. The write-up is reviews/m1-review.md.

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/worldtest"
)

// rvRuns is state a system keeps outside the world. It differs between the harness's two worlds on
// every tick, so anything a system derives from it is nondeterministic.
var rvRuns int

type rvNoise struct{ N int }

type rvKnock struct{}

type rvCell struct{ V int64 }

// rvLeakyOutputSystem lets hidden state decide what it emits and how it replies, and never lets it
// reach a table or singleton.
type rvLeakyOutputSystem struct {
	Cmds  world.Cmds[rvKnock]
	Out   world.Emit[rvNoise]
	Cells world.Write[rvCell]
	Emits bool
}

func (s rvLeakyOutputSystem) Run(world.Tick) {
	rvRuns++

	if s.Emits {
		s.Out.Send(rvNoise{N: rvRuns})
	}

	s.Cmds.Each(func(world.Cmd[rvKnock]) error {
		if !s.Emits && rvRuns%2 == 0 {
			return world.Reject("rv: not this time")
		}

		return nil
	})
}

func rvLeakyOutputModule(emits bool) world.ModuleDef {
	return world.Module("rv",
		world.Component[rvCell](),
		world.Command[rvKnock](),
		world.Event[rvNoise](),
		world.System(rvLeakyOutputSystem{Emits: emits}),
	)
}

// rvFatal records Fatalf instead of failing, so a test can check that the harness would have failed.
type rvFatal struct {
	testing.TB

	message string
}

type rvFatalSignal struct{}

func (*rvFatal) Helper() {}

func (r *rvFatal) Fatalf(format string, args ...any) {
	r.message = fmt.Sprintf(format, args...)

	panic(rvFatalSignal{})
}

func rvFatalMessage(t *testing.T, f func(tb testing.TB)) string {
	t.Helper()

	rec := &rvFatal{TB: t}

	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(rvFatalSignal); !ok {
					panic(r)
				}
			}
		}()

		f(rec)
	}()

	return rec.message
}

// TestReviewFinding_TwinCheckIgnoresOutputs: the harness promises to catch "a system that depends
// on anything but its inputs and the world's state" by running a second world, and the plan's
// determinism rule is state(N) = F(state(N-1), input(N), config) for everything a tick produces.
// step compares the two worlds' digests only (worldtest.go step), and events, replies and the
// ChangeSet are not in the digest. A system whose events or replies depend on hidden state passes
// every tick, although its two runs told clients different things.
//
// These subtests share rvRuns, so they do not run in parallel.
func TestReviewFinding_TwinCheckIgnoresOutputs(t *testing.T) {
	t.Run("events", func(t *testing.T) {
		rvRuns = 0

		msg := rvFatalMessage(t, func(tb testing.TB) {
			w := worldtest.New(tb, rvLeakyOutputModule(true))
			w.Tick()
		})

		assert.NotEmpty(t, msg, "the two worlds emitted different events and the harness said nothing")
	})

	t.Run("replies", func(t *testing.T) {
		rvRuns = 0

		msg := rvFatalMessage(t, func(tb testing.TB) {
			w := worldtest.New(tb, rvLeakyOutputModule(false))
			res := w.Send(w.Player("a"), rvKnock{})
			w.Tick()

			// The first world accepted the command and the second rejected it.
			assert.NoError(t, res.Err())
		})

		assert.NotEmpty(t, msg, "one world accepted a command the other rejected and the harness said nothing")
	})
}
