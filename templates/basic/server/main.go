// Run the world.
package main

import (
	"github.com/argus-labs/world-engine/templates/basic/server/game"
	"github.com/argus-labs/world-engine/world"
)

func main() {
	world.Main(game.Definition())
}
