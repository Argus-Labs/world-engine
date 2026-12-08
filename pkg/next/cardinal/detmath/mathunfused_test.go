//go:build amd64 && !amd64.v3

package detmath_test

// mathIsUnfused reports whether the pure-Go functions of package math are compiled without fused
// multiply-adds on this target. That is the case on amd64 below GOAMD64=v3, where the compiler
// has no such instruction to emit: there the ports in this package must return the bits math
// returns.
const mathIsUnfused = true
