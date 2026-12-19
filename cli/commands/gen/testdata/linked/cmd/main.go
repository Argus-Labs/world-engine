// Run the linked shard.
package main

import (
	"github.com/argus-labs/world-engine/cli/commands/gen/testdata/linked"
	"github.com/argus-labs/world-engine/world"
)

func main() {
	world.Main(linked.Definition())
}
