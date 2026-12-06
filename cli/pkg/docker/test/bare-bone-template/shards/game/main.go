// The game shard of the Docker build fixture: the bare-bone template's shard, as a project of
// its own.
//
// This directory is a separate Go module, so the repository's own builds do not compile it. The
// integration test of package docker builds its image, where the go command fetches World Engine
// at the version go.mod requires.
package main

import (
	"bare-bone-template/shards/game/game"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
)

func main() {
	host.Wire(game.WireLock(), game.WireCodecs()...)
	host.Main(game.Modules()...)
}
