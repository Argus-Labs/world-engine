// The game shard: the modules of package game, served by the Cardinal host.
//
// With no arguments the binary serves the shard, configured by the CARDINAL_* environment
// variables. `replay`, `schedule` and `version` are the host's other modes, which `world replay`
// and `world schedule` run.
package main

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/template/next-basic/shards/game/game"
)

func main() {
	host.Wire(game.WireLock(), game.WireCodecs()...)
	host.Main(game.Modules()...)
}
