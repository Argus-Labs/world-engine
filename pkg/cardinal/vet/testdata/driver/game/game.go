// Package game is the fixture of the driver tests: a small simulation package with exactly one
// violation of each rule the driver can find in a module, next to code that is clean or allowed.
// It lives under testdata so no normal build compiles it.
package game

import (
	"math"
	"time"
)

// State is what the simulation carries from tick to tick.
type State struct {
	Position float64
	Velocity float64
	Scores   map[string]int
	Elapsed  time.Duration
}

// asmSum is implemented in assembly, which no check can see into.
func asmSum(a, b float64) float64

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

	// maprange: map order.
	best := ""
	for name := range s.Scores {
		best = name
	}

	// nondet: the wall clock.
	s.Elapsed = time.Since(time.Unix(0, 0))

	return cell + len(best)
}

// Clean does the same work within the rules.
//
//go:noinline
func Clean(s *State, dt float64) float64 {
	s.Position += float64(s.Velocity * dt)
	s.Velocity = math.Max(math.Abs(s.Velocity), 1)

	total := 0
	//cardinal:allow maprange a sum does not depend on the order of its terms
	for _, score := range s.Scores {
		total += score
	}

	return asmSum(math.Floor(s.Position), float64(total))
}
