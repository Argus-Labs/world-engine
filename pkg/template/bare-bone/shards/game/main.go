// The game shard: the modules of package game, served by the World host.
//
// With no arguments the binary serves the shard, configured by the WORLD_* environment
// variables. `replay`, `schedule` and `version` are the host's other modes, which `world replay`
// and `world schedule` run.
package main

import (
	"github.com/argus-labs/world-engine/pkg/template/bare-bone/shards/game/game"
	"github.com/argus-labs/world-engine/pkg/world/host"
)

func main() {
	opts := host.FromEnv()
	opts.Lock, opts.Codecs = game.WireLock(), game.WireCodecs()

	host.Main(opts, game.Modules()...)
}
