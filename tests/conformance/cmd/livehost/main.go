// Command livehost serves the Slim v4 conformance shard for cross-runtime Go/TS/C# live tests.
package main

import (
	"github.com/argus-labs/world-engine/tests/conformance/sample"
	"github.com/argus-labs/world-engine/world/server"
)

func main() {
	server.Main(sample.New)
}
