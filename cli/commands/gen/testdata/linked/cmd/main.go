// Run the world, or inspect it with replay, schedule or version.
package main

import (
	"github.com/argus-labs/world-engine/cli/commands/gen/testdata/linked"
	"github.com/argus-labs/world-engine/pkg/world"
)

func main() {
	w := world.New(linked.Modules()...)
	w.Run()
}
