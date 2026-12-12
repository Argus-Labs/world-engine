//go:build !amd64 || amd64.v3

package physics2d_test

// goldenBuild is false on arm64 and on amd64 from GOAMD64=v3, where the compiler fuses
// multiply-adds in package math, so rotations come out with other bits than in the golden files.
const goldenBuild = false
