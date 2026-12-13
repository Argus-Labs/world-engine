// Run the game world with a link to the other shards.
package main

import (
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/shardlink"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/game"
	"github.com/argus-labs/world-engine/pkg/world"
)

func main() {
	cfg := game.Config{Project: shardlink.Project()}
	link := shardlink.Configure(bridge.GameShard, cfg.Project, cfg.Encode())

	world.Main(game.Definition(cfg, link))
}
