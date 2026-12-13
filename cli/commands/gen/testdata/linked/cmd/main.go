// Command cmd is the shard binary of the linked game: what a game's main is.
package main

import (
	"github.com/argus-labs/world-engine/cli/commands/gen/testdata/linked"
	"github.com/argus-labs/world-engine/pkg/world/host"
)

func main() {
	opts := host.FromEnv()
	opts.Lock, opts.Codecs = linked.WireLock(), linked.WireCodecs()

	host.Main(opts, linked.Modules()...)
}
