//go:build amd64 && !amd64.v3

package physics2d_test

// goldenBuild reports whether this build is the one the golden files are recorded on: plain
// amd64, where the compiler fuses no multiply-add in package math.
const goldenBuild = true
