// Package fused is the seeded violation for the assembly scan: every shape below is one the Go
// compiler may fuse into a single multiply-add instruction, next to explicitly rounded shapes it
// must leave alone. It lives under testdata so no normal build compiles it.
package fused

// MulAdd64 fuses on arm64 (FMADDD) and on amd64 at GOAMD64=v3 (VFMADD231SD).
//
//go:noinline
func MulAdd64(a, b, c float64) float64 { return a*b + c }

// MulSub64 fuses on arm64 only (FNMSUBD): amd64 has no rule for the subtract forms.
//
//go:noinline
func MulSub64(a, b, c float64) float64 { return a*b - c }

// SubMul64 fuses on arm64 only (FMSUBD).
//
//go:noinline
func SubMul64(a, b, c float64) float64 { return c - a*b }

// MulAddLocal64 carries the product through a local, which does not round it.
//
//go:noinline
func MulAddLocal64(a, b, c float64) float64 {
	t := a * b

	return t + c
}

// MulAddAssign64 fuses through a compound assignment.
//
//go:noinline
func MulAddAssign64(a, b, c float64) float64 {
	c += a * b

	return c
}

// scale64 returns an unrounded product; it is inlined into MulAddInlined64.
func scale64(v, s float64) float64 { return v * s }

// MulAddInlined64 fuses once scale64 is inlined: the product meets the add in the caller.
//
//go:noinline
func MulAddInlined64(a, b, c float64) float64 { return c + scale64(a, b) }

// MulAdd32 fuses on both targets (FMADDS, VFMADD231SS).
//
//go:noinline
func MulAdd32(a, b, c float32) float32 { return a*b + c }

// MulSub32 fuses on arm64 only (FNMSUBS).
//
//go:noinline
func MulSub32(a, b, c float32) float32 { return a*b - c }

// SubMul32 fuses on arm64 only (FMSUBS).
//
//go:noinline
func SubMul32(a, b, c float32) float32 { return c - a*b }

// MulAddRounded64 is clean: the explicit conversion rounds the product, which forbids fusion.
//
//go:noinline
func MulAddRounded64(a, b, c float64) float64 { return float64(a*b) + c }

// SubMulRounded64 is clean.
//
//go:noinline
func SubMulRounded64(a, b, c float64) float64 { return c - float64(a*b) }

// MulAddRounded32 is clean.
//
//go:noinline
func MulAddRounded32(a, b, c float32) float32 { return float32(a*b) + c }

// roundedScale64 rounds what it returns, so it stays clean after inlining.
func roundedScale64(v, s float64) float64 { return float64(v * s) }

// MulAddInlinedRounded64 is clean: the inlined helper rounds its product.
//
//go:noinline
func MulAddInlinedRounded64(a, b, c float64) float64 { return c + roundedScale64(a, b) }
