// Command cardinal-vet checks the determinism rules of simulation packages and prints a report.
//
//	go run ./pkg/next/cardinal/vet/cmd/cardinal-vet ./path/to/game/...
//
// It reports by default and exits 0; with -enforce it exits 1 when there are findings. See package
// vet for the rules.
package main

import (
	"context"
	"os"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet"
)

func main() {
	os.Exit(vet.Main(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
