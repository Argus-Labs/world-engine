// Package broken does not type-check. `world vet` must say that it could not check it, and not
// report it clean.
package broken

// Half returns half of x.
func Half(x float64) int {
	return x / 2
}
