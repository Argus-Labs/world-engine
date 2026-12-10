// Ported to Go from Box2D v3.2.0 (https://github.com/erincatto/box2d) — file src/core.c, src/core.h, include/box2d/base.h.

package box2d

// assert mirrors B2_ASSERT. Assertions are compiled out when debugAsserts is
// false (the default build; the box2d_asserts build tag flips it — see
// core_asserts_off.go), but the condition is still EVALUATED at the call
// site unless the caller guards it. Upstream's release macro is `((void)0)`,
// which discards the expression unevaluated, so match it per site by cost:
// a bare assert(...) is fine when the condition inlines to nothing (field
// compares, IsValidFloat), but a condition that does real work — the
// multi-line validators (IsValidVec2/AABB/Rotation/Transform/Ray/Plane,
// ValidateHull) exceed the inline budget and survive as real calls in the
// release binary — must be wrapped in `if debugAsserts { ... }` so the
// compile-time const folds the whole evaluation away.
func assert(cond bool) {
	if debugAsserts && !cond {
		panic("box2d: assertion failed")
	}
}

// requireInitialized enforces the public API precondition that a definition
// struct was produced by its Default* constructor. It replaces the upstream
// b2_secretCookie/internalValue assert for the exported creation functions and
// is always enabled, independent of debugAsserts.
//
// It panics rather than returning an error on purpose: this reports a
// programmer error (a zero-value definition literal) rather than a runtime
// condition, it matches upstream's assert intent, and every creation function
// it guards returns only an id.
func requireInitialized(ok bool, defName, ctorName string) {
	if !ok {
		panic("box2d: " + defName + " was not initialized by " + ctorName +
			" (zero-value definition structs are not valid; see " + ctorName + ")")
	}
}

// requireValidDefField enforces a public API precondition on a single
// definition field whose bad value would silently corrupt the simulation
// instead of failing loudly. Like requireInitialized it is always enabled.
// requirement describes what the field must satisfy, in words.
func requireValidDefField(ok bool, defName, fieldName, requirement string) {
	if !ok {
		panic("box2d: " + defName + "." + fieldName + " is invalid: " + requirement)
	}
}

// Version mirrors b2Version from base.h.
type Version struct {
	Major    int
	Minor    int
	Revision int
}

// HashInit is the starting value for the djb2 hash (upstream B2_HASH_INIT).
const HashInit = 5381

// Hash is the simple djb2 hash function used for determinism testing (upstream b2Hash).
func Hash(hash uint32, data []byte) uint32 {
	result := hash
	for i := range data {
		result = (result << 5) + result + uint32(data[i])
	}

	return result
}

// lengthUnitsPerMeter is the port of upstream's b2_lengthUnitsPerMeter global
// fixed at its default value of 1.0 (meters).
var lengthUnitsPerMeter = 1.0

// GetLengthUnitsPerMeter returns the current length units per meter (upstream b2GetLengthUnitsPerMeter).
func GetLengthUnitsPerMeter() float64 {
	return lengthUnitsPerMeter
}
