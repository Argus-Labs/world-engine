//go:build !amd64 || amd64.v3

package detmath_test

// mathIsUnfused is false on the targets where the compiler fuses multiply-adds in package math
// itself (arm64, and amd64 from GOAMD64=v3): there math is a few ulp away from the unfused
// results this package returns, and only the difference can be measured.
const mathIsUnfused = false
