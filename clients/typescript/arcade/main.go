// Command arcade runs the shard for both Three.js games.
package main

import (
	"github.com/argus-labs/world-engine/clients/typescript/arcade/game"
	"github.com/argus-labs/world-engine/pkg/world"
)

func main() { world.Main(game.Definition()) }
