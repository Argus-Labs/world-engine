// Run the basic Slim v4 shard.
package main

import (
	"github.com/argus-labs/world-engine/templates/basic/server/game"
	"github.com/argus-labs/world-engine/world/server"
)

func main() {
	server.Main(game.New)
}
