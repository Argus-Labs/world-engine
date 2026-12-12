// Command cmd is the shard binary of the linked game: what a game's main is.
package main

import (
	"github.com/argus-labs/world-engine/cli/commands/gen/testdata/linked"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
)

func main() {
	host.Wire(linked.WireLock(), linked.WireCodecs()...)
	host.Main(linked.Modules()...)
}
