// Command arcade runs the shard for both Three.js games.
package main

import (
	"github.com/argus-labs/world-engine/examples/arcade/server/game"
	"github.com/argus-labs/world-engine/world"
)

func main() { world.Main(game.Definition()) }
