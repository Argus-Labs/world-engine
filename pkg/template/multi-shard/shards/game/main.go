// The game shard: the modules of package game, served by the World host, with a link to the
// project's other shards.
//
// With no arguments the binary serves the shard, configured by the WORLD_* environment
// variables and NATS_URL. `replay`, `schedule` and `version` are the host's other modes, which
// `world replay` and `world schedule` run.
package main

import (
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/shardlink"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/game"
	"github.com/argus-labs/world-engine/pkg/world/host"
)

func main() {
	opts := host.FromEnv()
	opts.Lock, opts.Codecs = game.WireLock(), game.WireCodecs()
	shardlink.Configure(&opts, bridge.GameShard)

	cfg := game.Config{Project: opts.Project}
	opts.ModuleConfig = cfg.Encode()

	host.Main(opts, game.Modules(cfg)...)
}
