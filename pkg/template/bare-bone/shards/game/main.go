// Run the world, or inspect it with replay, schedule or version.
package main

import (
	"github.com/argus-labs/world-engine/pkg/template/bare-bone/shards/game/game"
	"github.com/argus-labs/world-engine/pkg/world"
)

func main() {
	w := world.New(game.Modules()...)
	w.Run()
}
