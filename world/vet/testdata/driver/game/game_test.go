package game

import (
	"math"
	"testing"
	"time"
)

// Test files are outside the source rules.
func TestStep(t *testing.T) {
	started := time.Now()
	s := &State{Velocity: math.Sin(1)}

	if Step(s, 0.5, 0.9) < 0 || time.Since(started) < 0 {
		t.Fatal("step")
	}
}
