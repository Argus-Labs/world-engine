// The chat shard: the modules of package chat, served by the Cardinal host, with a link to the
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
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/chat"
)

func main() {
	cfg := chat.Config{Project: shardlink.Project()}

	host.Wire(chat.WireLock(), chat.WireCodecs()...)
	host.Configure(shardlink.Configure(bridge.ChatShard))
	host.Configure(func(opts *host.Options) { opts.ModuleConfig = cfg.Encode() })
	host.Main(chat.Modules(cfg)...)
}
