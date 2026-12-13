// The chat shard: the modules of package chat, served by the World host, with a link to the
// project's other shards.
//
// With no arguments the binary serves the shard, configured by the WORLD_* environment
// variables and NATS_URL. `replay`, `schedule` and `version` are the host's other modes, which
// `world replay` and `world schedule` run.
package main

import (
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/shardlink"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/chat"
	"github.com/argus-labs/world-engine/pkg/world/host"
)

func main() {
	opts := host.FromEnv()
	opts.Lock, opts.Codecs = chat.WireLock(), chat.WireCodecs()
	shardlink.Configure(&opts, bridge.ChatShard)

	cfg := chat.Config{Project: opts.Project}
	opts.ModuleConfig = cfg.Encode()

	host.Main(opts, chat.Modules(cfg)...)
}
