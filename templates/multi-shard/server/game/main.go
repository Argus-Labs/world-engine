// Run the game world with a link to the other shards.
package main

import (
	"github.com/argus-labs/world-engine/templates/multi-shard/internal/bridge"
	"github.com/argus-labs/world-engine/templates/multi-shard/internal/shardlink"
	"github.com/argus-labs/world-engine/templates/multi-shard/server/game/game"
	"github.com/argus-labs/world-engine/world"
)

func main() {
	cfg := game.Config{Project: shardlink.Project()}
	link := shardlink.Configure(bridge.GameShard, cfg.Project, cfg.Encode())

	world.Main(game.Definition(cfg, link))
}
