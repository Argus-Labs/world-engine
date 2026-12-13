// Run the chat world with a link to the other shards.
package main

import (
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/shardlink"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/chat"
	"github.com/argus-labs/world-engine/pkg/world"
)

func main() {
	cfg := chat.Config{Project: shardlink.Project()}
	link := shardlink.Configure(bridge.ChatShard, cfg.Project, cfg.Encode())

	world.Main(chat.Definition(cfg, link))
}
