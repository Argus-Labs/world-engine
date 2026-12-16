// Command arena serves the same race to browser and Unity clients.
package main

import (
	"github.com/argus-labs/world-engine/examples/arena/server/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/sync"
)

func main() {
	world.Main(game.Definition(func(opts *server.Options) {
		opts.Interest = sync.Nearby(6, func(racer game.Racer) (float64, float64) {
			return float64(racer.X), 0
		})
	}))
}
