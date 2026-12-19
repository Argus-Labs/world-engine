// Run the bare-bone Slim v4 shard.
package main

import (
	"github.com/argus-labs/world-engine/templates/bare-bone/server/game"
	"github.com/argus-labs/world-engine/world/server"
)

func main() {
	server.Main(game.New)
}
