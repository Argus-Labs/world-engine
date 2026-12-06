// The game shard: the modules of package game, served by the Cardinal host, with a link to the
// project's other shards.
//
// With no arguments the binary serves the shard, configured by the CARDINAL_* environment
// variables and NATS_URL. `replay`, `schedule` and `version` are the host's other modes, which
// `world replay` and `world schedule` run.
package main

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/shardlink"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/game"
)

func main() {
	cfg := game.Config{Project: shardlink.Project()}

	host.Wire(game.WireLock(), game.WireCodecs()...)
	host.Configure(shardlink.Configure(bridge.GameShard))
	host.Configure(func(opts *host.Options) { opts.ModuleConfig = cfg.Encode() })
	host.Main(game.Modules(cfg)...)
}
