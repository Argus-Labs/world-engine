package detmath_test

import (
	"math"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
	"github.com/stretchr/testify/require"
)

// Sin, Cos, Sincos, Tan, Atan and Atan2 are ports of the pure-Go functions of package math with
// the fusion taken out. Where math itself is compiled without fusion they must return the bits
// math returns, so that replacing math.Sin with detmath.Sin changes nothing there.

// TestTrigEqualsMath compares the ports with package math on the table sweep and on the dense
// sweep of every function, 262,144 inputs each. On amd64 below GOAMD64=v3 every result that is
// not a NaN must be bit-identical. Where math returns a NaN this package must return the
// canonical NaN, whatever bits math's NaN has: that is the one difference, it is deliberate (see
// the package comment), and the test counts it. On the other targets math is compiled with fused
// multiply-adds, so the test only reports how far it is from this package.
func TestTrigEqualsMath(t *testing.T) {
	t.Parallel()

	for _, table := range goldenTables() {
		if table.std == nil {
			continue
		}

		t.Run(table.name, func(t *testing.T) {
			t.Parallel()

			var (
				results, nans, otherNaNs, differing int
				worst                               uint64
				example                             string
			)

			compare := func(in []uint64) {
				got, want := table.eval(in), table.std(in)

				for k := range got {
					results++

					if math.IsNaN(floatOf(want[k])) {
						nans++

						if got[k] != canonicalNaN {
							t.Fatalf("%s(%s) = %016x, want the canonical NaN", table.name, formatRow(in), got[k])
						}

						// math returns a NaN argument as it is, or its own NaN, 0x7FF8000000000001.
						if want[k] != canonicalNaN {
							otherNaNs++
						}

						continue
					}

					if got[k] == want[k] {
						continue
					}

					differing++

					if d := ulps(floatOf(got[k]), floatOf(want[k])); d > worst {
						worst = d
						example = formatRow(in) + " -> " + formatRow(got) + ", math " + formatRow(want)
					}
				}
			}

			for _, row := range table.inputs() {
				compare(row)
			}

			table.eachDense(compare)

			t.Logf("%s: %d results; %d are NaN in package math and the canonical NaN here, %d of them with other bits "+
				"in math; of the rest, %d differ from package math, by at most %d ulp",
				table.name, results, nans, otherNaNs, differing, worst)

			if mathIsUnfused {
				require.Zero(t, differing,
					"package math is unfused on this target, so the port must match it bit for bit; worst: %s", example)
			}
		})
	}
}

// TestSincosMatchesSinAndCos pins what the comment of Sincos promises: the bits of Sin and Cos.
func TestSincosMatchesSinAndCos(t *testing.T) {
	t.Parallel()

	table := goldenTables()[0]
	require.Equal(t, "sincos", table.name)

	checked := 0

	check := func(in []uint64) {
		x := floatOf(in[0])
		sin, cos := detmath.Sincos(x)

		if bitsOf(sin) != bitsOf(detmath.Sin(x)) || bitsOf(cos) != bitsOf(detmath.Cos(x)) {
			t.Fatalf("Sincos(%v) = %v, %v but Sin is %v and Cos is %v", x, sin, cos, detmath.Sin(x), detmath.Cos(x))
		}

		checked++

		// And math.Sincos, where package math is unfused and the result is a number.
		if stdSin, stdCos := math.Sincos(x); mathIsUnfused && !math.IsNaN(stdSin) {
			if bitsOf(sin) != bitsOf(stdSin) || bitsOf(cos) != bitsOf(stdCos) {
				t.Fatalf("Sincos(%v) = %v, %v but math.Sincos returns %v, %v", x, sin, cos, stdSin, stdCos)
			}
		}
	}

	for _, row := range table.inputs() {
		check(row)
	}

	table.eachDense(check)

	t.Logf("Sincos: %d arguments, every result identical to Sin and Cos", checked)
}
