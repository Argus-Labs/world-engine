// Package platform is the fixture of the build selections: its files differ between the builds
// vet checks, and only the arm64 file breaks a rule.
package platform

// Step advances a counter by the time the platform reports.
func Step(n int64) int64 {
	return n + now()
}
