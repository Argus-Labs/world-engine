// Command wake runs a shared boat course.
package main

import (
	"github.com/argus-labs/world-engine/examples/wake/server/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/sync"
)

func main() {
	// The whole crew stays visible across the course. Pace remote movement
	// while keeping the local boat and its input cursor on the same tick.
	world.Main(game.Definition(func(opts *server.Options) {
		opts.Interest = func(*world.World) sync.Interest {
			return sync.LimitUpdates[game.Skiff](nil, 96, nil)
		}
	}))
}
