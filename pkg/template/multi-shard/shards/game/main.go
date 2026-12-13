// Run the game world with a link to the other shards.
package main

import (
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/shardlink"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/game"
	"github.com/argus-labs/world-engine/pkg/world"
)

func main() {
	opts := shardlink.FromEnv(bridge.GameShard, game.WireLock(), game.WireCodecs())
	cfg := game.Config{Project: opts.Project}
	opts.ModuleConfig = cfg.Encode()

	mods := shardlink.Modules(opts, game.Modules(cfg)...)
	w := world.New(mods...)
	w.Run()
}
