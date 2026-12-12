// Package broken does not type-check. The driver must refuse it instead of reporting it clean.
package broken

// Half returns half of x.
func Half(x float64) int {
	return x / 2
}
