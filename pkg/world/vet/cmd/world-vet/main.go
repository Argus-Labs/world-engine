// Command world-vet checks the determinism rules of simulation packages and prints a report.
//
//	go run ./pkg/world/vet/cmd/world-vet ./path/to/game/...
//
// It reports by default and exits 0; with -enforce it exits 1 when there are findings. See package
// vet for the rules.
package main

import (
	"context"
	"os"

	"github.com/argus-labs/world-engine/pkg/world/vet"
)

func main() {
	os.Exit(vet.Main(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
