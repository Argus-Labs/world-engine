package game

import (
	"math"
	"testing"
	"time"
)

// Test files are outside the source rules; the scan reaches them only when asked to.
func TestStep(t *testing.T) {
	started := time.Now()
	s := &State{Velocity: math.Sin(1)}

	if Step(s, 0.5, 0.9) < 0 || time.Since(started) < 0 {
		t.Fatal("step")
	}
}

//go:noinline
func lerp(a, b, t float64) float64 { return a + (b-a)*t }

func TestLerp(t *testing.T) {
	if lerp(0, 2, 0.5) != 1 {
		t.Fatal("lerp")
	}
}
