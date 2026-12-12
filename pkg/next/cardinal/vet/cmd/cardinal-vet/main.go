// Command cardinal-vet runs the named determinism checks of package vet over simulation packages
// and prints a report.
//
//	go run ./pkg/next/cardinal/vet/cmd/cardinal-vet ./path/to/game/...
//
// It reports by default and exits 0; with -enforce it exits 1 when there are findings. A clean run
// is not proof of replay. See package vet for the checks and what they leave out.
package main

import (
	"context"
	"os"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet"
)

func main() {
	os.Exit(vet.Main(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
