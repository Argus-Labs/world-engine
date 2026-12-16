// Command world-vet runs the named determinism checks of package vet over simulation packages
// and prints a report.
//
//	go run ./world/vet/cmd/world-vet ./path/to/game/...
//
// It reports by default and exits 0; with -enforce it exits 1 when there are findings. A clean run
// is not proof of replay. See package vet for the checks and what they leave out.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/argus-labs/world-engine/world/vet"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := vet.Main(ctx, os.Args[1:], os.Stdout, os.Stderr)

	stop()
	os.Exit(code)
}
