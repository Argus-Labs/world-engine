// Command shard is the Rampage example as a game ships it: one process that serves the combat
// port, driven by the arena, to its players, with a journal on disk.
//
// It is configured from the environment: the CARDINAL_ variables package host documents, and the
// RAMPAGE_ variables package game documents. With no arguments it serves until it is told to
// stop; `shard replay --journal <dir>`, `shard schedule` and `shard version` are host.Main's
// other modes.
//
// A shard listens on CARDINAL_LISTEN, which is port 5000 on every interface unless it is set.
// On a machine that is shared, give it a port of its own, or let the system pick one:
//
//	CARDINAL_LISTEN=127.0.0.1:0 CARDINAL_JOURNAL_DIR=/var/tmp/rampage-journal shard
//
// The line it logs when it serves names the address it got.
package main

import (
	"fmt"
	"os"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/shard/game"
)

func main() {
	cfg, err := game.ConfigFromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(host.ExitUsage)
	}

	mods, err := game.Modules(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(host.ExitUsage)
	}

	host.Wire(game.WireLock(), game.WireCodecs()...)
	host.Configure(game.Configure(cfg))
	host.Main(mods...)
}
