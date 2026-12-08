// Package next is the staging root for the next-generation Cardinal runtime.
//
// Everything below it is built without importing today's pkg/cardinal. The deterministic core
// (pkg/next/cardinal) depends on the standard library and pkg/immutable only; boundary_test.go
// enforces both rules.
package next
