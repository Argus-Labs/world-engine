package main

import (
	"github.com/argus-labs/world-engine/examples/arcade/server/game"
	"github.com/argus-labs/world-engine/world/server"
)

func main() {
	server.Main(game.New)
}
