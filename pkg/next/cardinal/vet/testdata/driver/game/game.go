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
	// fma: the product reaches the add unrounded.
	s.Position = s.Position + s.Velocity*dt

	// mathcall: not in the exact set.
	s.Velocity *= math.Pow(drag, dt)

	// floatconv: out-of-range values convert differently per architecture.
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

// below has a subtract and no product.
func below(v float64) float64 {
	return math.Floor(v - 0.5)
}

// Cell passes a product to below. Once below is inlined here the two fuse, and the compiler
// attributes the instruction to the line of the subtract.
//
//go:noinline
func Cell(x, size float64) float64 {
	return below(x * size)
}
