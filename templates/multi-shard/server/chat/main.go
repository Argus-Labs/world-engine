// Run the chat world with a link to the other shards.
package main

import (
	"github.com/argus-labs/world-engine/templates/multi-shard/internal/bridge"
	"github.com/argus-labs/world-engine/templates/multi-shard/internal/shardlink"
	"github.com/argus-labs/world-engine/templates/multi-shard/server/chat/chat"
	"github.com/argus-labs/world-engine/world"
)

func main() {
	cfg := chat.Config{Project: shardlink.Project()}
	link := shardlink.Configure(bridge.ChatShard, cfg.Project, cfg.Encode())

	world.Main(chat.Definition(cfg, link))
}
