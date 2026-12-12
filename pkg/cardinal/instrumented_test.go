package cardinal_test

import "testing"

// skipWhenInstrumented skips a test that counts allocations in a build that changes what escapes
// to the heap: one with the race detector, and one instrumented for coverage, as CI's test job
// is, where a counter in every block keeps small functions from being inlined. The plain build
// runs these tests: `moon run world-engine:cardinal-allocs`.
func skipWhenInstrumented(t *testing.T) {
	t.Helper()

	if raceEnabled {
		t.Skip("the race detector changes what escapes to the heap")
	}

	if testing.CoverMode() != "" {
		t.Skip("coverage instrumentation changes what escapes to the heap")
	}
}
