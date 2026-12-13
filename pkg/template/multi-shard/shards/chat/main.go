// Run the chat world with a link to the other shards.
package main

import (
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/shardlink"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/chat"
	"github.com/argus-labs/world-engine/pkg/world"
)

func main() {
	opts := shardlink.FromEnv(bridge.ChatShard, chat.WireLock(), chat.WireCodecs())
	cfg := chat.Config{Project: opts.Project}
	opts.ModuleConfig = cfg.Encode()

	mods := shardlink.Modules(opts, chat.Modules(cfg)...)
	w := world.New(mods...)
	w.Run()
}
