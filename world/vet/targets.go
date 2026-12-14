package vet

// Target is one build selection the source analyzers check a package's files as: build
// constraints choose the files, so a file for one architecture is checked wherever vet runs.
type Target struct {
	Name   string // label: "arm64", "amd64"
	GOOS   string
	GOARCH string
}

// DefaultTargets returns the builds a run checks unless told otherwise: the two architectures the
// engine runs on.
func DefaultTargets() []Target {
	return []Target{
		{Name: "arm64", GOOS: "linux", GOARCH: "arm64"},
		{Name: "amd64", GOOS: "linux", GOARCH: "amd64"},
	}
}

func (t Target) env() []string {
	return []string{"GOOS=" + t.GOOS, "GOARCH=" + t.GOARCH}
}
