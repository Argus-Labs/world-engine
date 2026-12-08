package mathcall

import (
	"math"
	"testing"
)

// Test files are outside the rule: no diagnostics here.
func TestSin(t *testing.T) {
	if math.Sin(0) != 0 {
		t.Fatal("sin")
	}
}
