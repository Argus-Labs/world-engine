// Package seeded is the fixture of the `world vet` tests: a small simulation package with exactly
// one violation of every rule, next to code that is clean or allowed. It lives under testdata so
// that no normal build, test run or lint run takes it for real code.
package seeded

import (
	"math"
	"time"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Body is a component.
type Body struct {
	Position float64
	Velocity float64
}

// State is what the helpers below carry from tick to tick.
type State struct {
	Position float64
	Velocity float64
	Scores   map[string]int
	Elapsed  time.Duration
}

// Step advances the state by dt seconds.
//
//go:noinline
func Step(s *State, dt, drag float64) int {
	// Not a finding: fused multiply-adds are not checked.
	s.Position = s.Position + s.Velocity*dt

	// Not a finding: math functions are not checked.
	s.Velocity *= math.Pow(drag, dt)

	// Not a finding: float-to-integer conversions are not checked.
	cell := int(s.Position)

	best := ""

	// maprange: map order.
	for name := range s.Scores {
		best = name
	}

	// nondet: the wall clock.
	s.Elapsed = time.Since(time.Unix(0, 0))

	return cell + len(best)
}

// Mover is a system that keeps a count in a field of its own, which is not state.
type Mover struct {
	Bodies cardinal.Write[Body]

	moved int
}

// Run implements the system.
func (s *Mover) Run(cardinal.Tick) {
	for e, body := range s.Bodies.All() {
		body.Position += float64(body.Velocity * 0.05)
		s.Bodies.Set(e, body)

		// sysstate: a write to a non-handle field of the system.
		s.moved++
	}
}

// Stamp is allowed to read the clock, and says why: `world vet` honours the comment.
func Stamp() int64 {
	//cardinal:allow nondet the fixture shows an allowed finding; the value never reaches state
	return time.Now().UnixNano()
}

// Sum is allowed to range over a map, in the doc comment's way, which covers the function.
//
//cardinal:allow maprange a sum does not depend on the order of its terms
func Sum(scores map[string]int) int {
	total := 0
	for _, score := range scores {
		total += score
	}

	return total
}

// Unexplained carries an escape hatch that gives no reason: it allows nothing, and is itself
// reported.
func Unexplained(scores map[string]int) int {
	// directive: no reason given.
	//cardinal:allow maprange
	return len(scores)
}
